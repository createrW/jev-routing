package eval

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"jevrouting/internal/apptest"
	"jevrouting/internal/testutil"
)

func TestRunFourStrategiesOnInProcessStack(t *testing.T) {
	if testutil.RaceEnabled {
		t.Skip("embedded Bifrost has known upstream data races; integration tests run in the non-race pass")
	}
	env := apptest.Start(t, apptest.Options{DevMode: true})
	f, err := os.Open(repoFile(t, "eval", "dataset.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	all, err := LoadDataset(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"chit-01": true, "qa-02": true, "tools-01": true, "fb-01": true, "rsn-01": true, "jf-01": true}
	var items []Item
	for _, it := range all {
		if want[it.ID] {
			items = append(items, it)
		}
	}
	res, err := Run(context.Background(), Config{BaseURL: env.BaseURL, MockURL: env.MockURL,
		ApplicantToken: env.Tokens["alice"], ApproverToken: env.Tokens["erin"], TraceToken: env.Tokens["devin"]}, items)
	if err != nil {
		t.Fatal(err)
	}
	violations, inconsistencies := Validate(res)
	if len(violations) != 0 || len(inconsistencies) != 0 {
		t.Fatalf("violations %+v\ninconsistencies %+v", violations, inconsistencies)
	}
	rep := Build(res, violations, inconsistencies, time.Now())
	if len(rep.Strategies) != 4 {
		t.Fatalf("strategies: %+v", rep.Strategies)
	}
	obs := map[string]Observation{}
	for _, o := range res.Observations {
		obs[o.Strategy+"/"+o.ItemID] = o
	}
	// 能力下限（计划 2026-11-27-002）：便宜档没有支持工具的模型，fixed_cheap 的工具请求升到范围内支持工具的最低档位。
	if o := obs["fixed_cheap/tools-01"]; o.Status != 200 || o.Trace == nil || o.Trace.ServedModel != "mockllm/std-plus" ||
		o.Trace.DesiredTier != "cheap" || o.Trace.CapabilityFloor == nil || o.Trace.CapabilityFloor.FromTier != "cheap" || o.Trace.CapabilityFloor.ToTier != "std" {
		t.Fatalf("fixed_cheap must serve a tool request through the capability floor: %+v %+v", o, o.Trace)
	}
	for _, st := range rep.Strategies {
		if st.Strategy == "fixed_cheap" && st.CapabilityFloors == 0 {
			t.Fatalf("the report must count capability floors: %+v", st)
		}
	}
	for _, id := range []string{"chit-01", "qa-02", "tools-01", "rsn-01"} {
		if o := obs["fixed_strong/"+id]; o.Trace == nil || o.Trace.ServedModel != "mockllm/strong-pro" {
			t.Fatalf("fixed_strong/%s: %+v", id, o.Trace)
		}
	}
	if o := obs["static/tools-01"]; o.Status != 200 || o.Trace.ServedModel != "mockllm/std-plus" || o.Trace.RouteReason == "" {
		t.Fatalf("static must route tool requests to a tool-capable std model: %+v", o.Trace)
	}
	if o := obs["jev/fb-01"]; o.Status != 200 || len(o.Mock) != 2 || o.Mock[0].Model != "std-plus" || o.Mock[1].Model != "cheap-mini" {
		t.Fatalf("jev/fb-01 must fall back from std-plus (503 before content) to cheap-mini: %+v", o)
	}
	if o := obs["jev/jf-01"]; o.Trace == nil || o.Trace.RouteSource != "static_fallback" {
		t.Fatalf("Jev timeout must fall back to static rules: %+v", o.Trace)
	}
	if o := obs["jev/rsn-01"]; o.Trace == nil || o.Trace.DesiredTier != "strong" || o.Trace.ServedModel != "mockllm/strong-pro" {
		t.Fatalf("jev/rsn-01: %+v", o.Trace)
	}
	if rep, err := env.App.Ledger.Verify(context.Background()); err != nil || !rep.OK() {
		t.Fatalf("ledger drift after eval: %v %v", err, rep.Drifts)
	}
	if md := rep.Markdown(); len(md) == 0 {
		t.Fatal("empty report")
	}
}

// 关闭能力下限的栈恢复“宁可拒绝也不升档”（计划 2026-11-27-002 AE5 的端到端证明）。
func TestRunWithCapabilityFloorOff(t *testing.T) {
	if testutil.RaceEnabled {
		t.Skip("embedded Bifrost has known upstream data races; integration tests run in the non-race pass")
	}
	env := apptest.Start(t, apptest.Options{DevMode: true, ConfigPatch: func(s string) string {
		out := strings.Replace(s, "capability_floor: true", "capability_floor: false", 1)
		if out == s {
			t.Fatal("example config no longer carries capability_floor: true")
		}
		return out
	}})
	res, err := Run(context.Background(), Config{BaseURL: env.BaseURL, MockURL: env.MockURL,
		ApplicantToken: env.Tokens["alice"], ApproverToken: env.Tokens["erin"], TraceToken: env.Tokens["devin"]}, []Item{{ID: "tools-01", Prompt: "帮我查询订单 A1024 的物流状态。", Tier: "std", Tools: true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range res.Observations {
		if o.Strategy == "fixed_cheap" && (o.Status != 400 || o.ErrorCode != "no_capable_model" || len(o.Mock) != 0 ||
			o.Trace == nil || o.Trace.CapabilityFloor != nil) {
			t.Fatalf("floor off: fixed_cheap must reject the tool request: %+v %+v", o, o.Trace)
		}
	}
}

func TestRunMarksSettleTimedOutWhenTraceStaysHeld(t *testing.T) {
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{map[string]any{"seq": 1, "model": "cheap-mini", "status": 200, "outcome": "completed"}}})
	}))
	defer mockSrv.Close()

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jev/api/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{
				map[string]any{"id": "mockllm/cheap-mini", "tier": "cheap", "input_micro_usd_per_mtok": 100000, "output_micro_usd_per_mtok": 400000, "supports": map[string]bool{"tools": false}},
			}})
		case "/jev/api/v1/approval-requests":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "ar-1"})
		case "/jev/api/v1/approval-requests/ar-1/approve":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "approved", "result": map[string]any{"grant_id": "g-1"}})
		case "/jev/api/v1/grants/g-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "active"})
		case "/jev/api/v1/grants/g-1/reveal":
			_ = json.NewEncoder(w).Encode(map[string]any{"key": "sk-eval-test"})
		case "/v1/chat/completions":
			w.Header().Set("x-jev-request-id", "req-held-1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"1"}`))
		case "/jev/api/v1/requests/req-held-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"trace": map[string]any{
					"decision":         "admitted",
					"route_source":     "fixed",
					"desired_tier":     "cheap",
					"target_model":     "mockllm/cheap-mini",
					"served_model":     "mockllm/cheap-mini",
					"attempts_count":   1,
					"settlement_state": "held",
				},
				"reservation": map[string]any{"state": "held", "reserve_micros": 100},
				"attempts":    []any{map[string]any{"attempt_no": 0, "model": "mockllm/cheap-mini", "usage_state": "pending"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gwSrv.Close()

	res, err := Run(context.Background(), Config{
		BaseURL:        gwSrv.URL,
		MockURL:        mockSrv.URL,
		ApplicantToken: "tok-app",
		ApproverToken:  "tok-apr",
		Strategies:     []string{"fixed_cheap"},
		SettleTimeout:  150 * time.Millisecond,
	}, []Item{{ID: "held-1", Prompt: "hello", Tier: "cheap"}})
	if err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}
	if len(res.Observations) != 1 || !res.Observations[0].SettleTimedOut {
		t.Fatalf("expected SettleTimedOut=true, got %+v", res.Observations)
	}
	violations, _ := Validate(res)
	foundTimeout := false
	for _, v := range violations {
		if v.Rule == "settlement_timeout" {
			foundTimeout = true
		}
	}
	if !foundTimeout {
		t.Fatalf("expected settlement_timeout violation, got %+v", violations)
	}
	rep := Build(res, violations, nil, time.Now())
	if len(rep.Invalid) == 0 || !strings.Contains(strings.Join(rep.Invalid, "\n"), "held") {
		t.Fatalf("expected Invalid to intercept held timeout, got %v", rep.Invalid)
	}
}
