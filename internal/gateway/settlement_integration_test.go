package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/bifrostboot"
	"jevrouting/internal/gateway"
	"jevrouting/internal/ledger"
	"jevrouting/internal/pricing"
	"jevrouting/internal/router"
	"jevrouting/internal/testutil"
)

type attemptRow struct {
	No             int
	Model, State   string
	Outcome        string
	Cost           int64
	Delivered      int64
	BifrostLogID   string
	CompletionToks int64
}

func (h *harness) attempts(id string) []attemptRow {
	h.t.Helper()
	rows, err := h.st.R.Query(`SELECT attempt_no, model, usage_state, coalesce(outcome, ''), coalesce(cost_micros, 0),
		coalesce(delivered_output_tokens_est, 0), coalesce(bifrost_log_id, ''), coalesce(completion_tokens, 0)
		FROM attempts WHERE reservation_id = ? ORDER BY attempt_no`, id)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []attemptRow
	for rows.Next() {
		var a attemptRow
		if err := rows.Scan(&a.No, &a.Model, &a.State, &a.Outcome, &a.Cost, &a.Delivered, &a.BifrostLogID, &a.CompletionToks); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

func (h *harness) reconciliationItems(id string) []string {
	h.t.Helper()
	rows, err := h.st.R.Query(`SELECT reason || ':' || coalesce(details_json, '') FROM reconciliation_items WHERE reservation_id = ?`, id)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

func (h *harness) reserve(id string) int64 {
	h.t.Helper()
	var w int64
	if err := h.st.R.QueryRow(`SELECT reserve_micros FROM reservations WHERE id = ?`, id).Scan(&w); err != nil {
		h.t.Fatal(err)
	}
	return w
}

// fixed_strong + 范围 [cheap, std]：期望 strong 不在范围内，主模型为 std-plus，fallback 为 cheap-mini。
func newFallbackHarness(t *testing.T, o harnessOpts) (*harness, string, string) {
	o.strategy = router.StrategyFixedStrong
	h := newHarness(t, o)
	gid, key := h.grant(grantSpec{models: cheapStd, limit: 100_000_000})
	return h, gid, key
}

func TestPrimaryFailsBeforeContentFallbackServes(t *testing.T) { // AE10（内容前失败）+ U18 头与 attempt
	h, gid, key := newFallbackHarness(t, harnessOpts{})
	resp, body := h.chat(key, testutil.ChatJSON("auto", "hello [[mock:status=500@std-plus]] [[mock:tokens=5]]", false, nil), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	id := resp.Header.Get(gateway.HeaderRequestID)
	if resp.Header.Get(gateway.HeaderTargetModel) != "mockllm/std-plus" || resp.Header.Get(gateway.HeaderServedModel) != "mockllm/cheap-mini" {
		t.Fatalf("target/served headers = %q/%q", resp.Header.Get(gateway.HeaderTargetModel), resp.Header.Get(gateway.HeaderServedModel))
	}
	if h.waitFinal(id) != ledger.StateSettled {
		t.Fatalf("state = %s", h.reservationState(id))
	}
	atts := h.attempts(id)
	if len(atts) != 2 || atts[0].State != ledger.UsageNoneDefinitive || atts[0].Cost != 0 || atts[1].State != ledger.UsageReported {
		t.Fatalf("attempts = %+v", atts)
	}
	if atts[0].BifrostLogID != id || atts[1].BifrostLogID == "" || atts[1].BifrostLogID == id {
		t.Fatalf("bifrost log ids = %q / %q (primary must equal jev_request_id, fallback its own id)", atts[0].BifrostLogID, atts[1].BifrostLogID)
	}
	recs := h.stack.Mock.Requests(id)
	if len(recs) != 2 || recs[0].Model != "std-plus" || recs[1].Model != "cheap-mini" {
		t.Fatalf("provider saw %+v", recs)
	}
	cheap, _ := h.stack.Registry.Get("mockllm/cheap-mini")
	want := pricing.ActualMicros(cheap.Price, int64(recs[1].PromptTokens), int64(recs[1].CompletionTokens))
	tr := h.trace(id)
	if tr.Cost != want || tr.Served != "mockllm/cheap-mini" || tr.Attempts != 2 || tr.Settlement != ledger.StateSettled {
		t.Fatalf("trace = %+v, want cost %d", tr, want)
	}
	if b := h.balance(gid); b.SettledMicros != want || b.HeldMicros != 0 {
		t.Fatalf("balance = %+v", b)
	}
	h.verifyLedger()
}

func TestMidstreamErrorDoesNotFallBackAndStaysUnknown(t *testing.T) { // AE10（内容之后失败）
	h, _, key := newFallbackHarness(t, harnessOpts{})
	resp, body := h.chat(key, testutil.ChatJSON("auto", "stream [[mock:midstream_error_after=3@std-plus]]", true, nil), nil)
	id := resp.Header.Get(gateway.HeaderRequestID)
	frames := testutil.SSEFrames(body)
	if len(frames) == 0 || !strings.Contains(frames[len(frames)-1], `"error"`) {
		t.Fatalf("client should receive an SSE error frame, got %v", frames)
	}
	if h.waitFinal(id) != ledger.StateUsageUnknown {
		t.Fatalf("state = %s", h.reservationState(id))
	}
	if atts := h.attempts(id); len(atts) != 1 || atts[0].State != ledger.UsageAmbiguous || atts[0].Outcome != "midstream_error" {
		t.Fatalf("attempts = %+v (no fallback after partial output, R17)", atts)
	}
	if recs := h.stack.Mock.Requests(id); len(recs) != 1 {
		t.Fatalf("provider saw %d attempts", len(recs))
	}
	h.verifyLedger()
}

func TestPrimaryTimeoutThenFallbackKeepsHoldFrozen(t *testing.T) {
	h, gid, key := newFallbackHarness(t, harnessOpts{providerTimeout: time.Second})
	resp, body := h.chat(key, testutil.ChatJSON("auto", "slow [[mock:ttft_ms=3000@std-plus]] [[mock:tokens=4]]", false, nil), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	id := resp.Header.Get(gateway.HeaderRequestID)
	state := h.waitFinal(id)
	atts := h.attempts(id)
	t.Logf("OBSERVED primary timeout: state=%s attempts=%+v", state, atts)
	if state != ledger.StateUsageUnknown || len(atts) != 2 || atts[0].State != ledger.UsageAmbiguous || atts[1].State != ledger.UsageReported {
		t.Fatalf("state %s attempts %+v: a timed-out primary is ambiguous, the whole reservation stays frozen", state, atts)
	}
	w := h.reserve(id)
	if b := h.balance(gid); b.HeldMicros != w || b.SettledMicros != 0 {
		t.Fatalf("balance = %+v, want hold %d frozen", b, w)
	}
	if atts[1].Cost > w {
		t.Fatalf("fallback cost %d exceeds reserve %d", atts[1].Cost, w)
	}
	h.verifyLedger()
}

func TestClientDisconnectMidStreamFreezesWithDeliveredEstimate(t *testing.T) { // AE9
	h := newHarness(t, harnessOpts{})
	gid, key := h.grant(grantSpec{models: cheapOnly, limit: 100_000_000})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.stack.BaseURL+"/v1/chat/completions",
		bytes.NewReader(testutil.ChatJSON("mockllm/cheap-mini", "slow [[mock:hang]] [[mock:tokens=2]]", true, nil)))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	id := resp.Header.Get(gateway.HeaderRequestID)
	br := bufio.NewReader(resp.Body)
	for contents := 0; contents < 2; {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if strings.HasPrefix(line, "data:") && strings.Contains(line, `"content":"`) && !strings.Contains(line, `"content":""`) {
			contents++
		}
	}
	cancel()
	resp.Body.Close()
	if s := h.waitFinal(id); s != ledger.StateUsageUnknown {
		t.Fatalf("state = %s", s)
	}
	items := h.reconciliationItems(id)
	if len(items) != 1 || !strings.HasPrefix(items[0], "client_disconnect:") {
		t.Fatalf("reconciliation items = %v", items)
	}
	var details struct {
		Delivered *int64 `json:"delivered_output_tokens_est"`
	}
	_ = json.Unmarshal([]byte(strings.TrimPrefix(items[0], "client_disconnect:")), &details)
	if details.Delivered == nil || *details.Delivered <= 0 {
		t.Fatalf("delivered estimate must be > 0: %s", items[0])
	}
	w := h.reserve(id)
	if b := h.balance(gid); b.HeldMicros != w {
		t.Fatalf("hold must stay frozen: %+v (W=%d)", b, w)
	}
	testutil.Eventually(t, 5*time.Second, "mock records the request", func() bool { return len(h.stack.Mock.Requests(id)) == 1 })
	t.Logf("OBSERVED provider-side cancel: %v", h.stack.Mock.Requests(id)[0].CancelObserved)
	h.verifyLedger()
}

func TestNonStreamSettlementMatchesRegistryAndBifrostCost(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	gid, key := h.grant(grantSpec{models: cheapOnly, limit: 100_000_000})
	resp, body := h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "price me [[mock:tokens=9]]", false, nil), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	id := resp.Header.Get(gateway.HeaderRequestID)
	if h.waitFinal(id) != ledger.StateSettled {
		t.Fatal("not settled")
	}
	rec := h.stack.Mock.Requests(id)[0]
	m, _ := h.stack.Registry.Get("mockllm/cheap-mini")
	want := pricing.ActualMicros(m.Price, int64(rec.PromptTokens), int64(rec.CompletionTokens))
	if b := h.balance(gid); b.SettledMicros != want {
		t.Fatalf("settled %d, want registry price x mock usage %d", b.SettledMicros, want)
	}
	var bifrostCost float64
	testutil.Eventually(t, 30*time.Second, "bifrost log row", func() bool {
		var out struct {
			Logs []struct {
				ID     string   `json:"id"`
				Status string   `json:"status"`
				Cost   *float64 `json:"cost"`
			} `json:"logs"`
		}
		h.stack.Admin(http.MethodGet, "/api/logs?"+url.Values{"request_id": {id}}.Encode(), nil, &out)
		for _, l := range out.Logs {
			if l.ID == id && l.Status == "success" && l.Cost != nil {
				bifrostCost = *l.Cost
				return true
			}
		}
		return false
	})
	if diff := math.Abs(bifrostCost*1e6 - float64(want)); diff > 1+1e-6 {
		t.Fatalf("ledger %d micro-USD vs Bifrost %.6f micro-USD exceeds the KTD9 tolerance", want, bifrostCost*1e6)
	}
	h.verifyLedger()
}

func TestStreamWithoutUsageIsUnknownNotFree(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	_, key := h.grant(grantSpec{models: cheapOnly, limit: 100_000_000})
	resp, _ := h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "no usage [[mock:no_usage]] [[mock:tokens=3]]", true, nil), nil)
	id := resp.Header.Get(gateway.HeaderRequestID)
	if s := h.waitFinal(id); s != ledger.StateUsageUnknown {
		t.Fatalf("state = %s, want usage_unknown", s)
	}
	if atts := h.attempts(id); len(atts) != 1 || atts[0].Outcome != "no_usage" {
		t.Fatalf("attempts = %+v", atts)
	}
	h.verifyLedger()
}

func TestAllAttemptsFailBeforeContentReleaseFully(t *testing.T) {
	h, gid, key := newFallbackHarness(t, harnessOpts{})
	resp, _ := h.chat(key, testutil.ChatJSON("auto", "boom [[mock:status=500]]", false, nil), nil)
	if resp.StatusCode < 500 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	id := resp.Header.Get(gateway.HeaderRequestID)
	if s := h.waitFinal(id); s != ledger.StateReleased {
		t.Fatalf("state = %s", s)
	}
	if items := h.reconciliationItems(id); len(items) != 0 {
		t.Fatalf("release must not open reconciliation items: %v", items)
	}
	if b := h.balance(gid); b.HeldMicros != 0 || b.SettledMicros != 0 {
		t.Fatalf("balance = %+v", b)
	}
	h.verifyLedger()
}

func TestGovernanceDenialAfterAdmissionReleases(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	gid, key := h.grant(grantSpec{models: cheapOnly, limit: 100_000_000})
	var vkID string
	if err := h.st.R.QueryRow(`SELECT vk_id FROM grants WHERE id = ?`, gid).Scan(&vkID); err != nil {
		t.Fatal(err)
	}
	// Bifrost 中停用 VK，而 grant 仍为 active：网关准入后由 governance 拒绝。
	status := h.stack.Admin(http.MethodPut, "/api/governance/virtual-keys/"+vkID, map[string]any{
		"is_active":        false,
		"provider_configs": []map[string]any{{"provider": "mockllm", "allowed_models": []string{"cheap-mini"}, "key_ids": []string{"*"}, "weight": 1.0}},
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("deactivate VK: %d", status)
	}
	resp, body := h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "hi", false, nil), nil)
	id := resp.Header.Get(gateway.HeaderRequestID)
	t.Logf("OBSERVED governance denial: %d %s", resp.StatusCode, body)
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if s := h.waitFinal(id); s != ledger.StateReleased {
		t.Fatalf("state = %s", s)
	}
	if atts := h.attempts(id); len(atts) != 1 || atts[0].State != ledger.UsageNoneDefinitive || atts[0].Outcome != "bifrost_denied" {
		t.Fatalf("attempts = %+v", atts)
	}
	if tr := h.trace(id); tr.RejectCode != "bifrost_denied" {
		t.Fatalf("trace reject_code = %q, want bifrost_denied", tr.RejectCode)
	}
	if b := h.balance(gid); b.HeldMicros != 0 || b.SettledMicros != 0 {
		t.Fatalf("balance = %+v", b)
	}
	if recs := h.stack.Mock.Requests(id); len(recs) != 0 {
		t.Fatalf("denied attempt reached the provider: %+v", recs)
	}
	h.verifyLedger()
}

// fallbackInjector 模拟 Bifrost 路由规则：在 PreRequestHook 中追加一个不在已批准链中的 fallback。
type fallbackInjector struct{ model string }

func (f *fallbackInjector) GetName() string { return "test-fallback-injector" }
func (f *fallbackInjector) Cleanup() error  { return nil }
func (f *fallbackInjector) PreRequestHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if req.ChatRequest != nil {
		req.ChatRequest.Fallbacks = append(req.ChatRequest.Fallbacks, schemas.Fallback{Provider: "mockllm", Model: f.model})
	}
	return nil
}
func (f *fallbackInjector) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (f *fallbackInjector) PostLLMHook(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	return r, e, nil
}

func TestAttemptGuardBlocksUnapprovedFallback(t *testing.T) {
	h := newHarness(t, harnessOpts{extraPlugins: []bifrostboot.Plugin{
		{Plugin: &fallbackInjector{model: "strong-pro"}, Placement: schemas.PluginPlacementPostBuiltin, Order: 0},
	}})
	_, key := h.grant(grantSpec{models: cheapOnly, limit: 100_000_000})
	resp, body := h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "boom [[mock:status=500@cheap-mini]]", false, nil), nil)
	id := resp.Header.Get(gateway.HeaderRequestID)
	t.Logf("OBSERVED guard on injected fallback: %d %s", resp.StatusCode, body)
	for _, r := range h.stack.Mock.Requests(id) {
		if r.Model == "strong-pro" {
			t.Fatalf("unapproved fallback reached the provider")
		}
	}
	if s := h.waitFinal(id); s != ledger.StateReleased {
		t.Fatalf("state = %s", s)
	}
	if atts := h.attempts(id); len(atts) != 1 {
		t.Fatalf("only the approved attempt may be registered: %+v", atts)
	}
	if tr := h.trace(id); tr.RejectCode != gateway.CodeRouteNotApproved {
		t.Fatalf("trace reject_code = %q, want route_not_approved", tr.RejectCode)
	}
	h.verifyLedger()
}

func TestTraceAndBifrostCorrelationWithoutContent(t *testing.T) { // U18 / AE11（API 层）
	h, gid, key := newFallbackHarness(t, harnessOpts{})
	marker := "JEVUNIQUE-" + strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	resp, _ := h.chat(key, testutil.ChatJSON("auto", "hi "+marker+" [[mock:status=500@std-plus]]", false, nil), nil)
	id := resp.Header.Get(gateway.HeaderRequestID)
	if resp.Header.Get("x-request-id") != id || resp.Header.Get("x-bifrost-request-id") != id {
		t.Fatalf("x-request-id headers must carry jev_request_id: %v", resp.Header)
	}
	h.waitFinal(id)
	tr := h.trace(id)
	if tr.RouteSource != router.SourceFixed || tr.Target != "mockllm/std-plus" || tr.Served != "mockllm/cheap-mini" || tr.Attempts != 2 ||
		tr.BifrostRequestID != id || tr.Reserve == 0 || tr.Settlement != ledger.StateSettled || !strings.Contains(tr.CandidatesJSON, "candidates") {
		t.Fatalf("trace = %+v", tr)
	}
	// Bifrost 日志：metadata 带 jev 维度，routing engine 日志（单条接口）带路由原因。
	var row struct {
		Metadata          map[string]any `json:"metadata"`
		RoutingEngineLogs string         `json:"routing_engine_logs"`
	}
	testutil.Eventually(t, 30*time.Second, "bifrost log row", func() bool {
		h.stack.Admin(http.MethodGet, "/api/logs/"+id, nil, &row)
		return row.Metadata["jev_request_id"] == id
	})
	if row.Metadata["route_source"] != router.SourceFixed || row.Metadata["grant_id"] != gid || row.Metadata["department"] != "platform" {
		t.Fatalf("log metadata = %v", row.Metadata)
	}
	if !strings.Contains(row.RoutingEngineLogs, "[jev-router]") || !strings.Contains(row.RoutingEngineLogs, "route_source=fixed") {
		t.Fatalf("routing engine logs = %q", row.RoutingEngineLogs)
	}
	// 请求里的唯一标记不出现在 jev.db 中（只存长度与估算）。
	h.st.W.Exec(`PRAGMA wal_checkpoint(FULL)`)
	for _, name := range []string{"jev.db", "jev.db-wal"} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(h.st.Path), name))
		if err == nil && bytes.Contains(data, []byte(marker)) {
			t.Fatalf("%s contains request content", name)
		}
	}
	for _, f := range []string{"route_reason", "candidates_json", "jev_json"} {
		var n int
		h.st.R.QueryRow(`SELECT count(*) FROM request_traces WHERE `+f+` LIKE ?`, "%"+marker+"%").Scan(&n)
		if n != 0 {
			t.Fatalf("trace column %s contains request content", f)
		}
	}
}

func TestStreamResponseCarriesHeaders(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	_, key := h.grant(grantSpec{models: cheapOnly, limit: 100_000_000})
	resp, body := h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "stream [[mock:tokens=3]]", true, nil), nil)
	frames := testutil.SSEFrames(body)
	if resp.StatusCode != http.StatusOK || frames[len(frames)-1] != "[DONE]" {
		t.Fatalf("%d %v", resp.StatusCode, frames)
	}
	id := resp.Header.Get(gateway.HeaderRequestID)
	if id == "" || resp.Header.Get(gateway.HeaderServedModel) != "mockllm/cheap-mini" || resp.Header.Get(gateway.HeaderRouteSource) != "explicit" {
		t.Fatalf("stream headers = %v", resp.Header)
	}
	if s := h.waitFinal(id); s != ledger.StateSettled {
		t.Fatalf("state = %s", s)
	}
	h.verifyLedger()
}
