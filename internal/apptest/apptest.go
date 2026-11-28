// Package apptest 在测试进程内启动完整装配的 jevgw（真实嵌入式 Bifrost + 网关插件 + 机器人 + 控制面）与 mockllm。
// 嵌入式 Bifrost 在 -race 下有已知的上游数据竞争，调用方应在 race 模式下跳过（testutil.RaceEnabled）。
package apptest

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/app"
	"jevrouting/internal/controlplane"
	"jevrouting/internal/mockllm"
	"jevrouting/internal/testutil"
)

// Principals 是 config/jev.example.yaml 中的 principal。
var Principals = []string{"alice", "erin", "devin", "bob", "carol", "hank", "dan", "grace", "olivia", "frank", "root"}

// Env 是一个运行中的栈。
type Env struct {
	App     *app.App
	BaseURL string
	MockURL string
	DBPath  string
	Mock    *mockllm.Server
	Tokens  map[string]string

	stopOnce sync.Once
	stop     func()
}

// Stop 按生产关闭顺序关闭 jevgw（幂等；测试结束时也会自动调用）。
func (e *Env) Stop() { e.stopOnce.Do(e.stop) }

// Options 配置栈。
type Options struct {
	DevMode bool
	// ConfigPatch 可以改写 config/jev.example.yaml 的文本（例如缩短对账宽限期）。
	ConfigPatch func(string) string
}

// Start 启动栈并在测试结束时关闭。
func Start(t *testing.T, o Options) *Env {
	t.Helper()
	testutil.IsolateEnv(t)
	env := &Env{Tokens: map[string]string{}}
	for _, id := range Principals {
		env.Tokens[id] = "apptest-token-" + id + "-0123456789abcdef0123456789"
		t.Setenv(controlplane.TokenEnvName(id), env.Tokens[id])
	}
	env.Mock = mockllm.New(mockllm.Config{})
	mockHTTP := httptest.NewServer(env.Mock.Handler())
	env.MockURL = mockHTTP.URL
	t.Cleanup(func() { mockHTTP.Close(); env.Mock.Close() })

	root := t.TempDir()
	repo := testutil.RepoRoot()
	cfgPath := filepath.Join(repo, "config", "jev.example.yaml")
	if o.ConfigPatch != nil {
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		cfgPath = filepath.Join(root, "jev.yaml")
		if err := os.WriteFile(cfgPath, []byte(o.ConfigPatch(string(data))), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	logFile, err := os.Create(filepath.Join(root, "jevgw.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logFile.Close() })
	a, err := app.Build(context.Background(), app.Options{
		AppDir: filepath.Join(root, "bifrost"), DBPath: filepath.Join(root, "jev.db"), ListenHost: "127.0.0.1", ListenPort: port,
		ModelsPath: filepath.Join(repo, "config", "models.yaml"), ConfigPath: cfgPath, Version: "apptest", DevMode: o.DevMode,
		Logger: testutil.NewLogger(logFile, schemas.LogLevelInfo), BaseURLOverrides: map[string]string{"mockllm": env.MockURL},
		RobotInterval: 200 * time.Millisecond,
	})
	if err != nil {
		ln.Close()
		t.Fatalf("build: %v", err)
	}
	env.App = a
	env.BaseURL = "http://127.0.0.1:" + strconv.Itoa(port)
	env.DBPath = filepath.Join(root, "jev.db")
	served := make(chan error, 1)
	go func() { served <- a.Serve(ln) }()
	env.stop = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = a.Shutdown(ctx)
		<-served
	}
	t.Cleanup(func() {
		env.Stop()
		if t.Failed() {
			data, _ := os.ReadFile(logFile.Name())
			lines := strings.Split(string(data), "\n")
			t.Logf("---- jevgw log tail ----\n%s", strings.Join(lines[max(0, len(lines)-60):], "\n"))
		}
	})
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, err := http.Get(env.BaseURL + "/jev/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return env
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("jevgw not healthy")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// DefaultKey 等机器人为 token 对应的人签发好默认 Key（启动时自动开通，计划 003 的 KTD5），再查看它，
// 返回 grant id 与 Key 明文。最多等 30 秒。
func DefaultKey(t testing.TB, baseURL, token string) (string, string) {
	t.Helper()
	get := func(method, path string) (int, map[string]any) {
		req, _ := http.NewRequest(method, baseURL+"/jev/api/v1"+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		code, out := get("GET", "/me/keys")
		if code != 200 {
			t.Fatalf("GET /me/keys: %d %v", code, out)
		}
		items, _ := out["items"].([]any)
		for _, it := range items {
			k := it.(map[string]any)
			if k["kind"] == "default" && k["status"] == "active" {
				gid := k["id"].(string)
				code, revealed := get("POST", "/grants/"+gid+"/reveal")
				key, _ := revealed["key"].(string)
				if code != 200 || key == "" {
					t.Fatalf("reveal %s: %d %v", gid, code, revealed)
				}
				return gid, key
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no active default key after 30s: %v", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
