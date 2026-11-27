package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/gateway"
	"jevrouting/internal/router"
	"jevrouting/internal/testutil"
)

var (
	cheapOnly = []string{"mockllm/cheap-mini"}
	cheapStd  = []string{"mockllm/cheap-mini", "mockllm/std-plus"}
	allModels = []string{"mockllm/cheap-mini", "mockllm/std-plus", "mockllm/strong-pro"}
)

func TestGateRejectsExpiredAndRevokedKeysBeforeProvider(t *testing.T) { // AE1、AE2
	h := newHarness(t, harnessOpts{})
	_, expired := h.grant(grantSpec{models: cheapOnly, limit: 1_000_000, expires: -time.Minute})
	resp, body := h.chat(expired, testutil.ChatJSON("mockllm/cheap-mini", "hi", false, nil), nil)
	if resp.StatusCode != http.StatusForbidden || errorCode(t, body) != gateway.CodeKeyExpired {
		t.Fatalf("expired key: %d %s", resp.StatusCode, body)
	}
	id := resp.Header.Get(gateway.HeaderRequestID)
	if id == "" || resp.Header.Get(gateway.HeaderRejectCode) != gateway.CodeKeyExpired {
		t.Fatalf("rejection headers missing: %v", resp.Header)
	}
	if tr := h.trace(id); tr.Decision != "rejected" || tr.RejectCode != gateway.CodeKeyExpired {
		t.Fatalf("rejection trace = %+v", tr)
	}
	// grant 已撤销但 Bifrost 中的 VK 仍为 active：网关先行拒绝。
	_, revoked := h.grant(grantSpec{models: cheapOnly, limit: 1_000_000, status: "revoked"})
	resp, body = h.chat(revoked, testutil.ChatJSON("mockllm/cheap-mini", "hi", false, nil), nil)
	if resp.StatusCode != http.StatusForbidden || errorCode(t, body) != gateway.CodeKeyRevoked {
		t.Fatalf("revoked key: %d %s", resp.StatusCode, body)
	}
	if n := h.count(`SELECT count(*) FROM reservations`); n != 0 {
		t.Fatalf("%d reservations created for rejected keys", n)
	}
	if recs := h.stack.Mock.Requests(""); len(recs) != 0 {
		t.Fatalf("provider called for rejected keys: %+v", recs)
	}
}

func TestGateRoutesWithinScopeAndRefusesUnpermittedExplicitModel(t *testing.T) { // AE3
	h := newHarness(t, harnessOpts{strategy: router.StrategyJev})
	_, key := h.grant(grantSpec{models: cheapStd, limit: 10_000_000})
	resp, body := h.chat(key, testutil.ChatJSON("mockllm/strong-pro", "hi", false, nil), nil)
	if resp.StatusCode != http.StatusForbidden || errorCode(t, body) != gateway.CodeModelNotPermitted {
		t.Fatalf("explicit unpermitted model: %d %s", resp.StatusCode, body)
	}
	// mock Jev 把“逐步证明”判为 complex_reasoning → strong；范围只有 cheap/std，使用 std。
	resp, body = h.chat(key, testutil.ChatJSON("auto", "Please prove step by step that the loop terminates.", false, nil), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auto request: %d %s", resp.StatusCode, body)
	}
	id := resp.Header.Get(gateway.HeaderRequestID)
	if resp.Header.Get(gateway.HeaderTargetModel) != "mockllm/std-plus" || resp.Header.Get(gateway.HeaderRouteSource) != "jev" {
		t.Fatalf("headers = %v", resp.Header)
	}
	recs := h.stack.Mock.Requests(id)
	if len(recs) != 1 || recs[0].Model != "std-plus" {
		t.Fatalf("provider saw %+v, want std-plus with the jev_request_id correlation header", recs)
	}
	tr := h.trace(id)
	if !strings.Contains(tr.CandidatesJSON, "permission/scope_limited") || !strings.Contains(tr.JevJSON, "complex_reasoning") {
		t.Fatalf("trace = %+v", tr)
	}
	if h.waitFinal(id) != "settled" {
		t.Fatalf("state = %s", h.reservationState(id))
	}
	h.verifyLedger()
}

func TestGateRejectsForeignKeysConflictingCredentialsAndOtherEndpoints(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	foreign := h.stack.CreateVK("console-made", []string{"cheap-mini"})
	_, key := h.grant(grantSpec{models: cheapOnly, limit: 1_000_000})
	body := testutil.ChatJSON("mockllm/cheap-mini", "hi", false, nil)
	for name, hdr := range map[string]map[string]string{
		"console VK without grant":  {"Authorization": "Bearer " + foreign.Value},
		"two different credentials": {"Authorization": "Bearer " + key, "x-bf-vk": foreign.Value},
		"no credential":             {},
	} {
		resp, b := h.stack.Do(http.MethodPost, "/v1/chat/completions", body, hdr)
		if resp.StatusCode != http.StatusUnauthorized || errorCode(t, b) != gateway.CodeInvalidAPIKey {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	for _, ep := range []struct{ method, path string }{{http.MethodGet, "/v1/models"}, {http.MethodPost, "/v1/responses"}, {http.MethodPost, "/v1/embeddings"}} {
		resp, b := h.stack.Do(ep.method, ep.path, []byte(`{"model":"mockllm/cheap-mini","input":"hi"}`), map[string]string{"Authorization": "Bearer " + key})
		if resp.StatusCode != http.StatusForbidden || errorCode(t, b) != gateway.CodeEndpointNotPermitted {
			t.Errorf("%s %s: %d %s", ep.method, ep.path, resp.StatusCode, b)
		}
	}
	if recs := h.stack.Mock.Requests(""); len(recs) != 0 {
		t.Fatalf("provider called: %+v", recs)
	}
}

// reserveFor 用一个探测 grant 发同样的请求，从追踪中读出预留额 W。
func (h *harness) reserveFor(body []byte) int64 {
	h.t.Helper()
	_, probe := h.grant(grantSpec{models: cheapOnly, limit: 1_000_000_000})
	resp, b := h.chat(probe, body, nil)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("probe request: %d %s", resp.StatusCode, b)
	}
	id := resp.Header.Get(gateway.HeaderRequestID)
	h.waitFinal(id)
	return h.trace(id).Reserve
}

func TestConcurrentStreamingAdmissionMatchesBudget(t *testing.T) { // AE5（准入与结算）
	h := newHarness(t, harnessOpts{})
	body := testutil.ChatJSON("mockllm/cheap-mini", "count to three [[mock:ttft_ms=1500]] [[mock:tokens=3]]", true, nil)
	w := h.reserveFor(testutil.ChatJSON("mockllm/cheap-mini", "count to three [[mock:ttft_ms=1500]] [[mock:tokens=3]]", false, nil))
	gid, key := h.grant(grantSpec{models: cheapOnly, limit: 10*w + w/2})
	h.stack.Mock.Reset()

	type result struct {
		status int
		id     string
		body   []byte
	}
	results := make([]result, 30)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, b := h.chat(key, body, nil)
			results[i] = result{resp.StatusCode, resp.Header.Get(gateway.HeaderRequestID), b}
		}(i)
	}
	wg.Wait()
	ok, short := 0, 0
	for _, r := range results {
		switch r.status {
		case http.StatusOK:
			ok++
		case http.StatusPaymentRequired:
			short++
			var e struct {
				Error map[string]any `json:"error"`
			}
			_ = json.Unmarshal(r.body, &e)
			if e.Error["required_micros"] == nil || e.Error["held_micros"] == nil || e.Error["remaining_micros"] == nil {
				t.Errorf("402 body lacks remaining/held/required: %s", r.body)
			}
		default:
			t.Errorf("unexpected status %d: %s", r.status, r.body)
		}
	}
	if ok != 10 || short != 20 {
		t.Fatalf("admitted %d, refused %d; want 10 and 20 (W=%d, limit=%d)", ok, short, w, 10*w+w/2)
	}
	if n := len(h.stack.Mock.Requests("")); n != 10 {
		t.Fatalf("provider received %d calls, want exactly 10", n)
	}
	for _, r := range results {
		if r.status == http.StatusOK {
			if s := h.waitFinal(r.id); s != "settled" {
				t.Errorf("request %s ended %s", r.id, s)
			}
		}
	}
	if b := h.balance(gid); b.HeldMicros != 0 {
		t.Fatalf("held after all settled = %d", b.HeldMicros)
	}
	h.verifyLedger()
}

func TestBudgetDowngradeAndExplicitInsufficientBudget(t *testing.T) { // AE7
	h := newHarness(t, harnessOpts{strategy: router.StrategyFixedStrong})
	_, key := h.grant(grantSpec{models: allModels, limit: 1_000}) // 只放得下 cheap-mini
	resp, body := h.chat(key, testutil.ChatJSON("auto", "hi there", false, nil), nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get(gateway.HeaderTargetModel) != "mockllm/cheap-mini" {
		t.Fatalf("downgrade: %d %s %v", resp.StatusCode, body, resp.Header)
	}
	if tr := h.trace(resp.Header.Get(gateway.HeaderRequestID)); !strings.Contains(tr.CandidatesJSON, `"budget_downgrade":true`) {
		t.Fatalf("trace must record budget_downgrade: %s", tr.CandidatesJSON)
	}
	resp, body = h.chat(key, testutil.ChatJSON("mockllm/strong-pro", "hi there", false, nil), nil)
	if resp.StatusCode != http.StatusPaymentRequired || errorCode(t, body) != gateway.CodeBudgetInsufficient {
		t.Fatalf("explicit strong over budget must be refused, not substituted: %d %s", resp.StatusCode, body)
	}
	var e struct {
		Error map[string]any `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	if e.Error["required_micros"] == nil || e.Error["remaining_micros"] == nil {
		t.Fatalf("402 body = %s", body)
	}
}

func TestCapacityFullFailsClosed(t *testing.T) {
	h := newHarness(t, harnessOpts{capacity: 1})
	_, key := h.grant(grantSpec{models: cheapOnly, limit: 10_000_000})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.stack.BaseURL+"/v1/chat/completions",
		bytes.NewReader(testutil.ChatJSON("mockllm/cheap-mini", "hold [[mock:hang]] [[mock:tokens=1]]", true, nil)))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	go func() { _, _ = bufio.NewReader(resp.Body).ReadString('\x00') }()
	testutil.Eventually(t, 5*time.Second, "first request reaches the provider", func() bool { return len(h.stack.Mock.Requests("")) == 1 })
	r2, b2 := h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "second", false, nil), nil)
	if r2.StatusCode != http.StatusServiceUnavailable || errorCode(t, b2) != gateway.CodeLedgerUnavailable {
		t.Fatalf("capacity full: %d %s", r2.StatusCode, b2)
	}
}

func TestJevTimeoutFallsBackToStaticRules(t *testing.T) { // AE8
	h := newHarness(t, harnessOpts{strategy: router.StrategyJev, devMode: true})
	_, key := h.grant(grantSpec{models: allModels, limit: 100_000_000})
	resp, body := h.chat(key, testutil.ChatJSON("auto", "what is the capital of France", false, nil), map[string]string{gateway.HeaderMockFault: "timeout"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	tr := h.trace(resp.Header.Get(gateway.HeaderRequestID))
	if tr.RouteSource != router.SourceStaticFallback || tr.RouteReason != router.ReasonJevTimeout {
		t.Fatalf("trace = %+v, want static_fallback/jev_timeout", tr)
	}
}

func TestRequestNormalization(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	_, key := h.grant(grantSpec{models: cheapOnly, limit: 100_000_000})
	resp, body := h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "hi", false, map[string]any{"n": 2}), nil)
	if resp.StatusCode != http.StatusBadRequest || errorCode(t, body) != gateway.CodeInvalidRequest {
		t.Fatalf("n=2: %d %s", resp.StatusCode, body)
	}
	// 两个上限同时出现：取较小者并写回所有字段，provider 实际生成的 token 数可以证明。
	resp, body = h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "hi [[mock:tokens=40]]", false,
		map[string]any{"max_tokens": 30, "max_completion_tokens": 20}), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("max tokens: %d %s", resp.StatusCode, body)
	}
	if recs := h.stack.Mock.Requests(resp.Header.Get(gateway.HeaderRequestID)); len(recs) != 1 || recs[0].CompletionTokens != 20 {
		t.Fatalf("provider generated %+v, want the smaller cap 20", recs)
	}
	for _, hdr := range []string{"x-bf-dim-grant_id", "x-bf-parent-request-id", "x-bf-direct-key", "x-bf-eh-foo"} {
		resp, body = h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "hi", false, nil), map[string]string{hdr: "forged"})
		if resp.StatusCode != http.StatusBadRequest || errorCode(t, body) != gateway.CodeInvalidRequest {
			t.Errorf("forged %s: %d %s", hdr, resp.StatusCode, body)
		}
	}
	// 客户端的 fallbacks 被丢弃：主模型失败后不会去调用客户端指定的模型。
	resp, _ = h.chat(key, testutil.ChatJSON("mockllm/cheap-mini", "hi [[mock:status=500]]", false,
		map[string]any{"fallbacks": []string{"mockllm/strong-pro"}}), nil)
	for _, r := range h.stack.Mock.Requests(resp.Header.Get(gateway.HeaderRequestID)) {
		if r.Model != "cheap-mini" {
			t.Fatalf("client-supplied fallback reached the provider: %+v", r)
		}
	}
}

func TestJevControlHeadersOnlyInDevMode(t *testing.T) {
	prod := newHarness(t, harnessOpts{})
	_, key := prod.grant(grantSpec{models: cheapOnly, limit: 100_000_000})
	for _, hdr := range []string{gateway.HeaderStrategy, gateway.HeaderMockFault, "x-jev-anything"} {
		resp, body := prod.chat(key, testutil.ChatJSON("auto", "hi", false, nil), map[string]string{hdr: "fixed_strong"})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("non-dev %s: %d %s", hdr, resp.StatusCode, body)
		}
	}
}

func TestDevModeStrategyOverrideNeedsGrantPermission(t *testing.T) {
	h := newHarness(t, harnessOpts{devMode: true})
	_, plain := h.grant(grantSpec{models: allModels, limit: 100_000_000})
	_, eval := h.grant(grantSpec{models: allModels, limit: 100_000_000, override: true})
	resp, body := h.chat(plain, testutil.ChatJSON("auto", "hi", false, nil), map[string]string{"x-jev-other": "1"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("dev mode must still reject other x-jev-* headers: %d %s", resp.StatusCode, body)
	}
	resp, _ = h.chat(plain, testutil.ChatJSON("auto", "hi", false, nil), map[string]string{gateway.HeaderStrategy: "fixed_strong"})
	if resp.Header.Get(gateway.HeaderRouteSource) == router.SourceFixed {
		t.Fatalf("strategy override must not apply to a grant without allow_strategy_override")
	}
	resp, _ = h.chat(eval, testutil.ChatJSON("auto", "hi", false, nil), map[string]string{gateway.HeaderStrategy: "fixed_strong"})
	if resp.Header.Get(gateway.HeaderRouteSource) != router.SourceFixed || resp.Header.Get(gateway.HeaderTargetModel) != "mockllm/strong-pro" {
		t.Fatalf("eval grant override: %v", resp.Header)
	}
}

func TestFeasibilityFailureDoesNotCallJev(t *testing.T) {
	h := newHarness(t, harnessOpts{strategy: router.StrategyJev})
	_, key := h.grant(grantSpec{models: allModels, limit: 1})
	resp, body := h.chat(key, testutil.ChatJSON("auto", "what is the capital of France", false, nil), nil)
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if n := h.jev.calls.Load(); n != 0 {
		t.Fatalf("Jev was called %d times for a request that failed the feasibility precheck", n)
	}
}
