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
