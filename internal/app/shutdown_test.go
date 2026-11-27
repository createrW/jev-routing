package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"jevrouting/internal/bifrostboot"
	"jevrouting/internal/controlplane"
	"jevrouting/internal/ledger"
	"jevrouting/internal/mockllm"
	"jevrouting/internal/store"
	"jevrouting/internal/testutil"
)

// jevgwBin 是本包进程级测试共用的 jevgw 二进制：整个测试进程只构建一次，TestMain 结束时删除。
var jevgwBin struct {
	once sync.Once
	dir  string
	path string
	out  []byte
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if jevgwBin.dir != "" {
		os.RemoveAll(jevgwBin.dir)
	}
	os.Exit(code)
}

// builtJevgw 返回构建好的 jevgw 路径。
func builtJevgw(t *testing.T) string {
	t.Helper()
	jevgwBin.once.Do(func() {
		if jevgwBin.dir, jevgwBin.err = os.MkdirTemp("", "jevgw-test-"); jevgwBin.err != nil {
			return
		}
		jevgwBin.path = filepath.Join(jevgwBin.dir, "jevgw")
		build := exec.Command("go", "build", "-tags", "sqlite_static", "-o", jevgwBin.path, "./cmd/jevgw")
		build.Dir = testutil.RepoRoot()
		jevgwBin.out, jevgwBin.err = build.CombinedOutput()
	})
	if jevgwBin.err != nil {
		t.Fatalf("build jevgw: %v\n%s", jevgwBin.err, jevgwBin.out)
	}
	return jevgwBin.path
}

// jevgwProc 是一个真实的 jevgw 进程及其运行目录（生产模式：上游 Start() 自己监听并处理信号）。
type jevgwProc struct {
	t       *testing.T
	cmd     *exec.Cmd
	exited  chan struct{} // cmd.Wait 返回后关闭；之后才能读 cmd.ProcessState
	base    string
	addr    string
	logPath string
	dbPath  string
	tokens  map[string]string
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// launchJevgw 在给定端口上启动 jevgw，不等它就绪。测试结束时仍在运行的进程会被杀掉。
func launchJevgw(t *testing.T, port int) *jevgwProc {
	t.Helper()
	bin := builtJevgw(t)
	root := t.TempDir()
	repo := testutil.RepoRoot()
	mock := mockllm.New(mockllm.Config{})
	mockHTTP := httptest.NewServer(mock.Handler())
	t.Cleanup(func() { mockHTTP.Close(); mock.Close() })

	modelsYAML, err := os.ReadFile(filepath.Join(repo, "config", "models.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	modelsPath := filepath.Join(root, "models.yaml")
	if err := os.WriteFile(modelsPath, bytes.ReplaceAll(modelsYAML, []byte("http://127.0.0.1:18080"), []byte(mockHTTP.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &jevgwProc{t: t, exited: make(chan struct{}), addr: "127.0.0.1:" + strconv.Itoa(port), base: "http://127.0.0.1:" + strconv.Itoa(port),
		logPath: filepath.Join(root, "jevgw.log"), dbPath: filepath.Join(root, "jev.db"), tokens: map[string]string{}}
	env := []string{"HOME=" + filepath.Join(root, "home"), "PATH=" + os.Getenv("PATH"),
		bifrostboot.EnvAdminUser + "=" + testutil.TestAdminUser, bifrostboot.EnvAdminPassword + "=" + testutil.TestAdminPassword,
		bifrostboot.EnvEncryptionKey + "=" + testutil.TestEncryptionKey}
	for _, id := range []string{"alice", "bob"} {
		p.tokens[id] = "shutdown-token-" + id + "-0123456789abcdef0123456789"
		env = append(env, controlplane.TokenEnvName(id)+"="+p.tokens[id])
	}
	logFile, err := os.OpenFile(p.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	p.cmd = exec.Command(bin, "-app-dir", filepath.Join(root, "bifrost"), "-db", p.dbPath,
		"-config", filepath.Join(repo, "config", "jev.example.yaml"), "-models", modelsPath, "-port", strconv.Itoa(port))
	p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = env, logFile, logFile
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	logFile.Close()
	go func() {
		_ = p.cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		select {
		case <-p.exited:
		default:
			_ = p.cmd.Process.Kill()
			<-p.exited
		}
		if t.Failed() {
			t.Logf("---- jevgw log tail ----\n%s", tail(p.log(), 40))
		}
	})
	return p
}

// startJevgw 启动 jevgw 并等到健康检查通过。
func startJevgw(t *testing.T) *jevgwProc {
	t.Helper()
	p := launchJevgw(t, freePort(t))
	deadline := time.Now().Add(60 * time.Second)
	for {
		if resp, err := http.Get(p.base + "/jev/healthz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return p
			}
		}
		select {
		case <-p.exited:
			t.Fatalf("jevgw exited before becoming healthy:\n%s", tail(p.log(), 40))
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("jevgw not healthy:\n%s", tail(p.log(), 40))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (p *jevgwProc) log() string {
	data, _ := os.ReadFile(p.logPath)
	return string(data)
}

// shutdownLog 返回进程日志里从收到信号开始的部分（去掉逐请求的访问日志），用于在 -v 下看清走了哪条关闭路径。
func (p *jevgwProc) shutdownLog() string {
	log := p.log()
	i := strings.Index(log, "received signal")
	if j := strings.Index(log, "received terminated"); j >= 0 && (i < 0 || j < i) {
		i = j
	}
	if i < 0 {
		return "(no shutdown lines)"
	}
	var out []string
	for _, line := range strings.Split(log[strings.LastIndex(log[:i], "\n")+1:], "\n") {
		if line != "" && !strings.Contains(line, "http.method") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// waitLog 等到进程日志里出现 substr。
func (p *jevgwProc) waitLog(substr string, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for !strings.Contains(p.log(), substr) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

func (p *jevgwProc) api(who, method, path string, body any) map[string]any {
	p.t.Helper()
	var rd io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, p.base+"/jev/api/v1"+path, rd)
	req.Header.Set("Authorization", "Bearer "+p.tokens[who])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// issueKey 走一遍申请、审批、领取，返回可用的 Key。
func (p *jevgwProc) issueKey() string {
	p.t.Helper()
	app := p.api("alice", "POST", "/applications", map[string]any{"models": []string{"mockllm/cheap-mini"}, "budget_micros": 1_000_000,
		"validity_seconds": 3600, "reason": "shutdown test"})
	approved := p.api("bob", "POST", "/applications/"+app["id"].(string)+"/approve", map[string]any{})
	revealed := p.api("alice", "POST", "/grants/"+approved["grant"].(map[string]any)["id"].(string)+"/reveal", nil)
	return revealed["key"].(string)
}

// stuckStream 发起一个卡在 provider 上的流式请求，等到第一段内容已经交付给客户端，返回它的请求 ID。
func (p *jevgwProc) stuckStream() string {
	p.t.Helper()
	body, _ := json.Marshal(map[string]any{"model": "mockllm/cheap-mini", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "[[mock:tokens=5]][[mock:hang]] 请回答"}}})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	p.t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "POST", p.base+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+p.issueKey())
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{}).Do(req)
	if err != nil || resp.StatusCode != 200 {
		p.t.Fatalf("stream: %v %v", resp, err)
	}
	p.t.Cleanup(func() { resp.Body.Close() })
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data: ") && strings.Contains(sc.Text(), "content") {
			return resp.Header.Get("x-jev-request-id") // 已经向客户端交付了内容，流随后卡住
		}
	}
	p.t.Fatalf("the stream ended before delivering content: %v", sc.Err())
	return ""
}

func (p *jevgwProc) sigterm() {
	p.t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		p.t.Fatal(err)
	}
}

// waitExit 等待进程退出；超过 limit 仍未退出时返回 false（进程留给测试清理去杀）。
func (p *jevgwProc) waitExit(limit time.Duration) bool {
	select {
	case <-p.exited:
		return true
	case <-time.After(limit):
		return false
	}
}

// terminate 发送 SIGTERM 并等待进程退出，返回是否退出与耗时。
func (p *jevgwProc) terminate(limit time.Duration) (exited bool, took time.Duration) {
	p.t.Helper()
	// 关掉测试自己连接池里的空闲连接，让被测进程里只剩下本测试有意留下的连接。
	http.DefaultClient.CloseIdleConnections()
	start := time.Now()
	p.sigterm()
	exited = p.waitExit(limit)
	return exited, time.Since(start)
}

// exitCode 只能在进程退出之后调用。
func (p *jevgwProc) exitCode() int { return p.cmd.ProcessState.ExitCode() }

func (p *jevgwProc) verifyLedger() {
	p.t.Helper()
	st, err := store.OpenReadOnly(context.Background(), p.dbPath)
	if err != nil {
		p.t.Fatal(err)
	}
	defer st.Close()
	rep, err := ledger.New(st, nil).Verify(context.Background())
	if err != nil || !rep.OK() {
		p.t.Fatalf("ledger drift after shutdown: %v %v", err, rep.Drifts)
	}
}

// requireSettled 断言这笔预留在关闭后不再是冻结状态，并且账本零漂移。
func (p *jevgwProc) requireSettled(reqID string) {
	p.t.Helper()
	st, err := store.OpenReadOnly(context.Background(), p.dbPath)
	if err != nil {
		p.t.Fatal(err)
	}
	var state string
	err = st.R.QueryRow(`SELECT state FROM reservations WHERE id = ?`, reqID).Scan(&state)
	st.Close()
	if err != nil || state == ledger.StateHeld {
		p.t.Fatalf("reservation %s after shutdown: state=%q err=%v, want it settled out of %q", reqID, state, err, ledger.StateHeld)
	}
	p.verifyLedger()
}

func skipUnlessProcessTests(t *testing.T) {
	t.Helper()
	if testutil.RaceEnabled || testing.Short() {
		t.Skip("process-level shutdown test runs in the non-race, non-short pass")
	}
}

// TestSigtermWithUnusedConnectionStillShutsDownInOrder 复现生产模式的关闭卡死：上游 Start() 收到信号后调用
// 不带期限的 Server.Shutdown()，一条从未发送请求的连接（浏览器预连接、连接池预拨号）就能让它一直等下去，
// 进程管理器随后强杀，结算与 store 关闭被跳过。修复后应在几秒内走完上游清理并正常退出。
func TestSigtermWithUnusedConnectionStillShutsDownInOrder(t *testing.T) {
	skipUnlessProcessTests(t)
	p := startJevgw(t)
	conn, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// 确认服务端已经接受了这条空连接：accept 按建立顺序进行，所以一条之后才建立的新连接上的请求得到应答时，
	// 前面那条一定已经被接受。
	fresh := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	resp, err := fresh.Get(p.base + "/jev/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	exited, took := p.terminate(8 * time.Second)
	if !exited {
		t.Fatalf("jevgw still running %s after SIGTERM while one connection that never sent a request stays open", took.Round(time.Millisecond))
	}
	t.Logf("exited %s after SIGTERM (exit code %d)", took.Round(time.Millisecond), p.exitCode())
	if code := p.exitCode(); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	log := p.log()
	// 是 jevgw 主动断开了这条空连接，而不是碰巧没有连接可等。
	if !strings.Contains(log, "that never sent a request") {
		t.Fatalf("jevgw did not report closing the unused connection:\n%s", tail(log, 20))
	}
	// 上游的清理走完，说明 HTTP 服务器的关闭不是被跳过，而是真的结束了。
	if !strings.Contains(log, "cleanup completed") || strings.Contains(log, "shutdown forced") {
		t.Fatalf("want the normal shutdown path with the upstream cleanup completed:\n%s", tail(log, 20))
	}
	p.verifyLedger()
}

// TestSigtermWithStuckStreamIsBoundedAndSettlesTheLedger：一个流式请求卡在 provider 上不结束时，
// 关闭也必须有上限，并且退出前把这笔在途请求结算掉（不留冻结的预留）。
func TestSigtermWithStuckStreamIsBoundedAndSettlesTheLedger(t *testing.T) {
	skipUnlessProcessTests(t)
	p := startJevgw(t)
	reqID := p.stuckStream()

	exited, took := p.terminate(shutdownBackstop + forcedDrainLimit + 5*time.Second)
	if !exited {
		t.Fatalf("jevgw still running %s after SIGTERM while one stream is stuck on the provider", took.Round(time.Millisecond))
	}
	t.Logf("exited %s after SIGTERM (exit code %d)\n%s", took.Round(time.Millisecond), p.exitCode(), p.shutdownLog())
	// 在途的流不能被“断开未使用连接”误伤：它应当一直保持到兜底期限，然后走兜底路径（非零退出码）。
	if took < shutdownBackstop-time.Second || p.exitCode() == 0 || !strings.Contains(p.log(), "shutdown forced (the gateway is still running") {
		t.Fatalf("a stream in flight must keep its connection until the backstop: took %s, exit code %d", took.Round(time.Millisecond), p.exitCode())
	}
	if strings.Contains(p.log(), "panic:") {
		t.Fatalf("the forced path panicked:\n%s", tail(p.log(), 40))
	}
	p.requireSettled(reqID)
}

// TestSecondSignalForcesShutdownWithoutWaitingForTheBackstop：关闭被一个卡住的请求拖住时，再发一次信号
// 就不再等兜底期限，立即结算、关闭账本并以非零码退出。
func TestSecondSignalForcesShutdownWithoutWaitingForTheBackstop(t *testing.T) {
	skipUnlessProcessTests(t)
	p := startJevgw(t)
	reqID := p.stuckStream()

	http.DefaultClient.CloseIdleConnections()
	start := time.Now()
	p.sigterm()
	// 同一种信号在送达之前再发一次会被内核合并，所以等第一次已经被处理再发第二次。
	if !p.waitLog("draining, new inference requests get 503", 5*time.Second) {
		t.Fatalf("the first signal was not handled:\n%s", tail(p.log(), 20))
	}
	p.sigterm()
	if !p.waitExit(forcedDrainLimit + 5*time.Second) {
		t.Fatalf("jevgw still running %s after a second SIGTERM", time.Since(start).Round(time.Millisecond))
	}
	took := time.Since(start)
	t.Logf("exited %s after the first SIGTERM (exit code %d)\n%s", took.Round(time.Millisecond), p.exitCode(), p.shutdownLog())
	if took >= shutdownBackstop || p.exitCode() == 0 || !strings.Contains(p.log(), "shutdown forced (received terminated again)") {
		t.Fatalf("a second signal must force the shutdown at once: took %s, exit code %d", took.Round(time.Millisecond), p.exitCode())
	}
	if strings.Contains(p.log(), "panic:") {
		t.Fatalf("the forced path panicked:\n%s", tail(p.log(), 40))
	}
	p.requireSettled(reqID)
}

// TestListenFailureExitsPromptlyWithAnError：端口被占用时进程必须带着监听错误退出（非零码），
// 而不是停在等待信号上，也不能走兜底路径。
func TestListenFailureExitsPromptlyWithAnError(t *testing.T) {
	skipUnlessProcessTests(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	start := time.Now()
	p := launchJevgw(t, ln.Addr().(*net.TCPAddr).Port)
	if !p.waitExit(60 * time.Second) {
		t.Fatalf("jevgw still running %s after failing to listen", time.Since(start).Round(time.Millisecond))
	}
	t.Logf("exited %s after start (exit code %d)", time.Since(start).Round(time.Millisecond), p.exitCode())
	log := p.log()
	if p.exitCode() == 0 || !strings.Contains(log, "failed to create listener") || strings.Contains(log, "shutdown forced") {
		t.Fatalf("want a non-zero exit with the listen error: exit code %d\n%s", p.exitCode(), tail(log, 20))
	}
	p.verifyLedger()
}

// TestShutdownBudgetFitsTheKillDeadline：兜底期限加兜底结算的上限必须小于 scripts/dev/down.sh 发 SIGKILL 的期限，
// 否则兜底路径会被强杀打断。两边的数字分别写在 Go 常量和 shell 脚本里，这里把它们对上。
func TestShutdownBudgetFitsTheKillDeadline(t *testing.T) {
	script, err := os.ReadFile(filepath.Join(testutil.RepoRoot(), "scripts", "dev", "down.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`kill -TERM "\$pid"\n\s+for _ in \$\(seq 1 (\d+)\); do\n\s+kill -0 "\$pid" 2>/dev/null \|\| break\n\s+sleep ([0-9.]+)`).FindSubmatch(script)
	if m == nil {
		t.Fatal("scripts/dev/down.sh no longer has the SIGTERM wait loop this test reads; update the test together with the script")
	}
	rounds, _ := strconv.Atoi(string(m[1]))
	step, _ := strconv.ParseFloat(string(m[2]), 64)
	kill := time.Duration(float64(rounds) * step * float64(time.Second))
	const margin = 3 * time.Second // 进程启动收尾、关闭 store 与退出本身的余量
	if budget := shutdownBackstop + forcedDrainLimit + margin; budget > kill {
		t.Fatalf("shutdownBackstop + forcedDrainLimit + %s = %s exceeds the %s SIGKILL deadline in scripts/dev/down.sh", margin, budget, kill)
	}
}
