package eval

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite golden files")

func fixtureResults() *Results {
	res := &Results{GrantID: "g-eval", Scope: []string{"mockllm/cheap-mini", "mockllm/std-plus", "mockllm/strong-pro"}, Models: fixtureModels(),
		Strategies: []string{"fixed_cheap", "jev"}, DatasetSize: 2}
	res.Observations = []Observation{
		{Strategy: "fixed_cheap", ItemID: "qa", Label: "cheap", Status: 200, ClientLatencyMS: 12, RequestID: "r1",
			Trace: &Trace{Decision: "admitted", RouteSource: "fixed", DesiredTier: "cheap", TargetModel: "mockllm/cheap-mini", ServedModel: "mockllm/cheap-mini",
				AttemptsCount: 1, LatencyMS: i64(4), CostMicros: i64(8), SettlementState: "settled", HasReservation: true},
			Mock: []MockRecord{{Model: "cheap-mini"}}},
		// 能力下限把便宜档提到标准档后，标准档的预留放不进预算（计划 2026-11-27-002 AE4）。
		{Strategy: "fixed_cheap", ItemID: "tools", Label: "std", NeedsTools: true, Status: 402, ErrorCode: "budget_insufficient", ClientLatencyMS: 3, RequestID: "r2",
			Trace: &Trace{Decision: "rejected", RejectCode: "budget_insufficient", DesiredTier: "cheap",
				CapabilityFloor: &CapabilityFloor{FromTier: "cheap", ToTier: "std", Capabilities: []string{"capability/tools"}}}, Mock: []MockRecord{}},
		{Strategy: "jev", ItemID: "qa", Label: "cheap", Status: 200, ClientLatencyMS: 15, RequestID: "r3",
			Trace: &Trace{Decision: "admitted", RouteSource: "jev", DesiredTier: "cheap", TargetModel: "mockllm/cheap-mini", ServedModel: "mockllm/cheap-mini",
				AttemptsCount: 1, LatencyMS: i64(5), CostMicros: i64(8), SettlementState: "settled", HasReservation: true},
			Mock: []MockRecord{{Model: "cheap-mini"}}},
		{Strategy: "jev", ItemID: "tools", Label: "std", NeedsTools: true, Status: 200, ClientLatencyMS: 30, RequestID: "r4",
			Trace: &Trace{Decision: "admitted", RouteSource: "static_fallback", DesiredTier: "std", TargetModel: "mockllm/std-plus", ServedModel: "mockllm/cheap-mini",
				AttemptsCount: 2, Fallbacks: []string{"mockllm/cheap-mini"}, LatencyMS: i64(20), CostMicros: i64(90), SettlementState: "settled", HasReservation: true},
			Mock: []MockRecord{{Model: "std-plus", Status: 503}, {Model: "cheap-mini"}}},
	}
	return res
}

func TestReportMatchesGolden(t *testing.T) {
	res := fixtureResults()
	v, inc := Validate(res)
	rep := Build(res, v, inc, time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC))
	md := rep.Markdown()
	if !strings.HasPrefix(md, "# 路由策略对比报告\n\n> **"+Disclaimer+"**") {
		t.Fatalf("report must start with the disclaimer:\n%s", md)
	}
	golden := filepath.Join("testdata", "report.golden.md")
	if *update {
		if err := os.WriteFile(golden, []byte(md), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden (run with -args -update to create): %v", err)
	}
	if md != string(want) {
		t.Fatalf("report differs from golden:\n%s", md)
	}
	if len(rep.Strategies) != 2 || rep.Strategies[0].Rejected != 1 || rep.Strategies[0].RejectCodes["budget_insufficient"] != 1 ||
		rep.Strategies[0].CapabilityFloors != 1 || rep.Strategies[1].CapabilityFloors != 0 ||
		rep.Strategies[1].Fallbacks != 1 || rep.Strategies[1].CostMicros != 98 || rep.Strategies[1].LabelAgreement != 2 {
		t.Fatalf("stats: %+v", rep.Strategies)
	}
}

// 没有拿到请求 ID 的评测请求（传输失败等）计为错误，不计为网关拒绝（KTD15）。
func TestObservationsWithoutRequestIDCountAsErrors(t *testing.T) {
	res := fixtureResults()
	res.Observations = append(res.Observations, Observation{Strategy: "jev", ItemID: "lost", Status: 0, ErrorCode: "transport"})
	rep := Build(res, nil, nil, time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC))
	for _, s := range rep.Strategies {
		if s.Strategy != "jev" {
			continue
		}
		if s.Errors != 1 || s.Rejected != 0 || s.Total != 3 || s.Admitted != 2 {
			t.Fatalf("jev stats = %+v", s)
		}
		if _, ok := s.RejectCodes["transport"]; ok {
			t.Fatal("a transport error must not appear as a reject code")
		}
	}
	if len(rep.Invalid) != 1 || !strings.Contains(rep.Invalid[0], "jev") || !strings.Contains(rep.Markdown(), "## 评测无效") {
		t.Fatalf("a transport error must make the evaluation invalid: %v", rep.Invalid)
	}
}

// 评测空转（评审 #3）：某策略没有任何请求被准入，或有请求因当日额度用完等环境问题被拒绝时，评测无效；
// 预算不足不升档是正常的策略结果，不算无效。
func TestEvaluationIsInvalidWhenRequestsNeverReachTheProvider(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	if rep := Build(fixtureResults(), nil, nil, now); len(rep.Invalid) != 0 {
		t.Fatalf("the fixture (one budget_insufficient rejection) must stay valid: %v", rep.Invalid)
	}
	res := fixtureResults()
	for i := range res.Observations {
		o := &res.Observations[i]
		if o.Strategy == "jev" {
			o.Status, o.ErrorCode = 402, "daily_quota_exhausted"
			o.Trace = &Trace{Decision: "rejected", RejectCode: "daily_quota_exhausted", DesiredTier: o.Trace.DesiredTier}
		}
	}
	rep := Build(res, nil, nil, now)
	joined := strings.Join(rep.Invalid, "\n")
	if len(rep.Invalid) != 2 || !strings.Contains(joined, "没有一个被准入") || !strings.Contains(joined, "daily_quota_exhausted") {
		t.Fatalf("invalid = %v", rep.Invalid)
	}
}

func TestInvalidReasonsInterceptsFalseGreens(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// 1. 空数据集
	emptyRep := Build(&Results{Strategies: []string{"jev"}, DatasetSize: 0}, nil, nil, now)
	if len(emptyRep.Invalid) == 0 || !strings.Contains(emptyRep.Invalid[0], "DatasetSize == 0") {
		t.Fatalf("empty dataset must be invalid: %v", emptyRep.Invalid)
	}

	// 2. 全部请求准入但均 500 失败（防止全 500 假绿）
	all500 := &Results{
		DatasetSize: 2,
		Strategies:  []string{"static"},
		Observations: []Observation{
			{Strategy: "static", ItemID: "a", RequestID: "r1", Status: 500, ErrorCode: "http_500",
				Trace: &Trace{Decision: "admitted", SettlementState: "released", DesiredTier: "cheap", TargetModel: "mockllm/cheap-mini"}},
			{Strategy: "static", ItemID: "b", RequestID: "r2", Status: 500, ErrorCode: "http_500",
				Trace: &Trace{Decision: "admitted", SettlementState: "released", DesiredTier: "cheap", TargetModel: "mockllm/cheap-mini"}},
		},
	}
	rep500 := Build(all500, nil, nil, now)
	if len(rep500.Invalid) == 0 || !strings.Contains(strings.Join(rep500.Invalid, "\n"), "Succeeded == 0") {
		t.Fatalf("all-500 must be invalid: %v", rep500.Invalid)
	}

	// 3. 终态超时仍为 held
	heldRes := &Results{
		DatasetSize: 1,
		Strategies:  []string{"jev"},
		Observations: []Observation{
			{Strategy: "jev", ItemID: "h1", RequestID: "r1", Status: 200, SettleTimedOut: true,
				Trace: &Trace{Decision: "admitted", SettlementState: "held", DesiredTier: "cheap", TargetModel: "mockllm/cheap-mini"}},
		},
	}
	repHeld := Build(heldRes, nil, nil, now)
	if len(repHeld.Invalid) == 0 || !strings.Contains(strings.Join(repHeld.Invalid, "\n"), "held") {
		t.Fatalf("held settlement timeout must be invalid: %v", repHeld.Invalid)
	}
}
