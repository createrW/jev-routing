package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/config"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/router"
	"jevrouting/internal/store"
)

// 这些单元测试直接调用钩子，不启动 Bifrost，因此能在 -race 下覆盖插件自身的并发逻辑。

type unit struct {
	t   *testing.T
	ctx context.Context
	st  *store.Store
	led *ledger.Ledger
	p   *Plugin
}

func newUnit(t *testing.T, capacity int, devMode bool, storeOpts ...store.Options) *unit {
	t.Helper()
	ctx := context.Background()
	so := store.Options{}
	if len(storeOpts) > 0 {
		so = storeOpts[0]
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jev.db"), so)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.SyncDirectory(ctx, []store.Department{{ID: "platform"}}, []store.Principal{{ID: "alice", Role: "engineer", DepartmentID: "platform"}}); err != nil {
		t.Fatal(err)
	}
	_, file, _, _ := runtime.Caller(0)
	reg, err := models.Load(filepath.Join(filepath.Dir(file), "..", "..", "config", "models.yaml"), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	led := ledger.New(st, nil)
	p := New(Deps{Store: st, Ledger: led, Registry: reg, Router: router.New(jev.NewMock(4000), config.Router{StaticDefaultTier: "cheap"}, cfg.Jev),
		Policy: policy.Settings{MaxFallbacks: 2, DefaultMaxOutputTokens: 1024, TailAllowanceTokens: 512}, DefaultStrategy: router.StrategyStatic,
		DevMode: devMode, ManagerCapacity: capacity, StreamFinalizeDelay: 20 * time.Millisecond})
	t.Cleanup(func() { p.Cleanup() })
	return &unit{t: t, ctx: ctx, st: st, led: led, p: p}
}

// grant 直接写入一个 active grant，Key 为 key。
func (u *unit) grant(key, status string, models []string, limit int64, expires time.Duration) string {
	u.t.Helper()
	gid := store.NewID()
	sum := sha256.Sum256([]byte(key))
	mj, _ := json.Marshal(models)
	now := time.Now()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
			VALUES (?, 'alice', 'platform', ?, ?, 86400, 'downgrade', 'test', 'approved', 0, 0)`, []any{"app-" + gid, string(mj), max(limit, 1)}},
		{`INSERT INTO grants (id, application_id, principal_id, department_id, models_json, budget_policy, status, expires_at, vk_name, vk_id, key_prefix, key_sha256, created_at, updated_at)
			VALUES (?, ?, 'alice', 'platform', ?, 'downgrade', ?, ?, ?, ?, 'sk-bf-xx', ?, 0, 0)`,
			[]any{gid, "app-" + gid, string(mj), status, store.Millis(now.Add(expires)), "jev-grant-" + gid, "vk-" + gid, hex.EncodeToString(sum[:])}},
		{`INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at) VALUES (?, 'grant', ?, ?, 0, 0)`,
			[]any{ledger.GrantAccountID(gid), gid, limit}},
	} {
		if _, err := u.st.W.Exec(q.sql, q.args...); err != nil {
			u.t.Fatal(err)
		}
	}
	return gid
}

func httpReq(key string, body string, headers map[string]string) *schemas.HTTPRequest {
	h := map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json"}
	for k, v := range headers {
		h[k] = v
	}
	return &schemas.HTTPRequest{Method: http.MethodPost, Path: ChatCompletionsPath, Headers: h, Body: []byte(body)}
}

// admit 运行 Gate 并返回传输层 ctx 与 jev_request_id。
func (u *unit) admit(key, body string) (*schemas.BifrostContext, string, *schemas.HTTPRequest) {
	u.t.Helper()
	tctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := httpReq(key, body, nil)
	resp, err := u.p.HTTPTransportPreHook(tctx, req)
	if err != nil || resp != nil {
		u.t.Fatalf("gate rejected: %v %+v %s", err, resp, func() string {
			if resp != nil {
				return string(resp.Body)
			}
			return ""
		}())
	}
	return tctx, requestIDFromCtx(tctx), req
}

// llmCtx 模拟 Bifrost 为某个 attempt 构造的 LLM 钩子 ctx。
func llmCtx(id string, fb int) *schemas.BifrostContext {
	c := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	c.SetValue(schemas.BifrostContextKeyRequestID, id)
	c.SetValue(schemas.BifrostContextKeyFallbackIndex, fb)
	return c
}

func chatReq(model string, stream bool) *schemas.BifrostRequest {
	rt := schemas.ChatCompletionRequest
	if stream {
		rt = schemas.ChatCompletionStreamRequest
	}
	return &schemas.BifrostRequest{RequestType: rt, ChatRequest: &schemas.BifrostChatRequest{Provider: "mockllm", Model: model}}
}

func usageResp(prompt, completion int) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Usage: &schemas.BifrostLLMUsage{PromptTokens: prompt, CompletionTokens: completion}}}
}

func deltaResp(content string) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Choices: []schemas.BifrostResponseChoice{
		{ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: &schemas.ChatStreamResponseChoiceDelta{Content: &content}}}}}}
}

func (u *unit) state(id string) string {
	u.t.Helper()
	var s string
	if err := u.st.R.QueryRow(`SELECT state FROM reservations WHERE id = ?`, id).Scan(&s); err != nil {
		u.t.Fatalf("reservation %s: %v", id, err)
	}
	return s
}

func (u *unit) verify() {
	u.t.Helper()
	rep, err := u.led.Verify(u.ctx)
	if err != nil || !rep.OK() {
		u.t.Fatalf("ledger drift: %v %v", err, rep.Drifts)
	}
}

func TestGateAdmitsAndRewritesBody(t *testing.T) {
	u := newUnit(t, 0, false)
	u.grant("sk-bf-unit-1", "active", []string{"mockllm/cheap-mini", "mockllm/std-plus"}, 10_000_000, time.Hour)
	_, id, req := u.admit("sk-bf-unit-1", `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}],
		"max_tokens":300,"max_completion_tokens":200,"fallbacks":["openai/gpt-4o"],"metadata":{"a":"b"},"n":1}`)
	var body map[string]any
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["model"] != "mockllm/cheap-mini" || body["max_tokens"] != float64(200) || body["max_completion_tokens"] != float64(200) {
		t.Fatalf("rewritten body = %v", body)
	}
	if so, _ := body["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Fatalf("stream_options = %v", body["stream_options"])
	}
	if _, ok := body["metadata"]; ok {
		t.Fatalf("unknown/provider fields must be dropped: %v", body)
	}
	if _, ok := body["fallbacks"]; ok {
		t.Fatalf("cheapest candidate has no approved fallbacks, client fallbacks must not survive: %v", body["fallbacks"])
	}
	if u.state(id) != ledger.StateHeld {
		t.Fatalf("state = %s", u.state(id))
	}
}

func TestGateRejectionsWriteNoReservation(t *testing.T) {
	u := newUnit(t, 0, false)
	u.grant("sk-bf-ok", "active", []string{"mockllm/cheap-mini"}, 10_000_000, time.Hour)
	u.grant("sk-bf-revoked", "revoked", []string{"mockllm/cheap-mini"}, 10_000_000, time.Hour)
	u.grant("sk-bf-expired", "active", []string{"mockllm/cheap-mini"}, 10_000_000, -time.Minute)
	u.grant("sk-bf-poor", "active", []string{"mockllm/cheap-mini"}, 1, time.Hour)
	body := `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":"hi"}]}`
	cases := []struct {
		name   string
		req    *schemas.HTTPRequest
		status int
		code   string
	}{
		{"no key", &schemas.HTTPRequest{Method: "POST", Path: ChatCompletionsPath, Headers: map[string]string{}, Body: []byte(body)}, 401, CodeInvalidAPIKey},
		{"unknown key", httpReq("sk-bf-nope", body, nil), 401, CodeInvalidAPIKey},
		{"conflicting keys", httpReq("sk-bf-ok", body, map[string]string{"x-api-key": "sk-bf-other"}), 401, CodeInvalidAPIKey},
		{"basic auth", &schemas.HTTPRequest{Method: "POST", Path: ChatCompletionsPath, Headers: map[string]string{"Authorization": "Basic Zm9vOmJhcg=="}, Body: []byte(body)}, 401, CodeInvalidAPIKey},
		{"other endpoint", &schemas.HTTPRequest{Method: "POST", Path: "/v1/responses", Headers: map[string]string{"Authorization": "Bearer sk-bf-ok"}, Body: []byte(body)}, 403, CodeEndpointNotPermitted},
		{"forged control header", httpReq("sk-bf-ok", body, map[string]string{"x-bf-dim-grant_id": "x"}), 400, CodeInvalidRequest},
		{"x-jev header outside dev mode", httpReq("sk-bf-ok", body, map[string]string{"x-jev-strategy": "fixed_strong"}), 400, CodeInvalidRequest},
		{"streamed body", &schemas.HTTPRequest{Method: "POST", Path: ChatCompletionsPath, Headers: map[string]string{"Authorization": "Bearer sk-bf-ok"}}, 400, CodeInvalidRequest},
		{"n=2", httpReq("sk-bf-ok", `{"model":"mockllm/cheap-mini","n":2,"messages":[{"role":"user","content":"hi"}]}`, nil), 400, CodeInvalidRequest},
		{"audio part", httpReq("sk-bf-ok", `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{}}]}]}`, nil), 400, CodeInvalidRequest},
		{"revoked", httpReq("sk-bf-revoked", body, nil), 403, CodeKeyRevoked},
		{"expired", httpReq("sk-bf-expired", body, nil), 403, CodeKeyExpired},
		{"budget", httpReq("sk-bf-poor", body, nil), 402, CodeBudgetInsufficient},
	}
	for _, c := range cases {
		resp, err := u.p.HTTPTransportPreHook(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), c.req)
		if err != nil || resp == nil || resp.StatusCode != c.status {
			t.Errorf("%s: resp=%+v err=%v", c.name, resp, err)
			continue
		}
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(resp.Body, &e)
		if e.Error.Code != c.code || resp.Headers["Content-Type"] != "application/json" {
			t.Errorf("%s: body %s headers %v", c.name, resp.Body, resp.Headers)
		}
	}
	var n int
	u.st.R.QueryRow(`SELECT count(*) FROM reservations`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d reservations written by rejected requests", n)
	}
}

func TestLifecycleSettlesThroughHooks(t *testing.T) {
	u := newUnit(t, 0, false)
	u.grant("sk-bf-life", "active", []string{"mockllm/cheap-mini"}, 10_000_000, time.Hour)
	tctx, id, _ := u.admit("sk-bf-life", `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":"hi"}]}`)
	lctx := llmCtx(id, 0)
	if _, sc, _ := u.p.PreLLMHook(lctx, chatReq("cheap-mini", false)); sc != nil {
		t.Fatalf("guard rejected an approved attempt: %+v", sc.Error)
	}
	if hdr, ok := lctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string); !ok || hdr["x-jev-request-id"][0] != id {
		t.Fatalf("correlation header not set: %v", lctx.Value(schemas.BifrostContextKeyExtraHeaders))
	}
	u.p.PostLLMHook(lctx, usageResp(12, 5), nil)
	if err := u.p.HTTPTransportPostHook(tctx, nil, nil); err != nil {
		t.Fatalf("post hook must never return an error: %v", err)
	}
	if u.state(id) != ledger.StateSettled {
		t.Fatalf("state = %s", u.state(id))
	}
	meta := &schemas.HTTPResponseMetadata{StatusCode: 200, Headers: map[string]string{}}
	u.p.HTTPTransportResponseHeadersHook(tctx, nil, meta)
	if meta.Headers[HeaderRequestID] != id || meta.Headers[HeaderServedModel] != "mockllm/cheap-mini" || meta.Headers["x-request-id"] != id {
		t.Fatalf("headers = %v", meta.Headers)
	}
	var served, state string
	u.st.R.QueryRow(`SELECT served_model, settlement_state FROM request_traces WHERE jev_request_id = ?`, id).Scan(&served, &state)
	if served != "mockllm/cheap-mini" || state != ledger.StateSettled {
		t.Fatalf("trace = %s/%s", served, state)
	}
	u.verify()
}

func TestAttemptGuardFailsClosed(t *testing.T) {
	u := newUnit(t, 0, false)
	u.grant("sk-bf-guard", "active", []string{"mockllm/cheap-mini", "mockllm/strong-pro"}, 10_000_000, time.Hour)
	_, id, _ := u.admit("sk-bf-guard", `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":"hi"}]}`)
	cases := []struct {
		name string
		ctx  *schemas.BifrostContext
		req  *schemas.BifrostRequest
	}{
		{"no admission record", llmCtx("not-admitted", 0), chatReq("cheap-mini", false)},
		{"model outside route", llmCtx(id, 0), chatReq("strong-pro", false)},
		{"fallback position outside route", llmCtx(id, 1), chatReq("cheap-mini", false)},
		{"non-chat request type", llmCtx(id, 0), &schemas.BifrostRequest{RequestType: schemas.EmbeddingRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: "mockllm", Model: "cheap-mini"}}},
	}
	for _, c := range cases {
		_, sc, _ := u.p.PreLLMHook(c.ctx, c.req)
		if sc == nil || sc.Error == nil || *sc.Error.StatusCode != 403 || sc.Error.AllowFallbacks == nil || *sc.Error.AllowFallbacks {
			t.Errorf("%s: short circuit = %+v", c.name, sc)
		}
	}
	var n int
	u.st.R.QueryRow(`SELECT count(*) FROM attempts`).Scan(&n)
	if n != 0 {
		t.Fatalf("denied attempts must not be registered (%d rows)", n)
	}
}

func TestConcurrentFinalizeTriggersSettleOnce(t *testing.T) {
	u := newUnit(t, 0, false)
	u.grant("sk-bf-race", "active", []string{"mockllm/cheap-mini"}, 100_000_000, time.Hour)
	for i := 0; i < 20; i++ {
		tctx, id, _ := u.admit("sk-bf-race", `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":"hi"}]}`)
		lctx := llmCtx(id, 0)
		u.p.PreLLMHook(lctx, chatReq("cheap-mini", false))
		u.p.PostLLMHook(lctx, usageResp(10, 4), nil)
		var wg sync.WaitGroup
		for k := 0; k < 3; k++ {
			wg.Add(3)
			go func() { defer wg.Done(); u.p.HTTPTransportPostHook(tctx, nil, nil) }()
			go func() { defer wg.Done(); u.p.finalize(id, "stream_timer") }()
			go func() {
				defer wg.Done()
				u.p.HTTPTransportResponseHeadersHook(tctx, nil, &schemas.HTTPResponseMetadata{StatusCode: 200, Headers: map[string]string{}})
			}()
		}
		wg.Wait()
		if u.state(id) != ledger.StateSettled {
			t.Fatalf("state = %s", u.state(id))
		}
	}
	var settles int
	u.st.R.QueryRow(`SELECT count(*) FROM ledger_entries WHERE kind = 'settle'`).Scan(&settles)
	if settles != 20 {
		t.Fatalf("%d settle entries for 20 requests", settles)
	}
	u.verify()
}

func TestStreamTimerFinalizesWithoutPostHook(t *testing.T) {
	u := newUnit(t, 0, false)
	u.grant("sk-bf-stream", "active", []string{"mockllm/cheap-mini"}, 100_000_000, time.Hour)
	_, id, _ := u.admit("sk-bf-stream", `{"model":"mockllm/cheap-mini","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	lctx := llmCtx(id, 0)
	u.p.PreLLMHook(lctx, chatReq("cheap-mini", true))
	u.p.PostLLMHook(lctx, deltaResp("hello "), nil)
	u.p.PostLLMHook(lctx, deltaResp("world"), nil)
	lctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	u.p.PostLLMHook(lctx, usageResp(8, 2), nil)
	deadline := time.Now().Add(3 * time.Second)
	for u.state(id) == ledger.StateHeld && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if u.state(id) != ledger.StateSettled {
		t.Fatalf("stream timer did not finalize: %s", u.state(id))
	}
	u.verify()
}

func TestStreamTimerWaitsForInflightFallbackAttempt(t *testing.T) {
	u := newUnit(t, 0, false)
	u.p.d.DefaultStrategy = router.StrategyFixedStrong // 范围 [cheap, std]：主模型 std-plus，fallback cheap-mini
	u.grant("sk-bf-fbtimer", "active", []string{"mockllm/cheap-mini", "mockllm/std-plus"}, 100_000_000, time.Hour)
	_, id, _ := u.admit("sk-bf-fbtimer", `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	st := u.p.mgr.Get(id)
	if len(st.Chain) < 2 {
		t.Fatalf("route has no fallback: %+v", st.Chain)
	}
	l0 := llmCtx(id, 0)
	u.p.PreLLMHook(l0, chatReq("std-plus", true))
	status := 502
	u.p.PostLLMHook(l0, nil, &schemas.BifrostError{StatusCode: &status}) // 主 attempt 在发出内容前失败，定时器启动
	l1 := llmCtx(id, 1)
	if _, sc, _ := u.p.PreLLMHook(l1, chatReq("cheap-mini", true)); sc != nil {
		t.Fatalf("fallback attempt denied: %+v", sc)
	}
	time.Sleep(150 * time.Millisecond) // 远超 20ms 的兜底延迟，fallback 仍在进行
	if u.state(id) != ledger.StateHeld {
		t.Fatalf("timer finalized while the fallback attempt was in flight: %s", u.state(id))
	}
	u.p.PostLLMHook(l1, deltaResp("ok"), nil)
	l1.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	u.p.PostLLMHook(l1, usageResp(8, 2), nil)
	deadline := time.Now().Add(3 * time.Second)
	for u.state(id) == ledger.StateHeld && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if u.state(id) != ledger.StateSettled {
		t.Fatalf("want settled after the fallback completes, got %s", u.state(id))
	}
	u.verify()
}

// fallback attempt 永不终态（例如上游没有回调）时，兜底定时器只顺延到 StreamFinalizeMaxWait，之后照常 Finalize，
// 未终态的 attempt 交给对账，而不是无限顺延。
func TestStreamTimerStopsWaitingAfterMaxWait(t *testing.T) {
	u := newUnit(t, 0, false)
	u.p.d.DefaultStrategy = router.StrategyFixedStrong
	u.p.d.StreamFinalizeMaxWait = 200 * time.Millisecond
	u.grant("sk-bf-fbstuck", "active", []string{"mockllm/cheap-mini", "mockllm/std-plus"}, 100_000_000, time.Hour)
	_, id, _ := u.admit("sk-bf-fbstuck", `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	l0 := llmCtx(id, 0)
	u.p.PreLLMHook(l0, chatReq("std-plus", true))
	status := 502
	u.p.PostLLMHook(l0, nil, &schemas.BifrostError{StatusCode: &status})
	if _, sc, _ := u.p.PreLLMHook(llmCtx(id, 1), chatReq("cheap-mini", true)); sc != nil {
		t.Fatalf("fallback attempt denied: %+v", sc)
	}
	deadline := time.Now().Add(3 * time.Second)
	for u.state(id) == ledger.StateHeld && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := u.state(id); got != ledger.StateUsageUnknown {
		t.Fatalf("want usage_unknown once the max wait elapses with a stuck attempt, got %s", got)
	}
	u.verify()
}

func TestDisconnectAfterContentIsAmbiguous(t *testing.T) {
	u := newUnit(t, 0, false)
	u.grant("sk-bf-cut", "active", []string{"mockllm/cheap-mini"}, 100_000_000, time.Hour)
	tctx, id, _ := u.admit("sk-bf-cut", `{"model":"mockllm/cheap-mini","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	lctx := llmCtx(id, 0)
	u.p.PreLLMHook(lctx, chatReq("cheap-mini", true))
	u.p.PostLLMHook(lctx, deltaResp("partial output"), nil)
	lctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	status := 499
	u.p.PostLLMHook(lctx, nil, &schemas.BifrostError{StatusCode: &status, Type: schemas.Ptr("request_cancelled"),
		ExtraFields: schemas.BifrostErrorExtraFields{BilledUsage: &schemas.BifrostLLMUsage{PromptTokens: 9, CompletionTokens: 3, Estimation: &schemas.TokenUsageEstimation{}}}})
	u.p.HTTPTransportPostHook(tctx, nil, nil)
	if u.state(id) != ledger.StateUsageUnknown {
		t.Fatalf("state = %s", u.state(id))
	}
	var delivered int64
	u.st.R.QueryRow(`SELECT delivered_output_tokens_est FROM attempts WHERE reservation_id = ?`, id).Scan(&delivered)
	if delivered < 7 { // "partial output" = 14 字节 → 至少 7 个 token 的保守估算
		t.Fatalf("delivered estimate = %d", delivered)
	}
	u.verify()
}

func TestCapacityAndShortCircuitRelease(t *testing.T) {
	u := newUnit(t, 1, false)
	u.grant("sk-bf-cap", "active", []string{"mockllm/cheap-mini"}, 100_000_000, time.Hour)
	tctx, id, _ := u.admit("sk-bf-cap", `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":"hi"}]}`)
	resp, _ := u.p.HTTPTransportPreHook(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		httpReq("sk-bf-cap", `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":"hi"}]}`, nil))
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("capacity full: %+v", resp)
	}
	// 后续插件在 PreHook 短路：没有 LLM 钩子、没有 HTTPTransportPostHook，只有响应头钩子运行。
	u.p.HTTPTransportResponseHeadersHook(tctx, nil, &schemas.HTTPResponseMetadata{StatusCode: 451, Headers: map[string]string{}})
	if u.state(id) != ledger.StateReleased {
		t.Fatalf("short-circuited request must release its reservation: %s", u.state(id))
	}
	u.verify()
}

func TestPerGrantInFlightLimit(t *testing.T) {
	u := newUnit(t, 0, false)
	u.p.d.MaxInFlightPerGrant = 1
	u.grant("sk-bf-busy", "active", []string{"mockllm/cheap-mini"}, 100_000_000, time.Hour)
	u.grant("sk-bf-other", "active", []string{"mockllm/cheap-mini"}, 100_000_000, time.Hour)
	body := `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":"hi"}]}`
	tctx, id, _ := u.admit("sk-bf-busy", body)
	resp, err := u.p.HTTPTransportPreHook(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), httpReq("sk-bf-busy", body, nil))
	if err != nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second in-flight request on the same grant: %+v %v", resp, err)
	}
	var e struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(resp.Body, &e)
	if e.Error.Code != CodeRateLimited || e.Error.Type != "rate_limit_error" {
		t.Fatalf("429 body: %s", resp.Body)
	}
	u.admit("sk-bf-other", body) // 其他 grant 不受影响
	lctx := llmCtx(id, 0)
	u.p.PreLLMHook(lctx, chatReq("cheap-mini", false))
	u.p.PostLLMHook(lctx, usageResp(5, 5), nil)
	u.p.HTTPTransportPostHook(tctx, nil, nil)
	u.admit("sk-bf-busy", body) // 第一个请求结算后可以再次准入
	var n int
	u.st.R.QueryRow(`SELECT count(*) FROM reservations`).Scan(&n)
	if n != 3 {
		t.Fatalf("reservations = %d, want 3 (the 429 must not reserve)", n)
	}
	u.verify()
}

func TestDrainingRejectsAndDrainFinalizes(t *testing.T) {
	u := newUnit(t, 0, false)
	u.p.d.StreamFinalizeDelay = time.Hour // 兜底定时器不会在测试期间触发
	u.grant("sk-bf-drain", "active", []string{"mockllm/cheap-mini"}, 100_000_000, time.Hour)
	stream := `{"model":"mockllm/cheap-mini","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	// 请求 1：流已结束且末帧带 usage，只差兜底结算；请求 2：已交付内容但没有 usage。
	_, done, _ := u.admit("sk-bf-drain", stream)
	l1 := llmCtx(done, 0)
	u.p.PreLLMHook(l1, chatReq("cheap-mini", true))
	u.p.PostLLMHook(l1, deltaResp("hello"), nil)
	l1.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	u.p.PostLLMHook(l1, usageResp(8, 2), nil)
	_, cut, _ := u.admit("sk-bf-drain", stream)
	l2 := llmCtx(cut, 0)
	u.p.PreLLMHook(l2, chatReq("cheap-mini", true))
	u.p.PostLLMHook(l2, deltaResp("partial"), nil)

	u.p.SetDraining()
	resp, err := u.p.HTTPTransportPreHook(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), httpReq("sk-bf-drain", stream, nil))
	if err != nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(resp.Body), CodeDraining) {
		t.Fatalf("draining must reject new requests with 503: %+v %v", resp, err)
	}
	if n := u.p.Drain(context.Background()); n != 2 {
		t.Fatalf("drain finalized %d requests, want 2", n)
	}
	if u.state(done) != ledger.StateSettled || u.state(cut) != ledger.StateUsageUnknown {
		t.Fatalf("after drain: %s / %s", u.state(done), u.state(cut))
	}
	if n := u.p.Drain(context.Background()); n != 0 {
		t.Fatalf("second drain must have nothing left, got %d", n)
	}
	var n int
	u.st.R.QueryRow(`SELECT count(*) FROM reservations`).Scan(&n)
	if n != 2 {
		t.Fatalf("the draining 503 must not reserve: %d reservations", n)
	}
	u.verify()
}

func TestFinalizeRetriesWhileTheDatabaseIsBusy(t *testing.T) {
	u := newUnit(t, 0, false, store.Options{BusyTimeout: 20 * time.Millisecond})
	u.grant("sk-bf-busy-db", "active", []string{"mockllm/cheap-mini"}, 100_000_000, time.Hour)
	tctx, id, _ := u.admit("sk-bf-busy-db", `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":"hi"}]}`)
	lctx := llmCtx(id, 0)
	u.p.PreLLMHook(lctx, chatReq("cheap-mini", false))
	u.p.PostLLMHook(lctx, usageResp(10, 4), nil)
	// 另一个连接持有写锁 400 ms：结算的第一次尝试得到 SQLITE_BUSY，按退避重试后成功。
	locker, err := sql.Open("sqlite3", "file:"+u.st.Path+"?_txlock=immediate&_busy_timeout=1000")
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	tx, err := locker.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE departments SET updated_at = updated_at WHERE 1 = 0`); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(400 * time.Millisecond)
		tx.Rollback()
		close(released)
	}()
	start := time.Now()
	u.p.HTTPTransportPostHook(tctx, nil, nil)
	<-released
	if u.state(id) != ledger.StateSettled {
		t.Fatalf("finalize must retry through SQLITE_BUSY: state %s after %v", u.state(id), time.Since(start))
	}
	if time.Since(start) < 300*time.Millisecond {
		t.Fatalf("finalize returned before the lock was released (%v): the busy path was not exercised", time.Since(start))
	}
	var settles int
	if err := u.st.R.QueryRow(`SELECT count(*) FROM ledger_entries WHERE kind = 'settle' AND reservation_id = ?`, id).Scan(&settles); err != nil || settles != 1 {
		t.Fatalf("settle entries = %d (%v), want exactly 1", settles, err)
	}
	u.verify()
}

// 超长 model 在解析阶段即被拒绝（400），不进入追踪库。
func TestOverlongModelIsRejected(t *testing.T) {
	u := newUnit(t, 0, false)
	u.grant("sk-bf-longmodel", "active", []string{"mockllm/cheap-mini"}, 10_000_000, time.Hour)
	long := strings.Repeat("m", maxModelBytes+1)
	resp, err := u.p.HTTPTransportPreHook(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		httpReq("sk-bf-longmodel", `{"model":"`+long+`","messages":[{"role":"user","content":"hi"}]}`, nil))
	if err != nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("overlong model: %+v %v", resp, err)
	}
	if _, e := parseCanonical([]byte(`{"model":"` + strings.Repeat("m", maxModelBytes) + `","messages":[]}`)); e != nil && strings.Contains(e.Message, "too long") {
		t.Fatalf("model at the limit must not be rejected as too long: %+v", e)
	}
	var n int
	u.st.R.QueryRow(`SELECT count(*) FROM request_traces WHERE length(requested_model) > ?`, maxModelBytes).Scan(&n)
	if n != 0 {
		t.Fatalf("%d traces hold an overlong requested_model", n)
	}
}

// 纵深防御：即使调用方绕过解析，写入追踪的 requested_model 也不超过上限，且不切断多字节字符。
func TestTraceTruncatesRequestedModel(t *testing.T) {
	u := newUnit(t, 0, false)
	gid := u.grant("sk-bf-trunc", "active", []string{"mockllm/cheap-mini"}, 10_000_000, time.Hour)
	g := store.GrantInfo{ID: gid, PrincipalID: "alice", DepartmentID: "platform"}
	// 127 个 ASCII + 多字节字符：第 128 字节落在字符中间，必须回退到字符边界。
	model := strings.Repeat("a", maxModelBytes-1) + strings.Repeat("中", 50)
	id := store.NewID()
	snap := &traceSnapshot{Endpoint: ChatCompletionsPath, RequestedModel: model, ReceivedAt: time.Now()}
	if err := u.p.insertTrace(u.ctx, id, &g, snap, errInvalidRequest("x")); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := u.st.R.QueryRow(`SELECT requested_model FROM request_traces WHERE jev_request_id = ?`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) > maxModelBytes || got != strings.Repeat("a", maxModelBytes-1) {
		t.Fatalf("requested_model = %d bytes %q", len(got), got)
	}
}

// 心跳过期的未结算请求不再算作进行中，清扫器得以接管（Finalize 持续失败时预留不会永久冻结）。
func TestManagerActiveHonorsHeartbeat(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := NewManager(0, 30*time.Second, time.Minute, func() time.Time { return now })
	s := &reqState{ID: "r1", Grant: store.GrantInfo{ID: "g"}}
	if err := m.Add(s, 0); err != nil {
		t.Fatal(err)
	}
	now = now.Add(59 * time.Second)
	if !m.Active("r1") {
		t.Fatal("fresh heartbeat must be active")
	}
	m.Touch(s)
	now = now.Add(59 * time.Second)
	if !m.Active("r1") {
		t.Fatal("Touch must renew the heartbeat")
	}
	now = now.Add(2 * time.Second)
	if m.Active("r1") {
		t.Fatal("stale heartbeat must not be active")
	}
}

// 心跳过期超过 staleAfter+linger 且未结算的状态被清扫，释放容量与每 grant 在途名额；未过期的保留。
func TestManagerSweepDropsStuckUnfinalized(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := NewManager(1, 30*time.Second, time.Minute, func() time.Time { return now })
	s := &reqState{ID: "r1", Grant: store.GrantInfo{ID: "g"}}
	if err := m.Add(s, 1); err != nil {
		t.Fatal(err)
	}
	now = now.Add(80 * time.Second) // 已过期但未超过 staleAfter+linger
	m.Sweep()
	if m.Len() != 1 {
		t.Fatal("unfinalized state swept before staleAfter+linger")
	}
	now = now.Add(11 * time.Second)
	m.Sweep()
	if m.Len() != 0 {
		t.Fatal("stuck unfinalized state must be swept")
	}
	if err := m.Add(&reqState{ID: "r2", Grant: store.GrantInfo{ID: "g"}}, 1); err != nil {
		t.Fatalf("swept state must free capacity and the per-grant slot: %v", err)
	}
}

// Finalize 失败后按退避自动重试直到成功，预留不会停留在 held。
func TestFinalizeFailureIsRetriedWithBackoff(t *testing.T) {
	u := newUnit(t, 0, false)
	u.p.d.FinalizeRetryInitial, u.p.d.FinalizeRetryMax = 30*time.Millisecond, 100*time.Millisecond
	u.grant("sk-bf-retry", "active", []string{"mockllm/cheap-mini"}, 100_000_000, time.Hour)
	tctx, id, _ := u.admit("sk-bf-retry", `{"model":"mockllm/cheap-mini","messages":[{"role":"user","content":"hi"}]}`)
	lctx := llmCtx(id, 0)
	u.p.PreLLMHook(lctx, chatReq("cheap-mini", false))
	u.p.PostLLMHook(lctx, usageResp(10, 4), nil)
	// 触发器让结算写入失败（非 busy 错误，不走内部重试）。
	if _, err := u.st.W.Exec(`CREATE TRIGGER fail_settle BEFORE INSERT ON ledger_entries WHEN NEW.kind = 'settle'
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	u.p.HTTPTransportPostHook(tctx, nil, nil)
	if u.state(id) != ledger.StateHeld {
		t.Fatalf("finalize should have failed: %s", u.state(id))
	}
	time.Sleep(100 * time.Millisecond) // 让至少一次重试也失败，确认失败后仍会继续重试
	if _, err := u.st.W.Exec(`DROP TRIGGER fail_settle`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for u.state(id) == ledger.StateHeld && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if u.state(id) != ledger.StateSettled {
		t.Fatalf("failed finalize was not retried: %s", u.state(id))
	}
	u.verify()
}
