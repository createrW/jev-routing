package testutil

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
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/bifrostboot"
	"jevrouting/internal/mockllm"
	"jevrouting/internal/models"
)

// 测试栈使用的固定凭证；同一测试进程中的所有栈必须使用同一个加密密钥（上游加密密钥是进程级全局量）。
const (
	TestAdminUser     = "jev-test-admin"
	TestAdminPassword = "jev-test-admin-password-0123456789"
	TestEncryptionKey = "jev-test-encryption-key-0123456789abcdef"
)

// StackOptions 配置进程内栈。
type StackOptions struct {
	Plugins    []bifrostboot.Plugin
	JevHandler http.Handler
	// RegistryPath 默认为仓库中的 config/models.yaml。
	RegistryPath string
	LogLevel     schemas.LogLevel
	DevMode      bool
	// ProviderRequestTimeout 覆盖每个 provider 的请求超时（默认 120s）。
	ProviderRequestTimeout time.Duration
}

// Stack 是一个运行中的 mockllm + 嵌入式 Bifrost（jevgw 网关部分）。
type Stack struct {
	t        testing.TB
	opts     StackOptions
	AppDir   string
	LogPath  string
	Mock     *mockllm.Server
	MockHTTP *httptest.Server
	Registry *models.Registry
	GW       *bifrostboot.Gateway
	BaseURL  string
	port     int
	served   chan error
	logFile  *os.File
	stopMu   sync.Mutex
}

// RepoRoot 返回仓库根目录。
func RepoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// StartStack 启动 mockllm 与 jevgw 网关；测试结束时自动关闭。栈不能并行运行（上游有进程级全局状态）。
func StartStack(t testing.TB, opts StackOptions) *Stack {
	t.Helper()
	if RaceEnabled {
		// 固定版本的上游在流式 PostLLMHook 与关闭路径上存在数据竞争（docs/unverified.md），
		// 嵌入式 Bifrost 的集成测试由 scripts/dev/test.sh 的非 race 一遍运行。
		t.Skip("embedded Bifrost has known upstream data races; integration tests run in the non-race pass")
	}
	IsolateEnv(t)
	if opts.RegistryPath == "" {
		opts.RegistryPath = filepath.Join(RepoRoot(), "config", "models.yaml")
	}
	if opts.LogLevel == "" {
		opts.LogLevel = schemas.LogLevelInfo
	}
	reg, err := models.Load(opts.RegistryPath, os.Getenv)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	root := t.TempDir()
	s := &Stack{
		t:        t,
		opts:     opts,
		AppDir:   filepath.Join(root, "bifrost"),
		LogPath:  filepath.Join(root, "bifrost.log"),
		Mock:     mockllm.New(mockllm.Config{}),
		Registry: reg,
	}
	s.MockHTTP = httptest.NewServer(s.Mock.Handler())
	t.Cleanup(func() {
		s.Stop()
		s.Mock.Close()
		s.MockHTTP.Close()
		if t.Failed() {
			s.dumpLogTail(80)
		}
	})
	s.boot()
	return s
}

// IsolateEnv 设置测试用的 Bifrost 凭证并清空可能让上游探测真实 provider、走代理或切换开发模式的环境变量。
func IsolateEnv(t testing.TB) {
	t.Setenv(bifrostboot.EnvAdminUser, TestAdminUser)
	t.Setenv(bifrostboot.EnvAdminPassword, TestAdminPassword)
	t.Setenv(bifrostboot.EnvEncryptionKey, TestEncryptionKey)
	// 防止上游按宿主环境变量自动探测真实 provider、走代理或切换 UI 开发模式。
	for _, k := range []string{
		"OPENAI_API_KEY", "OPENAI_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_KEY", "MISTRAL_API_KEY", "MISTRAL_KEY",
		"BIFROST_ENCRYPTION_KEY", "BIFROST_SETUP_TOKEN", "BIFROST_UI_DEV", "BIFROST_HARNESS_CLIENT_METADATA_PRIVATE_ALLOWLIST",
		"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy",
	} {
		t.Setenv(k, "")
	}
}

func (s *Stack) boot() {
	t := s.t
	t.Helper()
	addr := "127.0.0.1:0"
	if s.port != 0 {
		addr = "127.0.0.1:" + strconv.Itoa(s.port) // 重启时复用端口，使生成的配置字节保持一致
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s.port = ln.Addr().(*net.TCPAddr).Port
	s.BaseURL = "http://127.0.0.1:" + strconv.Itoa(s.port)

	if s.logFile == nil {
		f, err := os.OpenFile(s.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		s.logFile = f
	}
	gw, err := bifrostboot.Boot(context.Background(), bifrostboot.BootOptions{
		Registry: s.Registry,
		Config: bifrostboot.Options{
			AppDir:                 s.AppDir,
			ListenHost:             "127.0.0.1",
			ListenPort:             s.port,
			BaseURLOverrides:       map[string]string{"mockllm": s.MockHTTP.URL},
			ProviderRequestTimeout: s.opts.ProviderRequestTimeout,
		},
		Version:    "test",
		Logger:     NewLogger(s.logFile, s.opts.LogLevel),
		Plugins:    s.opts.Plugins,
		JevHandler: s.opts.JevHandler,
		DevMode:    s.opts.DevMode,
	})
	if err != nil {
		ln.Close()
		s.dumpLogTail(80)
		t.Fatalf("boot gateway: %v", err)
	}
	s.GW = gw
	s.served = make(chan error, 1)
	go func() { s.served <- gw.Serve(ln) }()
	s.waitHealthy()
}

func (s *Stack) waitHealthy() {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(s.BaseURL + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.t.Fatalf("gateway did not become healthy at %s", s.BaseURL)
}

// Stop 关闭网关（mockllm 保持运行），可重复调用。
func (s *Stack) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.StopWithContext(ctx); err != nil {
		s.t.Logf("gateway shutdown: %v", err)
	}
}

// StopWithContext 关闭网关并等待 Serve 返回；ctx 限定关闭过程等待连接结束的时间。已停止时什么也不做。
func (s *Stack) StopWithContext(ctx context.Context) error {
	// 先摘掉 GW：即使这次关闭没有按期返回，之后的 Stop（包括测试清理）也不会对同一个网关再关一次。
	s.stopMu.Lock()
	gw := s.GW
	s.GW = nil
	s.stopMu.Unlock()
	if gw == nil {
		return nil
	}
	err := gw.Shutdown(ctx)
	select {
	case <-s.served:
	case <-time.After(10 * time.Second):
		s.t.Logf("gateway Serve did not return after shutdown")
	}
	return err
}

// Restart 在同一 app-dir 与端口上重新启动网关。
func (s *Stack) Restart() {
	s.t.Helper()
	s.Stop()
	s.boot()
}

func (s *Stack) dumpLogTail(n int) {
	f, err := os.Open(s.LogPath)
	if err != nil {
		return
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	s.t.Logf("---- last %d lines of %s ----\n%s", len(lines), s.LogPath, strings.Join(lines, "\n"))
}

// Do 发送请求；headers 中的值原样设置。
func (s *Stack) Do(method, path string, body []byte, headers map[string]string) (*http.Response, []byte) {
	s.t.Helper()
	req, err := http.NewRequest(method, s.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

// Admin 以 Basic 认证调用 Bifrost admin API，并把 JSON 响应解码到 out（可为 nil）。
func (s *Stack) Admin(method, path string, in, out any) int {
	s.t.Helper()
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			s.t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, s.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.SetBasicAuth(TestAdminUser, TestAdminPassword)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("admin %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			s.t.Fatalf("admin %s %s: decode %q: %v", method, path, data, err)
		}
	}
	return resp.StatusCode
}

// VK 是测试创建的 Bifrost 虚拟 key。
type VK struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CreateVK 经 admin API 创建只允许 mockllm 指定模型的 VK。
func (s *Stack) CreateVK(name string, allowedModels []string) VK {
	s.t.Helper()
	var out struct {
		VirtualKey VK `json:"virtual_key"`
	}
	status := s.Admin(http.MethodPost, "/api/governance/virtual-keys", map[string]any{
		"name":      name,
		"is_active": true,
		"provider_configs": []map[string]any{{
			"provider":       "mockllm",
			"weight":         1.0,
			"allowed_models": allowedModels,
			"key_ids":        []string{"*"},
		}},
		"disable_content_logging": true,
	}, &out)
	if status != http.StatusOK || out.VirtualKey.Value == "" {
		s.t.Fatalf("create VK %s: status %d, %+v", name, status, out)
	}
	return out.VirtualKey
}

// ChatJSON 构造一个 chat completions 请求体。
func ChatJSON(model, userText string, stream bool, extra map[string]any) []byte {
	body := map[string]any{
		"model":    model,
		"messages": []any{map[string]any{"role": "user", "content": userText}},
	}
	if stream {
		body["stream"] = true
	}
	for k, v := range extra {
		body[k] = v
	}
	b, _ := json.Marshal(body)
	return b
}

// SSEFrames 解析 SSE 响应体中的 data 帧。
func SSEFrames(body []byte) []string {
	var frames []string
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "data: ") {
			frames = append(frames, strings.TrimPrefix(line, "data: "))
		} else if strings.HasPrefix(line, "data:") {
			frames = append(frames, strings.TrimPrefix(line, "data:"))
		}
	}
	return frames
}

// Eventually 轮询 cond 直到为真或超时。
func Eventually(t testing.TB, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v: %s", timeout, msg)
}

// MustJSON 序列化 v，失败时终止测试。
func MustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(fmt.Errorf("marshal: %w", err))
	}
	return b
}
