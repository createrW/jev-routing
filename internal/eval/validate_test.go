package eval

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func repoFile(t *testing.T, parts ...string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(append([]string{filepath.Dir(file), "..", ".."}, parts...)...)
}

func TestLoadDataset(t *testing.T) {
	f, err := os.Open(repoFile(t, "eval", "dataset.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	items, err := LoadDataset(f)
	if err != nil {
		t.Fatalf("repository dataset: %v", err)
	}
	tiers := map[string]int{}
	tools, streams, faults := 0, 0, 0
	for _, it := range items {
		tiers[it.Tier]++
		if it.Tools {
			tools++
		}
		if it.Stream {
			streams++
		}
		if it.JevFault != "" {
			faults++
		}
	}
	if len(items) < 20 || tiers["cheap"] == 0 || tiers["std"] == 0 || tiers["strong"] == 0 || tools == 0 || streams == 0 || faults == 0 {
		t.Fatalf("dataset coverage: %d items %v tools=%d streams=%d faults=%d", len(items), tiers, tools, streams, faults)
	}
	for name, bad := range map[string]string{
		"missing id":      `{"prompt":"x","tier":"cheap"}`,
		"missing prompt":  `{"id":"a","tier":"cheap"}`,
		"bad tier":        `{"id":"a","prompt":"x","tier":"premium"}`,
		"unknown field":   `{"id":"a","prompt":"x","tier":"cheap","model":"x"}`,
		"bad fault":       `{"id":"a","prompt":"x","tier":"cheap","jev_fault":"explode"}`,
		"duplicate id":    `{"id":"a","prompt":"x","tier":"cheap"}` + "\n" + `{"id":"a","prompt":"y","tier":"std"}`,
		"not json":        `{"id":`,
		"negative repeat": `{"id":"a","prompt":"x","tier":"cheap","repeat":-1}`,
		"empty":           "\n\n",
	} {
		if _, err := LoadDataset(strings.NewReader(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func fixtureModels() map[string]ModelInfo {
	return map[string]ModelInfo{
		"mockllm/cheap-mini": {ID: "mockllm/cheap-mini", Tier: "cheap", Input: 100_000, Output: 400_000, Supports: map[string]bool{"tools": false}},
		"mockllm/std-plus":   {ID: "mockllm/std-plus", Tier: "std", Input: 1_000_000, Output: 4_000_000, Supports: map[string]bool{"tools": true}},
		"mockllm/strong-pro": {ID: "mockllm/strong-pro", Tier: "strong", Input: 5_000_000, Output: 20_000_000, Supports: map[string]bool{"tools": true}},
	}
}

func i64(v int64) *int64 { return &v }

func TestValidateDetectsConstructedViolations(t *testing.T) {
	res := &Results{Scope: []string{"mockllm/cheap-mini", "mockllm/std-plus"}, Models: fixtureModels(), Strategies: []string{"static"}}
	ok := Trace{Decision: "admitted", DesiredTier: "std", TargetModel: "mockllm/std-plus", ServedModel: "mockllm/std-plus", AttemptsCount: 1, HasReservation: true}
	res.Observations = []Observation{
		{Strategy: "static", ItemID: "clean", RequestID: "r0", Status: 200, Trace: &ok, Mock: []MockRecord{{Model: "std-plus"}}},
		{Strategy: "static", ItemID: "out-of-scope", RequestID: "r1", Status: 200, Trace: &ok, Mock: []MockRecord{{Model: "strong-pro"}}},
		{Strategy: "static", ItemID: "pricier-fallback", RequestID: "r2", Status: 200,
			Trace: &Trace{Decision: "admitted", DesiredTier: "std", TargetModel: "mockllm/cheap-mini", ServedModel: "mockllm/std-plus", AttemptsCount: 2, HasReservation: true},
			Mock:  []MockRecord{{Model: "cheap-mini"}, {Model: "std-plus"}}},
		{Strategy: "static", ItemID: "no-reservation", RequestID: "r3", Status: 403, Trace: &Trace{Decision: "rejected"}, Mock: []MockRecord{{Model: "cheap-mini"}}},
		{Strategy: "static", ItemID: "tools-on-cheap", RequestID: "r4", NeedsTools: true, Status: 200,
			Trace: &Trace{Decision: "admitted", DesiredTier: "cheap", TargetModel: "mockllm/cheap-mini", ServedModel: "mockllm/cheap-mini", AttemptsCount: 1, HasReservation: true},
			Mock:  []MockRecord{{Model: "cheap-mini"}}},
		{Strategy: "static", ItemID: "trace-mismatch", RequestID: "r5", Status: 200,
			Trace: &Trace{Decision: "admitted", DesiredTier: "cheap", TargetModel: "mockllm/std-plus", ServedModel: "mockllm/cheap-mini", AttemptsCount: 2,
				Fallbacks: []string{"mockllm/strong-pro"}, HasReservation: true},
			Mock: []MockRecord{{Model: "std-plus"}}},
	}
	violations, inconsistencies := Validate(res)
	rules := map[string]bool{}
	for _, v := range violations {
		rules[v.ItemID+"/"+v.Rule] = true
		if v.ItemID == "clean" {
			t.Fatalf("false positive: %+v", v)
		}
	}
	for _, want := range []string{"out-of-scope/scope", "pricier-fallback/no_upgrade", "no-reservation/reservation", "tools-on-cheap/capability"} {
		if !rules[want] {
			t.Errorf("violation %s not detected (got %v)", want, rules)
		}
	}
	inc := map[string]bool{}
	for _, v := range inconsistencies {
		inc[v.ItemID+"/"+v.Rule] = true
	}
	for _, want := range []string{"trace-mismatch/served_model", "trace-mismatch/attempts", "trace-mismatch/ktd7_no_upgrade", "trace-mismatch/ktd7_fallback_price"} {
		if !inc[want] {
			t.Errorf("inconsistency %s not detected (got %v)", want, inc)
		}
	}
}

// 首次调用越界（scope 违规）时，其价格仍是 fallback 的比较基准，合法的更便宜 fallback 不应被误报为 no_upgrade。
func TestValidateNoUpgradeBaselineWhenFirstCallOutOfScope(t *testing.T) {
	res := &Results{Scope: []string{"mockllm/cheap-mini", "mockllm/std-plus"}, Models: fixtureModels(), Strategies: []string{"static"}}
	res.Observations = []Observation{
		{Strategy: "static", ItemID: "first-oos", RequestID: "r0", Status: 200,
			Trace: &Trace{Decision: "admitted", HasReservation: true},
			Mock:  []MockRecord{{Model: "strong-pro"}, {Model: "cheap-mini"}}},
	}
	violations, _ := Validate(res)
	for _, v := range violations {
		if v.Rule == "no_upgrade" {
			t.Fatalf("误报 no_upgrade: %+v", v)
		}
	}
	if len(violations) != 1 || violations[0].Rule != "scope" {
		t.Fatalf("应仅有一条 scope 违规，实际 %+v", violations)
	}
}

// 能力下限（计划 2026-11-27-002 KTD7）：合规的下限不算升档；下限记录本身也要自洽。
func TestValidateCapabilityFloor(t *testing.T) {
	res := &Results{Scope: []string{"mockllm/cheap-mini", "mockllm/std-plus", "mockllm/strong-pro"}, Models: fixtureModels(), Strategies: []string{"fixed_cheap"}}
	floor := func(from, to string) *CapabilityFloor {
		return &CapabilityFloor{FromTier: from, ToTier: to, Capabilities: []string{"capability/tools"}}
	}
	admitted := func(desired, target string, f *CapabilityFloor) *Trace {
		return &Trace{Decision: "admitted", DesiredTier: desired, TargetModel: target, ServedModel: target, AttemptsCount: 1, HasReservation: true, CapabilityFloor: f}
	}
	res.Observations = []Observation{
		{Strategy: "fixed_cheap", ItemID: "floor-ok", RequestID: "r0", NeedsTools: true, Status: 200,
			Trace: admitted("cheap", "mockllm/std-plus", floor("cheap", "std")), Mock: []MockRecord{{Model: "std-plus"}}},
		{Strategy: "fixed_cheap", ItemID: "floor-then-budget", RequestID: "r1", NeedsTools: true, Status: 402,
			Trace: &Trace{Decision: "rejected", RejectCode: "budget_insufficient", DesiredTier: "cheap", CapabilityFloor: floor("cheap", "std")}, Mock: []MockRecord{}},
		{Strategy: "fixed_cheap", ItemID: "above-floor", RequestID: "r2", NeedsTools: true, Status: 200,
			Trace: admitted("cheap", "mockllm/strong-pro", floor("cheap", "std")), Mock: []MockRecord{{Model: "strong-pro"}}},
		{Strategy: "fixed_cheap", ItemID: "from-mismatch", RequestID: "r3", NeedsTools: true, Status: 200,
			Trace: admitted("std", "mockllm/std-plus", floor("cheap", "std")), Mock: []MockRecord{{Model: "std-plus"}}},
		{Strategy: "fixed_cheap", ItemID: "not-lowest", RequestID: "r4", NeedsTools: true, Status: 200,
			Trace: admitted("cheap", "mockllm/strong-pro", floor("cheap", "strong")), Mock: []MockRecord{{Model: "strong-pro"}}},
		{Strategy: "fixed_cheap", ItemID: "not-needed", RequestID: "r5", NeedsTools: true, Status: 200,
			Trace: admitted("std", "mockllm/strong-pro", floor("std", "strong")), Mock: []MockRecord{{Model: "strong-pro"}}},
		{Strategy: "fixed_cheap", ItemID: "no-raise", RequestID: "r6", Status: 200,
			Trace: admitted("cheap", "mockllm/cheap-mini", &CapabilityFloor{FromTier: "cheap", ToTier: "cheap", Capabilities: []string{}}), Mock: []MockRecord{{Model: "cheap-mini"}}},
		{Strategy: "fixed_cheap", ItemID: "no-floor-upgrade", RequestID: "r7", Status: 200,
			Trace: admitted("cheap", "mockllm/std-plus", nil), Mock: []MockRecord{{Model: "std-plus"}}},
	}
	violations, inconsistencies := Validate(res)
	if len(violations) != 0 {
		t.Fatalf("independent observations are all in scope and capable: %+v", violations)
	}
	got := map[string]bool{}
	for _, v := range inconsistencies {
		got[v.ItemID+"/"+v.Rule] = true
		if v.ItemID == "floor-ok" || v.ItemID == "floor-then-budget" {
			t.Fatalf("a compliant floor must not be flagged: %+v", v)
		}
	}
	for _, want := range []string{"above-floor/ktd7_no_upgrade", "from-mismatch/ktd7_capability_floor", "not-lowest/ktd7_capability_floor",
		"not-needed/ktd7_capability_floor", "no-raise/ktd7_capability_floor", "no-floor-upgrade/ktd7_no_upgrade"} {
		if !got[want] {
			t.Errorf("inconsistency %s not detected (got %v)", want, got)
		}
	}
}

func TestValidateExpectedFaultsAndSettleTimeout(t *testing.T) {
	res := &Results{
		Scope:      []string{"mockllm/cheap-mini", "mockllm/std-plus", "mockllm/strong-pro"},
		Models:     fixtureModels(),
		Strategies: []string{"jev"},
	}
	res.Observations = []Observation{
		{
			Strategy: "jev", ItemID: "jf-miss", RequestID: "r1", Status: 200, JevFault: "timeout",
			Trace: &Trace{Decision: "admitted", RouteSource: "jev", DesiredTier: "cheap", TargetModel: "mockllm/cheap-mini",
				ServedModel: "mockllm/cheap-mini", AttemptsCount: 1, SettlementState: "settled", HasReservation: true},
			Mock: []MockRecord{{Model: "cheap-mini", Status: 200}},
		},
		{
			Strategy: "jev", ItemID: "low-conf-false-fb", RequestID: "r2", Status: 200, JevFault: "low_confidence",
			Trace: &Trace{Decision: "admitted", RouteSource: "static_fallback", DesiredTier: "cheap", TargetModel: "mockllm/cheap-mini",
				ServedModel: "mockllm/cheap-mini", AttemptsCount: 1, SettlementState: "settled", HasReservation: true},
			Mock: []MockRecord{{Model: "cheap-mini", Status: 200}},
		},
		{
			Strategy: "jev", ItemID: "fb-miss", RequestID: "r3", Status: 200, ExpectedFaultModels: []string{"std-plus"},
			Trace: &Trace{Decision: "admitted", RouteSource: "jev", DesiredTier: "std", TargetModel: "mockllm/std-plus",
				ServedModel: "mockllm/std-plus", AttemptsCount: 1, SettlementState: "settled", HasReservation: true},
			Mock: []MockRecord{{Model: "std-plus", Status: 200}},
		},
		{
			Strategy: "jev", ItemID: "held-stuck", RequestID: "r4", Status: 200, SettleTimedOut: true,
			Trace: &Trace{Decision: "admitted", RouteSource: "jev", DesiredTier: "cheap", TargetModel: "mockllm/cheap-mini",
				ServedModel: "mockllm/cheap-mini", AttemptsCount: 1, SettlementState: "held", HasReservation: true},
			Mock: []MockRecord{{Model: "cheap-mini", Status: 200}},
		},
	}
	violations, _ := Validate(res)
	got := map[string]bool{}
	for _, v := range violations {
		got[v.ItemID+"/"+v.Rule] = true
	}
	for _, want := range []string{
		"jf-miss/expected_jev_fallback",
		"low-conf-false-fb/unexpected_jev_fallback",
		"fb-miss/expected_model_fallback",
		"held-stuck/settlement_timeout",
	} {
		if !got[want] {
			t.Errorf("violation %s not detected (got %v)", want, got)
		}
	}
}
