package byok

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"

	"jevrouting/internal/config"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/policy"
	"jevrouting/internal/ratelimit"
	"jevrouting/internal/router"
	"jevrouting/internal/ssrf"
	"jevrouting/internal/store"
)

type memTokenLookup map[string]string

func (m memTokenLookup) Lookup(tok string) (string, bool) {
	id, ok := m[tok]
	return id, ok
}

type byokHarness struct {
	t      *testing.T
	st     *store.Store
	led    *ledger.Ledger
	svc    *Service
	gw     *Gateway
	tokens map[string]string
	ln     net.Listener
	srv    *fasthttp.Server
	base   string
}

func newByokHarness(t *testing.T, authLim *ratelimit.Limiter) *byokHarness {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jev.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	depts := []store.Department{
		{ID: "platform", Name: "平台部"},
		{ID: "research", Name: "研究部"},
	}
	teams := []store.Team{
		{ID: "infra", DepartmentID: "platform", Name: "基础架构"},
		{ID: "nlp", DepartmentID: "research", Name: "自然语言"},
	}
	principals := []store.Principal{
		{ID: "alice", Name: "Alice", Role: "employee", DepartmentID: "platform", TeamID: "infra", Active: true},
		{ID: "carol", Name: "Carol", Role: "employee", DepartmentID: "research", TeamID: "nlp", Active: true},
		{ID: "grace", Name: "Grace", Role: "executive", Active: true}, // 无部门也可使用 BYOK
		{ID: "suspended_user", Name: "Suspended", Role: "employee", DepartmentID: "platform", TeamID: "infra", Active: true},
	}
	if _, err := st.SyncDirectory(ctx, depts, teams, principals); err != nil {
		t.Fatal(err)
	}
	if _, err := st.W.Exec(`UPDATE principals SET ai_suspended = 1, suspended_at = 1, suspended_by = 'root', suspended_reason = 'test' WHERE id = 'suspended_user'`); err != nil {
		t.Fatal(err)
	}

	toks := map[string]string{
		"alice":          "tok-alice-0123456789abcdef0123456789abcdef",
		"carol":          "tok-carol-0123456789abcdef0123456789abcdef",
		"grace":          "tok-grace-0123456789abcdef0123456789abcdef",
		"suspended_user": "tok-susp-0123456789abcdef0123456789abcdef",
	}
	lookup := memTokenLookup{}
	for pid, tok := range toks {
		lookup[tok] = pid
	}

	masterKey, _, err := LoadMasterKey(func(k string) string {
		if k == EnvMasterKey {
			return strings.Repeat("11", 32)
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	allowLoopback, _ := ssrf.ParseCIDRs([]string{"127.0.0.0/8", "::1/128"})
	svc := NewService(ServiceConfig{
		Store:                      st,
		MasterKey:                  masterKey,
		KeyID:                      "v1",
		AllowedPrivate:             allowLoopback,
		AllowHTTPForAllowedPrivate: true,
	})
	led := ledger.New(st, nil).WithQuota(ledger.QuotaConfig{DailyBaseMicros: 25_000_000, MaxExtraPerDayMicros: 100_000_000, Location: time.UTC})
	cfg := config.Defaults()
	cfg.Reconcile.ProviderRequestTimeout = config.Duration(5 * time.Second)
	cfg.Reconcile.StreamIdleTimeout = config.Duration(3 * time.Second)
	cfg.Reconcile.MaxStreamDuration = config.Duration(10 * time.Second)

	rtr := router.New(jev.NewMock(4000), cfg.Router, cfg.Jev)
	gw := NewGateway(GatewayDeps{
		Service:                    svc,
		Store:                      st,
		Ledger:                     led,
		Router:                     rtr,
		Policy:                     policy.Settings{MaxFallbacks: 2, DefaultMaxOutputTokens: 1024, TailAllowanceTokens: 512, CapabilityFloor: true},
		DefaultStrategy:            router.StrategyJev,
		Tokens:                     lookup,
		DevMode:                    true,
		Reconcile:                  cfg.Reconcile,
		AllowedPrivate:             allowLoopback,
		AllowHTTPForAllowedPrivate: true,
		AuthLimiter:                authLim,
		MaxInFlightGlobal:          32,
		MaxInFlightPerConn:         4,
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &fasthttp.Server{Handler: gw.HandleFastHTTP}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		gw.Drain(ctx)
		_ = srv.Shutdown()
	})

	return &byokHarness{
		t:      t,
		st:     st,
		led:    led,
		svc:    svc,
		gw:     gw,
		tokens: toks,
		ln:     ln,
		srv:    srv,
		base:   "http://" + ln.Addr().String(),
	}
}

func (h *byokHarness) doJSON(method, path, token string, body any, headers map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func (h *byokHarness) verifyLedgerZeroDrift() {
	h.t.Helper()
	rep, err := h.led.Verify(context.Background())
	if err != nil || !rep.OK() {
		h.t.Fatalf("ledger drift detected: err=%v drifts=%+v", err, rep.Drifts)
	}
}

func TestServiceValidationAndCrossUserIsolation(t *testing.T) {
	h := newByokHarness(t, nil)
	ctx := context.Background()

	// 1. Anthropic 只允许 claude-sonnet-4-6 / claude-opus-4-6 且拒绝订阅凭据
	if _, err := h.svc.CreateConnection(ctx, "alice", CreateInput{
		Name: "bad-anth-model", Kind: KindAnthropic, BaseURL: "http://127.0.0.1:9999",
		Secret: "sk-ant-api03-valid-1234", Models: []string{"claude-3-5-sonnet"},
	}); err == nil {
		t.Fatal("expected error for unsupported Anthropic model")
	}
	if _, err := h.svc.CreateConnection(ctx, "alice", CreateInput{
		Name: "bad-anth-sub", Kind: KindAnthropic, BaseURL: "http://127.0.0.1:9999",
		Secret: "sk-ant-sid01-subscription", Models: []string{"claude-sonnet-4-6"},
	}); err == nil {
		t.Fatal("expected error for Anthropic subscription key")
	}

	// 2. 自部署仅支持 openai_chat_completions
	if _, err := h.svc.CreateConnection(ctx, "alice", CreateInput{
		Name: "bad-proto", Kind: KindSelfHosted, Protocol: "vllm_native", BaseURL: "http://127.0.0.1:9999",
		Models: []string{"qwen2.5"},
	}); err == nil {
		t.Fatal("expected unsupported_protocol error")
	} else {
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Code != "unsupported_protocol" {
			t.Fatalf("got %v, want unsupported_protocol", err)
		}
	}

	// 3. 元数据 SSRF 地址即使 allowLoopback 开启也必须拒绝
	if _, err := h.svc.CreateConnection(ctx, "alice", CreateInput{
		Name: "ssrf-meta", Kind: KindSelfHosted, BaseURL: "https://169.254.169.254/v1",
		Models: []string{"qwen2.5"},
	}); err == nil {
		t.Fatal("expected SSRF error for metadata IP")
	}

	// 4. 正常创建 Anthropic 与自部署连接：检查默认档位、掩码、定价、version 递增与跨用户 404 隔离
	anth, err := h.svc.CreateConnection(ctx, "alice", CreateInput{
		Name: "alice-anth", Kind: KindAnthropic, BaseURL: "http://127.0.0.1:9999",
		Secret: "sk-ant-api03-secret-9999", Models: []string{"claude-sonnet-4-6", "claude-opus-4-6"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if anth.SecretMasked != "sk-ant-•••9999" || anth.ModelTiers["claude-sonnet-4-6"] != "std" || anth.ModelTiers["claude-opus-4-6"] != "strong" {
		t.Fatalf("unexpected anthropic defaults: %+v", anth)
	}

	sh, err := h.svc.CreateConnection(ctx, "alice", CreateInput{
		Name: "alice-local", Kind: KindSelfHosted, BaseURL: "http://127.0.0.1:9999/v1",
		Models: []string{"qwen2.5-72b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sh.ModelTiers["qwen2.5-72b"] != "std" || sh.PricingKnown || sh.InputMicroUSDPerMTok != nil {
		t.Fatalf("self_hosted defaults wrong (must default std and pricing_known=false): %+v", sh)
	}

	// Carol 看不到也不能改/停用 Alice 的连接（返回 ErrNotFound）
	if list, err := h.svc.ListConnections(ctx, "carol"); err != nil || len(list) != 0 {
		t.Fatalf("carol list = %v %v", list, err)
	}
	if _, err := h.svc.GetConnection(ctx, "carol", anth.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-user get = %v, want ErrNotFound", err)
	}
	if _, err := h.svc.SetConnectionStatus(ctx, "carol", anth.ID, StatusDisabled); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-user disable = %v, want ErrNotFound", err)
	}
	newName := "hijacked"
	if _, err := h.svc.UpdateConnection(ctx, "carol", anth.ID, UpdateInput{Name: &newName}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-user update = %v, want ErrNotFound", err)
	}

	// Alice 停用再启用：version 每次递增
	dis, err := h.svc.SetConnectionStatus(ctx, "alice", anth.ID, StatusDisabled)
	if err != nil || dis.Status != StatusDisabled || dis.Version != 2 {
		t.Fatalf("disable = %+v err=%v", dis, err)
	}
	en, err := h.svc.SetConnectionStatus(ctx, "alice", anth.ID, StatusActive)
	if err != nil || en.Status != StatusActive || en.Version != 3 {
		t.Fatalf("enable = %+v err=%v", en, err)
	}
}

func TestAnthropicAdapterNonStreamAndSSE(t *testing.T) {
	h := newByokHarness(t, nil)

	var seenAPIKey, seenVersion string
	anthMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		seenAPIKey = r.Header.Get("x-api-key")
		seenVersion = r.Header.Get("anthropic-version")
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if stream, _ := req["stream"].(bool); !stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_01",
				"type":        "message",
				"role":        "assistant",
				"model":       "claude-sonnet-4-6",
				"stop_reason": "end_turn",
				"content":     []any{map[string]any{"type": "text", "text": "hello from anthropic"}},
				"usage":       map[string]any{"input_tokens": 12, "output_tokens": 6},
			})
			return
		}
		// 流式 SSE：先发 ping（必须被忽略不计 TTFT），再发 message_start，延迟 30ms 后发 text_delta，再发 message_delta & message_stop
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprintf(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
		fl.Flush()
		fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10}}}\n\n")
		fl.Flush()
		time.Sleep(30 * time.Millisecond)
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fl.Flush()
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"streamed\"}}\n\n")
		fl.Flush()
		fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fl.Flush()
		fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer anthMock.Close()

	conn, err := h.svc.CreateConnection(context.Background(), "alice", CreateInput{
		Name: "anth", Kind: KindAnthropic, BaseURL: anthMock.URL,
		Secret: "sk-ant-api03-test-key-4321", Models: []string{"claude-sonnet-4-6"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 非流式调用（即使来自无部门的 grace 也可使用本人连接；这里测 alice）
	resp, data := h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["alice"], map[string]any{
		"model":    "claude-sonnet-4-6",
		"messages": []any{map[string]any{"role": "system", "content": "be concise"}, map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("non-stream = %d %s", resp.StatusCode, data)
	}
	if resp.Header.Get("X-Jev-Request-Id") == "" {
		t.Fatal("missing X-Jev-Request-Id header")
	}
	if seenAPIKey != "sk-ant-api03-test-key-4321" || seenVersion != anthropicVersion {
		t.Fatalf("anthropic headers wrong: key=%q version=%q", seenAPIKey, seenVersion)
	}
	var nonStreamOut map[string]any
	_ = json.Unmarshal(data, &nonStreamOut)
	usage := nonStreamOut["usage"].(map[string]any)
	if usage["prompt_tokens"].(float64) != 12 || usage["completion_tokens"].(float64) != 6 {
		t.Fatalf("unexpected usage: %v", usage)
	}

	// 2. 流式 SSE 调用：确认 ping 被忽略、TTFT >= 25ms、且收到 [DONE] 与 usage
	resp2, data2 := h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["alice"], map[string]any{
		"model":    conn.ID + "/claude-sonnet-4-6",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "stream hi"}},
	}, nil)
	if resp2.StatusCode != 200 {
		t.Fatalf("stream = %d %s", resp2.StatusCode, data2)
	}
	reqID2 := resp2.Header.Get("X-Jev-Request-Id")
	bodyStr := string(data2)
	if !strings.Contains(bodyStr, `"content":"streamed"`) || !strings.Contains(bodyStr, "data: [DONE]") || !strings.Contains(bodyStr, `"completion_tokens":4`) {
		t.Fatalf("unexpected SSE stream body: %s", bodyStr)
	}
	// ping 不能透传为 chunk
	if strings.Contains(bodyStr, `"ping"`) {
		t.Fatalf("ping leaked into OpenAI SSE stream: %s", bodyStr)
	}
	// 等待异步 finalize 写完 trace
	deadline := time.Now().Add(2 * time.Second)
	var settleState, connID, timingsJSON string
	var ttftMs int64
	for time.Now().Before(deadline) {
		_ = h.st.R.QueryRow(`SELECT coalesce(settlement_state,''), coalesce(connection_id,''), coalesce(ttft_ms,0), coalesce(stage_timings_json,'') FROM request_traces WHERE jev_request_id = ?`, reqID2).
			Scan(&settleState, &connID, &ttftMs, &timingsJSON)
		if settleState == "settled" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if settleState != "settled" || connID != conn.ID || ttftMs < 20 {
		t.Fatalf("trace state=%q conn=%q ttft=%d timings=%s", settleState, connID, ttftMs, timingsJSON)
	}
	if !strings.Contains(timingsJSON, `"auth_ms"`) || !strings.Contains(timingsJSON, `"route_ms"`) || !strings.Contains(timingsJSON, `"admit_ms"`) {
		t.Fatalf("missing stage timings fields: %s", timingsJSON)
	}
	h.verifyLedgerZeroDrift()
}

func TestAmbiguousModelAndUnpricedSelfHosted(t *testing.T) {
	h := newByokHarness(t, nil)
	var hitPaths []string
	var sawIncludeUsage bool
	var mu sync.Mutex

	oaiMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hitPaths = append(hitPaths, r.URL.Path)
		mu.Unlock()
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if so, ok := req["stream_options"].(map[string]any); ok {
			if iu, _ := so["include_usage"].(bool); iu {
				sawIncludeUsage = true
			}
		}
		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n")
			fl.Flush()
			fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":3}}\n\n")
			fl.Flush()
			fmt.Fprintf(w, "data: [DONE]\n\n")
			fl.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "cmpl-1",
			"object":  "chat.completion",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "local-ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 7, "completion_tokens": 2},
		})
	}))
	defer oaiMock.Close()

	// Alice 建两个暴露同名模型的连接（一个带 /v1 尾缀，一个不带 /v1 尾缀）
	c1, err := h.svc.CreateConnection(context.Background(), "alice", CreateInput{
		Name: "local-1", Kind: KindSelfHosted, BaseURL: oaiMock.URL + "/v1",
		Models: []string{"qwen2.5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := h.svc.CreateConnection(context.Background(), "alice", CreateInput{
		Name: "local-2", Kind: KindSelfHosted, BaseURL: oaiMock.URL,
		Models: []string{"qwen2.5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Carol 也建一个同名模型 qwen2.5（跨用户必须隔离）
	cCarol, err := h.svc.CreateConnection(context.Background(), "carol", CreateInput{
		Name: "carol-local", Kind: KindSelfHosted, BaseURL: oaiMock.URL,
		Models: []string{"qwen2.5"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Alice 裸选 qwen2.5 -> 400 ambiguous_model
	resp, data := h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["alice"], map[string]any{
		"model":    "qwen2.5",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.StatusCode != 400 || !strings.Contains(string(data), "ambiguous_model") {
		t.Fatalf("alice bare ambiguous = %d %s", resp.StatusCode, data)
	}

	// Carol 裸选 qwen2.5 -> 成功（不与 Alice 冲突）
	resp, data = h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["carol"], map[string]any{
		"model":    "qwen2.5",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("carol bare qwen2.5 = %d %s", resp.StatusCode, data)
	}
	carolReqID := resp.Header.Get("X-Jev-Request-Id")

	// Alice 用 connection_id/model 明确调用 c1 与 c2（流式）
	resp, data = h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["alice"], map[string]any{
		"model":    c1.ID + "/qwen2.5",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("alice c1 = %d %s", resp.StatusCode, data)
	}
	resp, data = h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["alice"], map[string]any{
		"model":    c2.ID + "/qwen2.5",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.StatusCode != 200 || !sawIncludeUsage {
		t.Fatalf("alice c2 stream = %d sawIncludeUsage=%v body=%s", resp.StatusCode, sawIncludeUsage, data)
	}
	// 两次调用路径都必须是 /v1/chat/completions（不重复拼接 /v1/v1）
	for _, p := range hitPaths {
		if p != "/v1/chat/completions" {
			t.Fatalf("unexpected upstream path %q", p)
		}
	}

	// Alice 不可调用 Carol 的 connection_id/qwen2.5
	resp, _ = h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["alice"], map[string]any{
		"model":    cCarol.ID + "/qwen2.5",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("cross-user connection model = %d, want 403", resp.StatusCode)
	}

	// 检查未定价模型落库：attempts.cost_micros IS NULL, pricing_known = 0, request_traces.cost_unknown = 1, cost_micros IS NULL
	var attCost, traceCost sqlNullInt64Alias
	var pricingKnown, costUnknown int
	if err := h.st.R.QueryRow(`SELECT cost_micros, pricing_known FROM attempts WHERE reservation_id = ?`, carolReqID).Scan(&attCost, &pricingKnown); err != nil {
		t.Fatal(err)
	}
	if err := h.st.R.QueryRow(`SELECT cost_micros, cost_unknown FROM request_traces WHERE jev_request_id = ?`, carolReqID).Scan(&traceCost, &costUnknown); err != nil {
		t.Fatal(err)
	}
	if attCost.Valid || pricingKnown != 0 || traceCost.Valid || costUnknown != 1 {
		t.Fatalf("unpriced invariants violated: attCost=%+v pricingKnown=%d traceCost=%+v costUnknown=%d", attCost, pricingKnown, traceCost, costUnknown)
	}
	h.verifyLedgerZeroDrift()
}

type sqlNullInt64Alias struct {
	Valid bool
	Int64 int64
}

func (n *sqlNullInt64Alias) Scan(v any) error {
	if v == nil {
		n.Valid = false
		return nil
	}
	n.Valid = true
	switch x := v.(type) {
	case int64:
		n.Int64 = x
	}
	return nil
}

func TestAutoRoutingAndDefensiveFallback(t *testing.T) {
	h := newByokHarness(t, nil)

	// 无启用 auto 模型时直接拒绝
	resp, _ := h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["grace"], map[string]any{
		"model":    "auto",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("no auto connections: status=%d, want 400", resp.StatusCode)
	}

	var primaryCalls, backupCalls, midstreamBackupCalls atomic.Int32
	primaryFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"down"}`))
	}))
	defer primaryFailSrv.Close()

	backupOKSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "b1",
			"object":  "chat.completion",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "backup-ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 3},
		})
	}))
	defer backupOKSrv.Close()

	// 策略 fixed_cheap 时选择便宜且成本不高于主模型的备选作为 fallback：令 prim 与 back 同价且 prim 排序在先，
	// 或者令 prim 价格略高于 back（但都在 cheap 档位）以使 back 进入 fallback 链。
	inPricePrim := int64(200_000)
	outPricePrim := int64(400_000)
	inPriceBack := int64(200_000)
	outPriceBack := int64(400_000)
	cheapTier := map[string]string{"m-prim": "cheap"}
	cheapTier2 := map[string]string{"m-back": "cheap"}
	pKnown := true

	// 先创建 back 还是先创建 prim 无所谓，Plan 按 connID/model 字典序排序；把 prim 的 model 命名为 "a-prim"、back 命名为 "z-back" 以确保 prim 始终排在第一位。
	_, err := h.svc.CreateConnection(context.Background(), "grace", CreateInput{
		Name: "prim", Kind: KindSelfHosted, BaseURL: primaryFailSrv.URL,
		Models: []string{"a-prim"}, ModelTiers: map[string]string{"a-prim": "cheap"}, PricingKnown: &pKnown,
		InputMicroUSDPerMTok: &inPricePrim, OutputMicroUSDPerMTok: &outPricePrim,
	})
	if err != nil {
		t.Fatal(err)
	}
	backConn, err := h.svc.CreateConnection(context.Background(), "grace", CreateInput{
		Name: "back", Kind: KindSelfHosted, BaseURL: backupOKSrv.URL,
		Models: []string{"z-back"}, ModelTiers: map[string]string{"z-back": "cheap"}, PricingKnown: &pKnown,
		InputMicroUSDPerMTok: &inPriceBack, OutputMicroUSDPerMTok: &outPriceBack,
	})
	_ = cheapTier
	_ = cheapTier2
	if err != nil {
		t.Fatal(err)
	}

	// 1. 主连接明确 500 失败 -> 安全 fallback 到备用连接成功
	resp, data := h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["grace"], map[string]any{
		"model":    "auto",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"x-jev-strategy": "fixed_cheap"})
	if resp.StatusCode != 200 || !strings.Contains(string(data), "backup-ok") {
		t.Fatalf("auto fallback failed: %d %s", resp.StatusCode, data)
	}
	if primaryCalls.Load() != 1 || backupCalls.Load() != 1 {
		t.Fatalf("expected 1 primary + 1 backup call, got %d / %d", primaryCalls.Load(), backupCalls.Load())
	}

	// 2. 停用备用连接后再次调用：主连接失败时不会再发起对已停用备用连接的调用
	if _, err := h.svc.SetConnectionStatus(context.Background(), "grace", backConn.ID, StatusDisabled); err != nil {
		t.Fatal(err)
	}
	resp, _ = h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["grace"], map[string]any{
		"model":    "auto",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"x-jev-strategy": "fixed_cheap"})
	if resp.StatusCode != 500 {
		t.Fatalf("expected 500 from primary when backup disabled, got %d", resp.StatusCode)
	}
	if backupCalls.Load() != 1 {
		t.Fatalf("disabled backup must not be called, got %d calls", backupCalls.Load())
	}

	// 3. 主连接已输出 chunk 后中途断流 -> 严禁重试 fallback，必须结算为 usage_unknown
	if _, err := h.svc.SetConnectionStatus(context.Background(), "grace", backConn.ID, StatusActive); err != nil {
		t.Fatal(err)
	}
	midstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
		fl.Flush()
		// 故意不发 [DONE] 与 usage 直接关闭
	}))
	defer midstreamSrv.Close()
	// 实际按 connID/model 排序，由于 UUIDv7 递增，prim 创建在先所以 primID < backID，且同价时允许 fallback！
	// 下方 midstream 测试同理令两者同价且 mid 创建在先。
	inPriceLow := int64(100_000)
	outPriceLow := int64(200_000)
	midConn, err := h.svc.CreateConnection(context.Background(), "alice", CreateInput{
		Name: "mid", Kind: KindSelfHosted, BaseURL: midstreamSrv.URL,
		Models: []string{"m-mid"}, ModelTiers: map[string]string{"m-mid": "cheap"}, PricingKnown: &pKnown,
		InputMicroUSDPerMTok: &inPriceLow, OutputMicroUSDPerMTok: &outPriceLow,
	})
	if err != nil {
		t.Fatal(err)
	}
	midBackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		midstreamBackupCalls.Add(1)
	}))
	defer midBackSrv.Close()
	_, err = h.svc.CreateConnection(context.Background(), "alice", CreateInput{
		Name: "mid-back", Kind: KindSelfHosted, BaseURL: midBackSrv.URL,
		Models: []string{"m-mid-back"}, ModelTiers: map[string]string{"m-mid-back": "cheap"}, PricingKnown: &pKnown,
		InputMicroUSDPerMTok: &inPriceLow, OutputMicroUSDPerMTok: &outPriceLow,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = midConn
	resp, _ = h.doJSON(http.MethodPost, "/v1/chat/completions", h.tokens["alice"], map[string]any{
		"model":    "auto",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"x-jev-strategy": "fixed_cheap"})
	midReqID := resp.Header.Get("X-Jev-Request-Id")
	time.Sleep(150 * time.Millisecond)
	if midstreamBackupCalls.Load() != 0 {
		t.Fatalf("midstream failure must never retry fallback, got %d backup calls", midstreamBackupCalls.Load())
	}
	var stState string
	_ = h.st.R.QueryRow(`SELECT coalesce(settlement_state,'') FROM request_traces WHERE jev_request_id = ?`, midReqID).Scan(&stState)
	if stState != ledger.StateUsageUnknown {
		t.Fatalf("midstream incomplete stream state = %q, want usage_unknown", stState)
	}
	h.verifyLedgerZeroDrift()
}

func TestCancelActiveStreamAndClientDisconnect(t *testing.T) {
	h := newByokHarness(t, nil)

	var upstreamCancelled atomic.Int32
	started := make(chan struct{}, 2)
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n\n")
		fl.Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		upstreamCancelled.Add(1)
	}))
	defer slowSrv.Close()

	conn, err := h.svc.CreateConnection(context.Background(), "alice", CreateInput{
		Name: "slow", Kind: KindSelfHosted, BaseURL: slowSrv.URL,
		Models: []string{"slow-model"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 主动调用 gw.Cancel(reqID, "alice") 取消在途流；跨用户 Cancel("carol") 必须无效
	req, _ := http.NewRequest(http.MethodPost, h.base+"/v1/chat/completions", bytes.NewReader([]byte(`{"model":"`+conn.ID+`/slow-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.tokens["alice"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reqID := resp.Header.Get("X-Jev-Request-Id")
	<-started

	if h.gw.Cancel(reqID, "carol") {
		t.Fatal("cross-user cancel must return false")
	}
	if !h.gw.Cancel(reqID, "alice") {
		t.Fatal("owner cancel should succeed")
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if upstreamCancelled.Load() >= 1 && h.gw.ActiveCount() == 0 && h.gw.ConnInFlight(conn.ID) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if upstreamCancelled.Load() < 1 || h.gw.ActiveCount() != 0 || h.gw.ConnInFlight(conn.ID) != 0 {
		t.Fatalf("after cancel: upstreamCancelled=%d active=%d connInFlight=%d", upstreamCancelled.Load(), h.gw.ActiveCount(), h.gw.ConnInFlight(conn.ID))
	}

	// 2. 客户端直接断开 TCP（SetBodyStreamWriter Flush 失败）也必须立即取消上游
	var flushCancelled atomic.Int32
	periodicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for i := 0; i < 50; i++ {
			select {
			case <-r.Context().Done():
				flushCancelled.Add(1)
				return
			default:
			}
			fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")
			fl.Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}))
	defer periodicSrv.Close()
	pConn, err := h.svc.CreateConnection(context.Background(), "alice", CreateInput{
		Name: "periodic", Kind: KindSelfHosted, BaseURL: periodicSrv.URL, Models: []string{"p-model"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tcpConn, err := net.Dial("tcp", h.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	body := `{"model":"` + pConn.ID + `/p-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	fmt.Fprintf(tcpConn, "POST /v1/chat/completions HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		h.ln.Addr().String(), h.tokens["alice"], len(body), body)
	buf := make([]byte, 1024)
	_, _ = tcpConn.Read(buf)
	tcpConn.Close()

	deadline2 := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline2) {
		if flushCancelled.Load() >= 1 && h.gw.ActiveCount() == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if flushCancelled.Load() < 1 || h.gw.ActiveCount() != 0 {
		t.Fatalf("client disconnect did not cancel upstream via Flush error: flushCancelled=%d active=%d", flushCancelled.Load(), h.gw.ActiveCount())
	}

	// 3. 账本零漂移
	h.verifyLedgerZeroDrift()
}

func TestTokenRevocationSuspensionAndAuthRateLimit(t *testing.T) {
	lim := ratelimit.New(2, time.Minute, nil)
	h := newByokHarness(t, lim)

	// 1. 停用用户返回 403 ai_suspended
	resp, _ := h.doJSON(http.MethodGet, "/v1/models", h.tokens["suspended_user"], nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("suspended user = %d, want 403", resp.StatusCode)
	}

	// 2. 撤销 alice token -> 401
	sum := sha256.Sum256([]byte(h.tokens["alice"]))
	if _, err := h.st.W.Exec(`INSERT INTO gateway_token_revocations (token_sha256, principal_id, revoked_at, revoked_by, reason)
		VALUES (?, 'alice', 1000, 'root', 'compromised')`, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	resp, _ = h.doJSON(http.MethodGet, "/v1/models", h.tokens["alice"], nil, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("revoked token = %d, want 401", resp.StatusCode)
	}

	// 3. 动态签发的 issued_gateway_tokens 可正常登录
	newTok := "issued-alice-token-0123456789abcdef0123456789"
	newSum := sha256.Sum256([]byte(newTok))
	if _, err := h.st.W.Exec(`INSERT INTO issued_gateway_tokens (id, principal_id, token_prefix, token_sha256, status, created_at, created_by)
		VALUES ('it-1', 'alice', 'issued-a', ?, 'active', 2000, 'root')`, hex.EncodeToString(newSum[:])); err != nil {
		t.Fatal(err)
	}
	resp, _ = h.doJSON(http.MethodGet, "/v1/models", newTok, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("issued token = %d, want 200", resp.StatusCode)
	}

	// 4. 认证失败限流 -> 触发 429
	r1, _ := h.doJSON(http.MethodGet, "/v1/models", "bad-token-1", nil, nil)
	r2, _ := h.doJSON(http.MethodGet, "/v1/models", "bad-token-2", nil, nil)
	if r1.StatusCode != 401 || r2.StatusCode != 429 || r2.Header.Get("Retry-After") == "" {
		t.Fatalf("auth rate limit: r1=%d r2=%d Retry-After=%q", r1.StatusCode, r2.StatusCode, r2.Header.Get("Retry-After"))
	}
}
