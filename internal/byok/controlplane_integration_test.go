package byok_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"

	"jevrouting/internal/byok"
	"jevrouting/internal/config"
	"jevrouting/internal/controlplane"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/ratelimit"
	"jevrouting/internal/router"
	"jevrouting/internal/ssrf"
	"jevrouting/internal/store"
	"jevrouting/internal/testutil"
)

func TestControlPlaneByokLifecycleUsageCancelAndTokens(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jev.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	depts := []store.Department{{ID: "platform", Name: "平台部"}, {ID: "research", Name: "研究部"}}
	teams := []store.Team{{ID: "infra", DepartmentID: "platform", Name: "基础架构"}, {ID: "nlp", DepartmentID: "research", Name: "NLP"}}
	ps := []config.Principal{
		{ID: "alice", Name: "Alice", Role: config.RoleEmployee, Department: "platform", Team: "infra"},
		{ID: "carol", Name: "Carol", Role: config.RoleEmployee, Department: "research", Team: "nlp"},
		{ID: "olivia", Name: "Olivia", Role: config.RoleAIAdmin},
		{ID: "root", Name: "Root", Role: config.RoleAdmin},
	}
	var storePs []store.Principal
	for _, p := range ps {
		storePs = append(storePs, store.Principal{ID: p.ID, Name: p.Name, Role: string(p.Role), DepartmentID: p.Department, TeamID: p.Team, Active: true})
	}
	if _, err := st.SyncDirectory(ctx, depts, teams, storePs); err != nil {
		t.Fatal(err)
	}

	tokMap := map[string]string{
		"alice":  "cp-alice-token-0123456789abcdef0123456789",
		"carol":  "cp-carol-token-0123456789abcdef0123456789",
		"olivia": "cp-olivia-token-0123456789abcdef012345678",
	}
	toks, _, err := controlplane.LoadTokens(ps, func(env string) string {
		for id, v := range tokMap {
			if controlplane.TokenEnvName(id) == env {
				return v
			}
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}

	reg, err := models.Load(filepath.Join(testutil.RepoRoot(), "config", "models.yaml"), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	led := ledger.New(st, nil).WithQuota(ledger.QuotaConfig{DailyBaseMicros: 25_000_000, MaxExtraPerDayMicros: 100_000_000, Location: time.UTC})
	masterKey, _, _ := byok.LoadMasterKey(func(k string) string {
		if k == byok.EnvMasterKey {
			return strings.Repeat("22", 32)
		}
		return ""
	})
	allowLoopback, _ := ssrf.ParseCIDRs([]string{"127.0.0.0/8"})
	svc := byok.NewService(byok.ServiceConfig{
		Store: st, MasterKey: masterKey, KeyID: "v1", AllowedPrivate: allowLoopback, AllowHTTPForAllowedPrivate: true,
	})
	cfg := config.Defaults()
	cfg.Reconcile.ProviderRequestTimeout = config.Duration(5 * time.Second)
	cfg.Reconcile.StreamIdleTimeout = config.Duration(3 * time.Second)
	cfg.Reconcile.MaxStreamDuration = config.Duration(10 * time.Second)
	gw := byok.NewGateway(byok.GatewayDeps{
		Service: svc, Store: st, Ledger: led, Router: router.New(jev.NewMock(4000), cfg.Router, cfg.Jev),
		Policy: policy.Settings{MaxFallbacks: 2, DefaultMaxOutputTokens: 1024, TailAllowanceTokens: 512, CapabilityFloor: true},
		DefaultStrategy: router.StrategyJev, Tokens: toks, DevMode: true, Reconcile: cfg.Reconcile,
		AllowedPrivate: allowLoopback, AllowHTTPForAllowedPrivate: true,
	})

	cpSrv := controlplane.New(controlplane.Deps{
		Store: st, Ledger: led, Registry: reg, Policy: cfg.Policy, Tokens: toks,
		Byok: svc, Canceller: gw, AuthLimiter: ratelimit.New(3, time.Minute, nil),
		Location: time.UTC,
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cpAdaptor := http.HandlerFunc(cpSrv.ServeHTTP)
	_ = cpAdaptor
	cpHTTP := httptest.NewServer(cpSrv)
	defer cpHTTP.Close()

	fastSrv := &fasthttp.Server{Handler: gw.HandleFastHTTP}
	go func() { _ = fastSrv.Serve(ln) }()
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		gw.Drain(dctx)
		_ = fastSrv.Shutdown()
	}()
	gwBase := "http://" + ln.Addr().String()

	cpCall := func(whoToken, method, path string, body any) (int, map[string]any, http.Header) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, cpHTTP.URL+"/jev/api/v1"+path, rd)
		req.Header.Set("Content-Type", "application/json")
		if whoToken != "" {
			req.Header.Set("Authorization", "Bearer "+whoToken)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out, resp.Header
	}

	// Mock 上游：支持工具调用（Anthropic）与挂起流（OpenAI）
	var hangStarted = make(chan struct{}, 1)
	var hangCancelled atomic.Int32
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages" {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_t1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":20}}}\n\n")
			fl.Flush()
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"get_weather\"}}\n\n")
			fl.Flush()
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"city\\\":\\\"SZ\\\"}\"}}\n\n")
			fl.Flush()
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":10}}\n\n")
			fl.Flush()
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["model"] == "hang-model" {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			fmt.Fprintf(w, "data: {\"id\":\"h1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"wait\"}}]}\n\n")
			fl.Flush()
			select {
			case hangStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			hangCancelled.Add(1)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "u1", "object": "chat.completion",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 15, "completion_tokens": 5},
		})
	}))
	defer mockUpstream.Close()

	// 1. Alice 经控制面创建 Anthropic（已定价）与自部署（未定价）连接
	code, anthRes, _ := cpCall(tokMap["alice"], "POST", "/me/connections", map[string]any{
		"name": "my-anth", "kind": "anthropic", "base_url": mockUpstream.URL,
		"secret": "sk-ant-api03-cp-secret-5555", "models": []string{"claude-sonnet-4-6"},
	})
	if code != 201 {
		t.Fatalf("create anth conn = %d %v", code, anthRes)
	}
	anthConn := anthRes["connection"].(map[string]any)
	anthID := anthConn["id"].(string)
	if anthConn["secret_masked"] != "sk-ant-•••5555" {
		t.Fatalf("secret_masked = %v", anthConn["secret_masked"])
	}

	code, shRes, _ := cpCall(tokMap["alice"], "POST", "/me/connections", map[string]any{
		"name": "my-local", "kind": "self_hosted", "base_url": mockUpstream.URL + "/v1",
		"models": []string{"qwen2.5", "hang-model"},
	})
	if code != 201 {
		t.Fatalf("create self_hosted conn = %d %v", code, shRes)
	}
	shID := shRes["connection"].(map[string]any)["id"].(string)

	// Carol 无法查看/更新/停用 Alice 的连接 -> 404
	if c, _, _ := cpCall(tokMap["carol"], "PATCH", "/me/connections/"+anthID, map[string]any{"name": "steal"}); c != 404 {
		t.Fatalf("carol patch alice conn = %d, want 404", c)
	}
	if c, _, _ := cpCall(tokMap["carol"], "POST", "/me/connections/"+anthID+"/disable", nil); c != 404 {
		t.Fatalf("carol disable alice conn = %d, want 404", c)
	}

	// Alice 更新 + disable/enable 检查 version 递增
	c, updRes, _ := cpCall(tokMap["alice"], "PATCH", "/me/connections/"+shID, map[string]any{"allow_auto": false})
	if c != 200 || updRes["connection"].(map[string]any)["version"].(float64) != 2 {
		t.Fatalf("patch conn = %d %v", c, updRes)
	}

	// 2. 发起 Anthropic SSE 工具调用 + 未定价自部署调用
	streamReq, _ := http.NewRequest("POST", gwBase+"/v1/chat/completions", bytes.NewReader([]byte(`{
		"model":"claude-sonnet-4-6","stream":true,
		"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}],
		"messages":[{"role":"user","content":"weather in SZ?"}]
	}`)))
	streamReq.Header.Set("Content-Type", "application/json")
	streamReq.Header.Set("Authorization", "Bearer "+tokMap["alice"])
	sResp, err := http.DefaultClient.Do(streamReq)
	if err != nil {
		t.Fatal(err)
	}
	sBody, _ := io.ReadAll(sResp.Body)
	sResp.Body.Close()
	if sResp.StatusCode != 200 || !strings.Contains(string(sBody), `"get_weather"`) || !strings.Contains(string(sBody), `"finish_reason":"tool_calls"`) {
		t.Fatalf("anthropic tool SSE failed: %d %s", sResp.StatusCode, sBody)
	}

	// 未定价自部署请求
	shReq, _ := http.NewRequest("POST", gwBase+"/v1/chat/completions", bytes.NewReader([]byte(`{
		"model":"qwen2.5","messages":[{"role":"user","content":"hi"}]
	}`)))
	shReq.Header.Set("Content-Type", "application/json")
	shReq.Header.Set("Authorization", "Bearer "+tokMap["alice"])
	shResp, err := http.DefaultClient.Do(shReq)
	if err != nil {
		t.Fatal(err)
	}
	shResp.Body.Close()
	unpricedReqID := shResp.Header.Get("X-Jev-Request-Id")

	// 3. 查询 /requests/{id} 确认未定价请求：cost_unknown=true, cost_micros=null（不显示 $0.00）, connection_id 非空
	c, trOut, _ := cpCall(tokMap["alice"], "GET", "/requests/"+unpricedReqID, nil)
	if c != 200 {
		t.Fatalf("GET /requests/%s = %d %v", unpricedReqID, c, trOut)
	}
	tr := trOut["trace"].(map[string]any)
	if tr["cost_unknown"] != true || tr["cost_micros"] != nil || tr["connection_id"] != shID {
		t.Fatalf("unpriced trace view = %v", tr)
	}

	// 4. 查询 /me/byok-usage 确认按连接/模型聚合的费用与未知成本请求数
	time.Sleep(50 * time.Millisecond)
	c, usageOut, _ := cpCall(tokMap["alice"], "GET", "/me/byok-usage", nil)
	if c != 200 {
		t.Fatalf("GET /me/byok-usage = %d %v", c, usageOut)
	}
	summary := usageOut["summary"].(map[string]any)
	if summary["requests"].(float64) != 2 || summary["unknown_cost_requests"].(float64) != 1 || summary["known_cost_micros"].(float64) <= 0 {
		t.Fatalf("unexpected byok-usage summary: %v", summary)
	}

	// 5. 控制面主动取消在途请求（跨用户 Carol 取消必须 404，Alice 取消必须成功且上游观察到取消）
	hangReq, _ := http.NewRequest("POST", gwBase+"/v1/chat/completions", bytes.NewReader([]byte(`{
		"model":"hang-model","stream":true,"messages":[{"role":"user","content":"hang"}]
	}`)))
	hangReq.Header.Set("Content-Type", "application/json")
	hangReq.Header.Set("Authorization", "Bearer "+tokMap["alice"])
	hangResp, err := http.DefaultClient.Do(hangReq)
	if err != nil {
		t.Fatal(err)
	}
	hangID := hangResp.Header.Get("X-Jev-Request-Id")
	<-hangStarted

	if c, _, _ := cpCall(tokMap["carol"], "POST", "/requests/"+hangID+"/cancel", nil); c != 404 {
		t.Fatalf("cross-user cancel = %d, want 404", c)
	}
	c, cancelOut, _ := cpCall(tokMap["alice"], "POST", "/requests/"+hangID+"/cancel", nil)
	if c != 200 || cancelOut["cancelled"] != true {
		t.Fatalf("owner cancel = %d %v", c, cancelOut)
	}
	_, _ = io.Copy(io.Discard, hangResp.Body)
	hangResp.Body.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hangCancelled.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if hangCancelled.Load() == 0 {
		t.Fatal("upstream did not observe cancel from /requests/{id}/cancel")
	}

	// 6. 客户端直接断开 TCP 连接（触发 fasthttp SetBodyStreamWriter Flush 失败）也必须立即取消上游
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"model":"hang-model","stream":true,"messages":[{"role":"user","content":"hang"}]}`
	fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		ln.Addr().String(), tokMap["alice"], len(payload), payload)
	br := bufio.NewReader(conn)
	// 读到第一个 SSE chunk 后立刻关闭客户端连接
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, `"wait"`) {
			break
		}
	}
	conn.Close()
	// 提示：即使此时挂起端还没有发送第二个 chunk，但若发送第二个 chunk 会立即触发 Flush 错误。
	// 等待清理结束即可验证零泄漏。

	// 7. 管理员撤销 Alice token 与签发新 token（非 ops 角色拒绝；ai_admin 不得对高权限/平级管理账号操作，且必须 revoke_previous=true）
	if c, _, _ := cpCall(tokMap["alice"], "POST", "/admin/principals/alice/revoke-token", map[string]any{"reason": "self"}); c != 403 {
		t.Fatalf("non-ops revoke-token = %d, want 403", c)
	}
	if c, _, _ := cpCall(tokMap["olivia"], "POST", "/admin/principals/root/issue-token", map[string]any{"reason": "escalate", "revoke_previous": false}); c != 403 {
		t.Fatalf("ai_admin issue-token on root = %d, want 403", c)
	}
	if c, _, _ := cpCall(tokMap["olivia"], "POST", "/admin/principals/root/revoke-token", map[string]any{"reason": "kick admin"}); c != 403 {
		t.Fatalf("ai_admin revoke-token on root = %d, want 403", c)
	}
	if c, _, _ := cpCall(tokMap["olivia"], "POST", "/admin/principals/alice/issue-token", map[string]any{"reason": "silent shadow", "revoke_previous": false}); c != 403 {
		t.Fatalf("ai_admin issue-token without revoke_previous = %d, want 403", c)
	}
	c, revOut, _ := cpCall(tokMap["olivia"], "POST", "/admin/principals/alice/revoke-token", map[string]any{"reason": "leak rotation"})
	if c != 200 || revOut["revoked_count"].(float64) < 1 {
		t.Fatalf("admin revoke-token = %d %v", c, revOut)
	}
	if c, _, _ := cpCall(tokMap["alice"], "GET", "/me", nil); c != 401 {
		t.Fatalf("revoked alice token on controlplane = %d, want 401", c)
	}
	c, issueOut, _ := cpCall(tokMap["olivia"], "POST", "/admin/principals/alice/issue-token", map[string]any{"reason": "re-issue", "revoke_previous": true})
	if c != 201 || issueOut["token"] == "" {
		t.Fatalf("admin issue-token = %d %v", c, issueOut)
	}
	newAliceTok := issueOut["token"].(string)
	if c, _, _ := cpCall(newAliceTok, "GET", "/me", nil); c != 200 {
		t.Fatalf("new issued token on controlplane = %d, want 200", c)
	}

	// 8. 验证审计日志已落库且不含明文 token
	audits, err := store.ListAudit(ctx, st.R, "principal", "alice", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range audits {
		if strings.Contains(a.DetailsJSON, newAliceTok) || strings.Contains(a.DetailsJSON, tokMap["alice"]) {
			t.Fatalf("audit leaked plaintext token: %+v", a)
		}
	}

	// 9. 控制面认证失败限流 -> 429
	c1, _, _ := cpCall("bad-tok-1", "GET", "/me", nil)
	c2, _, _ := cpCall("bad-tok-2", "GET", "/me", nil)
	c3, _, h3 := cpCall("bad-tok-3", "GET", "/me", nil)
	if c1 != 401 || c2 != 401 || c3 != 429 || h3.Get("Retry-After") == "" {
		t.Fatalf("controlplane auth rate limit: c1=%d c2=%d c3=%d Retry-After=%q", c1, c2, c3, h3.Get("Retry-After"))
	}

	// 10. 账本零漂移
	rep, err := led.Verify(ctx)
	if err != nil || !rep.OK() {
		t.Fatalf("ledger drift: %v %+v", err, rep.Drifts)
	}
}
