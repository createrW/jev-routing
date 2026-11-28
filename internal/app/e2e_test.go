package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/controlplane"
	"jevrouting/internal/mockllm"
	"jevrouting/internal/testutil"
)

// TestL1ClosedLoop 经完整装配（真实嵌入式 Bifrost + 网关插件 + 机器人 + 控制面）跑通 L1 闭环：
// 申请 → 批准（机器人签发受限 VK）→ 领取 → 流式调用 → 追踪 → 撤销 → 被拒 → 部门成本 → 账本零漂移。
func TestL1ClosedLoop(t *testing.T) {
	if testutil.RaceEnabled {
		t.Skip("embedded Bifrost has known upstream data races; integration tests run in the non-race pass")
	}
	testutil.IsolateEnv(t)
	who := []string{"alice", "erin", "devin", "bob", "carol", "hank", "dan", "grace", "olivia", "frank", "root"}
	tokens := map[string]string{}
	for _, id := range who {
		tokens[id] = "e2e-token-" + id + "-0123456789abcdef0123456789"
		t.Setenv(controlplane.TokenEnvName(id), tokens[id])
	}
	mock := mockllm.New(mockllm.Config{})
	mockHTTP := httptest.NewServer(mock.Handler())
	t.Cleanup(func() { mockHTTP.Close(); mock.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	root := t.TempDir()
	logFile, err := os.Create(filepath.Join(root, "jevgw.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logFile.Close() })
	repo := testutil.RepoRoot()
	a, err := Build(context.Background(), Options{
		AppDir: filepath.Join(root, "bifrost"), DBPath: filepath.Join(root, "jev.db"), ListenHost: "127.0.0.1", ListenPort: port,
		ModelsPath: filepath.Join(repo, "config", "models.yaml"), ConfigPath: filepath.Join(repo, "config", "jev.example.yaml"),
		Version: "e2e", Logger: testutil.NewLogger(logFile, schemas.LogLevelInfo),
		BaseURLOverrides: map[string]string{"mockllm": mockHTTP.URL}, RobotInterval: 200 * time.Millisecond,
	})
	if err != nil {
		ln.Close()
		t.Fatalf("build: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- a.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = a.Shutdown(ctx)
		<-served
		if t.Failed() {
			data, _ := os.ReadFile(logFile.Name())
			lines := strings.Split(string(data), "\n")
			t.Logf("---- jevgw log tail ----\n%s", strings.Join(lines[max(0, len(lines)-60):], "\n"))
		}
	})
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	client := &http.Client{Timeout: 30 * time.Second}
	do := func(method, path, token string, body any, headers map[string]string) (*http.Response, []byte) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			data, _ := json.Marshal(body)
			rd = bytes.NewReader(data)
		}
		req, _ := http.NewRequest(method, base+path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp, data
	}
	api := func(who, method, path string, body any) (int, map[string]any) {
		t.Helper()
		resp, data := do(method, "/jev/api/v1"+path, tokens[who], body, nil)
		var out map[string]any
		_ = json.Unmarshal(data, &out)
		return resp.StatusCode, out
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if resp, _ := do("GET", "/jev/healthz", "", nil, nil); resp.StatusCode == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gateway not healthy")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 控制台经真实栈提供：Bifrost 的安全头之外还带有控制台自己的严格 CSP。
	if resp, body := do("GET", "/jev/", "", nil, nil); resp.StatusCode != 200 || !strings.Contains(string(body), "/jev/assets/app.js") ||
		!strings.Contains(strings.Join(resp.Header.Values("Content-Security-Policy"), "; "), "script-src 'self'") {
		t.Fatalf("console: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := do("GET", "/jev/assets/views/request-detail.js", "", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("console asset: %d", resp.StatusCode)
	}

	// 控制面边界：无 token 401；跨源请求 403。
	if code, _ := api("", "GET", "/me", nil); code != 401 {
		t.Fatalf("unauthenticated /me: %d", code)
	}
	if resp, _ := do("POST", "/jev/api/v1/approval-requests", tokens["alice"], map[string]any{}, map[string]string{"Origin": "http://evil.example"}); resp.StatusCode != 403 {
		t.Fatalf("cross-origin control-plane request: %d", resp.StatusCode)
	}

	// 1. 员工被分配进系统时自动获得默认 Key（计划 003 的 R5），不需要任何申请。
	grantID, _ := waitDefaultKey(t, base, tokens["alice"])
	if code, q := api("alice", "GET", "/me/quota", nil); code != 200 || q["quota"].(map[string]any)["limit_micros"] != float64(25_000_000) {
		t.Fatalf("today's quota: %d %v", code, q)
	}

	// 3. 领取
	code, revealed := api("alice", "POST", "/grants/"+grantID+"/reveal", nil)
	key, _ := revealed["key"].(string)
	if code != 200 || !strings.HasPrefix(key, "sk-bf-") {
		t.Fatalf("reveal: %d %v", code, revealed)
	}
	// 查看可以重复（计划 003 的 KTD6）。
	if code, again := api("alice", "POST", "/grants/"+grantID+"/reveal", nil); code != 200 || again["key"] != key {
		t.Fatalf("second reveal: %d", code)
	}

	// 4. 流式调用（model=auto，由 Jev mock 路由）
	resp, body := do("POST", "/v1/chat/completions", key, map[string]any{"model": "auto", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "你好，帮我总结一下今天的站会"}}}, nil)
	reqID := resp.Header.Get("x-jev-request-id")
	if resp.StatusCode != 200 || reqID == "" || !strings.Contains(string(body), "data: [DONE]") {
		t.Fatalf("stream call: %d id=%q body=%s", resp.StatusCode, reqID, body)
	}
	served1 := resp.Header.Get("x-jev-served-model")

	// 5. 追踪：按 x-jev-request-id 找到请求并等待结算
	var trace map[string]any
	for deadline := time.Now().Add(10 * time.Second); ; {
		code, d := api("alice", "GET", "/requests/"+reqID, nil)
		if code == 200 {
			trace, _ = d["trace"].(map[string]any)
			if trace["settlement_state"] == "settled" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("request %s not settled: %d %v", reqID, code, d)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// 员工的视图没有路由细节；开发人员的视图有（计划 003 的 KTD10）。
	if _, leaked := trace["route_source"]; trace["served_model"] != served1 || leaked || trace["cost_micros"].(float64) <= 0 {
		t.Fatalf("trace = %v (served header %q)", trace, served1)
	}
	if code, d := api("devin", "GET", "/requests/"+reqID, nil); code != 200 || d["trace"].(map[string]any)["route_source"] == nil || d["candidates"] == nil {
		t.Fatalf("developer trace view must include routing details: %d %v", code, d)
	}
	if code, list := api("bob", "GET", "/requests?request_id="+reqID, nil); code != 200 || len(list["items"].([]any)) != 1 {
		t.Fatalf("manager lookup by request id: %d %v", code, list)
	}

	// 6. 撤销 → 7. 被拒
	code, revoked := api("olivia", "POST", "/grants/"+grantID+"/revoke", map[string]any{"reason": "项目结束"})
	if code != 200 || revoked["changed"] != true {
		t.Fatalf("revoke: %d %v", code, revoked)
	}
	resp, body = do("POST", "/v1/chat/completions", key, map[string]any{"model": "auto",
		"messages": []any{map[string]any{"role": "user", "content": "还能用吗"}}}, nil)
	if resp.StatusCode != 403 || !strings.Contains(string(body), "key_revoked") {
		t.Fatalf("revoked key: %d %s", resp.StatusCode, body)
	}

	// 8. 部门成本 = 账本结算之和
	code, costs := api("frank", "GET", "/costs/departments", nil)
	if code != 200 {
		t.Fatalf("costs: %d %v", code, costs)
	}
	var platform map[string]any
	for _, row := range costs["departments"].([]any) {
		if m := row.(map[string]any); m["department_id"] == "platform" {
			platform = m
		}
	}
	if platform == nil || platform["total_micros"] != trace["cost_micros"] || platform["requests_admitted"] != float64(1) || platform["requests_rejected"] != float64(1) {
		t.Fatalf("platform cost row = %v (trace cost %v)", platform, trace["cost_micros"])
	}

	// 9. 账本零漂移
	rep, err := a.Ledger.Verify(context.Background())
	if err != nil || !rep.OK() {
		t.Fatalf("ledger drift: %v %v", err, rep.Drifts)
	}

	// 10. 开发者看板与就绪检查（计划 003 的 U9）：看板不含任何 token、管理密码或加密密钥，数据库只显示相对路径。
	var ready *http.Response
	for deadline := time.Now().Add(15 * time.Second); ; {
		ready, _ = do("GET", "/jev/readyz", "", nil, nil)
		if ready.StatusCode == 200 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ready.StatusCode != 200 {
		t.Fatalf("readyz while running: %d", ready.StatusCode)
	}
	resp, body = do("GET", "/jev/api/v1/dev/overview", tokens["devin"], nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("developer overview: %d %s", resp.StatusCode, body)
	}
	for name, secret := range map[string]string{"admin password": testutil.TestAdminPassword, "encryption key": testutil.TestEncryptionKey,
		"admin user": testutil.TestAdminUser, "db path": root} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("developer overview leaks the %s", name)
		}
	}
	for id, tok := range tokens {
		if strings.Contains(string(body), tok) {
			t.Fatalf("developer overview leaks the token of %s", id)
		}
	}
	var ov map[string]any
	if err := json.Unmarshal(body, &ov); err != nil || ov["database"].(map[string]any)["path"] == "" ||
		ov["concurrency"].(map[string]any)["jev"].(map[string]any)["state"] != "closed" {
		t.Fatalf("overview = %s (%v)", body, err)
	}
	if code, _ := api("alice", "GET", "/dev/overview", nil); code != 403 {
		t.Fatalf("an employee opening the developer overview: %d", code)
	}
	// 后台循环停止后就绪检查返回 503 并带 Retry-After。
	a.cancel()
	a.bgWG.Wait()
	resp, body = do("GET", "/jev/readyz", "", nil, nil)
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") == "" || !strings.Contains(string(body), "not running") {
		t.Fatalf("readyz after the background loops stopped: %d %s", resp.StatusCode, body)
	}
}
