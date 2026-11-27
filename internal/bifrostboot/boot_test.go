package bifrostboot_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/bifrostboot"
	"jevrouting/internal/bifrostui"
	"jevrouting/internal/testutil"
)

// TestWalkingSkeletonChatThroughMock 是 KTD1 的第一个证明：wrapper main 嵌入固定版本的 Bifrost，
// 只用生成的本地 datasheet 启动，经 VK 把非流式与流式 chat 转发到 mockllm 并拿到 usage。
func TestWalkingSkeletonChatThroughMock(t *testing.T) {
	st := testutil.StartStack(t, testutil.StackOptions{})
	vk := st.CreateVK("skeleton", []string{"cheap-mini"})

	resp, body := st.Do(http.MethodPost, "/v1/chat/completions",
		testutil.ChatJSON("mockllm/cheap-mini", "hello [[mock:tokens=5]]", false, nil),
		map[string]string{"Authorization": "Bearer " + vk.Value})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("non-stream status %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v: %s", err, body)
	}
	if len(out.Choices) != 1 || !strings.HasPrefix(out.Choices[0].Message.Content, "[cheap-mini]") || out.Usage.CompletionTokens != 5 {
		t.Fatalf("unexpected non-stream response: %s", body)
	}

	resp, body = st.Do(http.MethodPost, "/v1/chat/completions",
		testutil.ChatJSON("mockllm/cheap-mini", "hello [[mock:tokens=4]]", true, nil),
		map[string]string{"Authorization": "Bearer " + vk.Value})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status %d: %s", resp.StatusCode, body)
	}
	frames := testutil.SSEFrames(body)
	if len(frames) == 0 || frames[len(frames)-1] != "[DONE]" {
		t.Fatalf("stream did not end with [DONE]: %s", body)
	}
	sawUsage := false
	for _, f := range frames {
		if strings.Contains(f, `"completion_tokens":4`) {
			sawUsage = true
		}
	}
	if !sawUsage {
		t.Fatalf("stream carried no usage with completion_tokens=4: %s", body)
	}
	if recs := st.Mock.Requests(""); len(recs) != 2 {
		t.Fatalf("mockllm saw %d requests, want 2: %+v", len(recs), recs)
	}
}

// TestRestartKeepsConfigAndRobotGovernance 验证 KTD23 的归属矩阵：重启时 config.json 字节不变、插件顺序不变，
// 机器人经 REST 创建的 team 与 VK 不被删除且仍可用于推理。
func TestRestartKeepsConfigAndRobotGovernance(t *testing.T) {
	probe := &testutil.ProbePlugin{}
	st := testutil.StartStack(t, testutil.StackOptions{Plugins: []bifrostboot.Plugin{
		{Plugin: probe, Placement: schemas.PluginPlacementPreBuiltin, Order: 0},
	}})
	var team struct {
		Team struct {
			ID string `json:"id"`
		} `json:"team"`
	}
	if status := st.Admin(http.MethodPost, "/api/governance/teams", map[string]any{"name": "jev-dept-platform"}, &team); status != http.StatusOK || team.Team.ID == "" {
		t.Fatalf("create team: status %d %+v", status, team)
	}
	vk := st.CreateVK("jev-grant-restart", []string{"cheap-mini"})
	configBefore := append([]byte(nil), st.GW.ConfigBytes...)
	orderBefore := st.GW.Server.Config.GetPluginOrder()
	t.Logf("OBSERVED plugin order: %v", orderBefore)
	if len(orderBefore) == 0 || orderBefore[0] != probe.GetName() {
		t.Errorf("pre_builtin order 0 plugin should be first, got %v", orderBefore)
	}

	st.Restart()

	if !bytes.Equal(configBefore, st.GW.ConfigBytes) {
		t.Errorf("generated config.json changed across restart")
	}
	if onDisk, err := os.ReadFile(filepath.Join(st.AppDir, bifrostboot.ConfigFileName)); err != nil || !bytes.Equal(onDisk, configBefore) {
		t.Errorf("config.json on disk differs after restart (err=%v)", err)
	}
	if orderAfter := st.GW.Server.Config.GetPluginOrder(); !slices.Equal(orderBefore, orderAfter) {
		t.Errorf("plugin order changed across restart: %v -> %v", orderBefore, orderAfter)
	}
	var got struct {
		VirtualKey testutil.VK `json:"virtual_key"`
	}
	if status := st.Admin(http.MethodGet, "/api/governance/virtual-keys/"+vk.ID, nil, &got); status != http.StatusOK || got.VirtualKey.Value != vk.Value {
		t.Errorf("robot-created VK lost across restart: status %d", status)
	}
	if status := st.Admin(http.MethodGet, "/api/governance/teams/"+team.Team.ID, nil, nil); status != http.StatusOK {
		t.Errorf("robot-created team lost across restart: status %d", status)
	}
	resp, body := st.Do(http.MethodPost, "/v1/chat/completions", testutil.ChatJSON("mockllm/cheap-mini", "after restart", false, nil),
		map[string]string{"Authorization": "Bearer " + vk.Value})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("inference with pre-restart VK failed: %d %s", resp.StatusCode, body)
	}
	if !st.GW.SelfCheck.OK() {
		t.Errorf("self-check problems after restart: %v", st.GW.SelfCheck.Problems)
	}
}

// TestJevMountGuards 验证 /jev 子 mux 的挂载与防护（KTD1、KTD11）。
func TestJevMountGuards(t *testing.T) {
	jev := http.NewServeMux()
	jev.HandleFunc("/jev/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	jev.HandleFunc("POST /jev/echo", func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) })
	st := testutil.StartStack(t, testutil.StackOptions{JevHandler: jev})

	resp, body := st.Do(http.MethodGet, "/jev/healthz", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok"`) {
		t.Fatalf("/jev/healthz: %d %s", resp.StatusCode, body)
	}
	resp, body = st.Do(http.MethodGet, "/", nil, nil)
	if bifrostui.Built() {
		if resp.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(string(body)), "<html") {
			t.Errorf("Bifrost UI at /: %d", resp.StatusCode)
		}
	} else if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unbuilt UI should return 404 at /, got %d", resp.StatusCode)
	}
	if resp, _ = st.Do(http.MethodGet, "/jev/no-such-route", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("/jev routes must not fall through to the Bifrost UI catch-all, got %d", resp.StatusCode)
	}

	resp, _ = st.Do(http.MethodGet, "/jev/panic", nil, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("panic in /jev handler: status %d, want 500", resp.StatusCode)
	}
	if resp, _ = st.Do(http.MethodGet, "/jev/healthz", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("process did not survive a /jev panic")
	}

	big := bytes.Repeat([]byte("a"), bifrostboot.DefaultJevMaxBodyBytes+1)
	if resp, _ = st.Do(http.MethodPost, "/jev/echo", big, nil); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized /jev POST: status %d, want 413", resp.StatusCode)
	}
	if resp, body = st.Do(http.MethodPost, "/jev/echo", []byte(`{"x":1}`), map[string]string{"Origin": st.BaseURL}); resp.StatusCode != http.StatusOK || string(body) != `{"x":1}` {
		t.Errorf("same-origin POST: %d %s", resp.StatusCode, body)
	}
	for _, origin := range []string{"http://evil.example", "http://localhost:3000"} {
		resp, _ = st.Do(http.MethodOptions, "/jev/echo", nil, map[string]string{"Origin": origin, "Access-Control-Request-Method": "POST"})
		if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("cross-origin preflight from %s: status %d allow-origin %q", origin, resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
		}
	}

	for _, path := range []string{"/jev/healthz", "/health", "/v1/models"} {
		req, _ := http.NewRequest(http.MethodGet, st.BaseURL+path, nil)
		req.Host = "evil.example:8080"
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Errorf("DNS-rebinding Host on %s: status %d, want 403", path, r.StatusCode)
		}
	}
}

// TestShutdownHonorsContextWithUnusedConnection 复现 TestNoRouteBypassesTheLedger 偶发的清理卡死：
// 客户端连接池里一条从未发送过请求的连接（预拨号后没有用上）会让 fasthttp 的关闭一直等待，
// Shutdown 必须受调用方 ctx 的期限约束，而不是无限等下去。
func TestShutdownHonorsContextWithUnusedConnection(t *testing.T) {
	st := testutil.StartStack(t, testutil.StackOptions{})
	waitOpen := func(want int32) { t.Helper(); waitOpenConns(t, st, want) }
	// 就绪探测留下的 keep-alive 连接也算打开的连接：先关掉，计数才只反映下面这条空连接。
	http.DefaultClient.CloseIdleConnections()
	waitOpen(0)
	conn, err := net.Dial("tcp", strings.TrimPrefix(st.BaseURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waitOpen(1) // 服务端已经接受这条连接，正在等它的第一个请求

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	done := make(chan error, 1)
	go func() { done <- st.StopWithContext(ctx) }()
	select {
	case err := <-done:
		// 这条连接确实挡住了关闭（没有立刻返回），而关闭是被 ctx 的期限截断的。
		if elapsed := time.Since(started); !errors.Is(err, context.DeadlineExceeded) || elapsed < 1500*time.Millisecond {
			t.Fatalf("shutdown returned after %s with %v; want it to wait for the unused connection until the 2s deadline",
				elapsed.Round(time.Millisecond), err)
		}
	case <-time.After(8 * time.Second):
		// 关闭这条连接应当立刻解除阻塞：它是唯一让关闭等待的原因。
		closedAt := time.Now()
		conn.Close()
		select {
		case <-done:
			t.Fatalf("Shutdown ignored its 2s deadline for 8s; it returned %s after the unused connection was closed",
				time.Since(closedAt).Round(time.Millisecond))
		case <-time.After(10 * time.Second):
			t.Fatal("Shutdown ignored its 2s deadline and stayed blocked even after the unused connection was closed")
		}
	}
}

// waitOpenConns 等到 HTTP 服务器当前打开的连接数等于 want。
func waitOpenConns(t *testing.T, st *testutil.Stack, want int32) {
	t.Helper()
	srv := st.GW.Server.Server
	deadline := time.Now().Add(3 * time.Second)
	for srv.GetOpenConnectionsCount() != want {
		if time.Now().After(deadline) {
			t.Fatalf("open connections = %d, want %d", srv.GetOpenConnectionsCount(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestCloseUnusedConnectionsLeavesUsedConnectionsAlone：关闭流程只断开从未承载过请求的连接，
// 用过的 keep-alive 连接留给 fasthttp 自己的关闭逻辑，不打断任何请求。
func TestCloseUnusedConnectionsLeavesUsedConnectionsAlone(t *testing.T) {
	st := testutil.StartStack(t, testutil.StackOptions{})
	http.DefaultClient.CloseIdleConnections()
	waitOpenConns(t, st, 0)

	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()
	get := func() {
		t.Helper()
		// 走 /jev 路由：它不经过上游的根处理函数，“已使用”的标记必须挂在最外层才看得到这类请求。
		resp, err := client.Get(st.BaseURL + "/jev/healthz")
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("healthz: %d", resp.StatusCode)
		}
	}
	get() // 这条连接已经承载过请求，现在在客户端连接池里空闲
	waitOpenConns(t, st, 1)
	raw, err := net.Dial("tcp", strings.TrimPrefix(st.BaseURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	waitOpenConns(t, st, 2)

	if n := st.GW.CloseUnusedConnections(); n != 1 {
		t.Fatalf("closed %d connections, want only the one that never sent a request", n)
	}
	waitOpenConns(t, st, 1)
	raw.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := raw.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the unused connection must have been closed by the server, read err = %v", err)
	}
	get() // 用过的连接不受影响
	if n := st.GW.CloseUnusedConnections(); n != 0 {
		t.Fatalf("second call closed %d connections, want 0", n)
	}
}
