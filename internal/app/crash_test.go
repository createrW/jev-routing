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
	"strconv"
	"strings"
	"testing"
	"time"

	"jevrouting/internal/bifrostboot"
	"jevrouting/internal/controlplane"
	"jevrouting/internal/ledger"
	"jevrouting/internal/mockllm"
	"jevrouting/internal/store"
	"jevrouting/internal/testutil"
)

// TestCrashMidStreamIsRecovered 对真实 jevgw 进程验证 U17 的崩溃窗口：流式输出途中 kill -9，
// 重启后启动清扫把预留转为 usage_unknown（crash_no_evidence），宽限期后临时结算取整个预留，账本零漂移。
func TestCrashMidStreamIsRecovered(t *testing.T) {
	if testutil.RaceEnabled || testing.Short() {
		t.Skip("process-level crash test runs in the non-race, non-short pass")
	}
	root := t.TempDir()
	repo := testutil.RepoRoot()
	bin := filepath.Join(root, "jevgw")
	build := exec.Command("go", "build", "-tags", "sqlite_static", "-o", bin, "./cmd/jevgw")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build jevgw: %v\n%s", err, out)
	}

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
	cfgYAML, err := os.ReadFile(filepath.Join(repo, "config", "jev.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(cfgYAML), "grace_period: 10m", "grace_period: 1s", 1)
	cfg = strings.Replace(cfg, "sweep_interval: 1m", "sweep_interval: 1s", 1)
	if cfg == string(cfgYAML) {
		t.Fatal("could not shorten reconcile timings in the test config")
	}
	cfgPath := filepath.Join(root, "jev.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	tokens := map[string]string{}
	env := []string{"HOME=" + filepath.Join(root, "home"), "PATH=" + os.Getenv("PATH"),
		bifrostboot.EnvAdminUser + "=" + testutil.TestAdminUser, bifrostboot.EnvAdminPassword + "=" + testutil.TestAdminPassword,
		bifrostboot.EnvEncryptionKey + "=" + testutil.TestEncryptionKey}
	for _, id := range []string{"alice", "bob", "olivia"} {
		tokens[id] = "crash-token-" + id + "-0123456789abcdef0123456789"
		env = append(env, controlplane.TokenEnvName(id)+"="+tokens[id])
	}
	logPath := filepath.Join(root, "jevgw.log")
	dbPath := filepath.Join(root, "jev.db")
	start := func() *exec.Cmd {
		t.Helper()
		logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "-app-dir", filepath.Join(root, "bifrost"), "-db", dbPath, "-config", cfgPath, "-models", modelsPath,
			"-port", strconv.Itoa(port))
		cmd.Env, cmd.Stdout, cmd.Stderr = env, logFile, logFile
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		logFile.Close()
		deadline := time.Now().Add(60 * time.Second)
		for {
			if resp, err := http.Get(base + "/jev/healthz"); err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return cmd
				}
			}
			if time.Now().After(deadline) {
				data, _ := os.ReadFile(logPath)
				t.Fatalf("jevgw not healthy:\n%s", tail(string(data), 40))
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	var proc *exec.Cmd
	t.Cleanup(func() {
		if proc != nil && proc.ProcessState == nil {
			_ = proc.Process.Kill()
			_ = proc.Wait()
		}
		if t.Failed() {
			data, _ := os.ReadFile(logPath)
			t.Logf("---- jevgw log tail ----\n%s", tail(string(data), 60))
		}
	})
	api := func(who, method, path string, body any) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			data, _ := json.Marshal(body)
			rd = bytes.NewReader(data)
		}
		req, _ := http.NewRequest(method, base+"/jev/api/v1"+path, rd)
		req.Header.Set("Authorization", "Bearer "+tokens[who])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	proc = start()
	_, app := api("alice", "POST", "/applications", map[string]any{"models": []string{"mockllm/cheap-mini"}, "budget_micros": 1_000_000,
		"validity_seconds": 3600, "reason": "crash test"})
	_, approved := api("bob", "POST", "/applications/"+app["id"].(string)+"/approve", map[string]any{})
	grantID := approved["grant"].(map[string]any)["id"].(string)
	_, revealed := api("alice", "POST", "/grants/"+grantID+"/reveal", nil)
	key := revealed["key"].(string)

	body, _ := json.Marshal(map[string]any{"model": "mockllm/cheap-mini", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "[[mock:tokens=5]][[mock:hang]] 请回答"}}})
	req, _ := http.NewRequest("POST", base+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stream: %v %v", resp, err)
	}
	reqID := resp.Header.Get("x-jev-request-id")
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data: ") && strings.Contains(sc.Text(), "content") {
			break // 已经向客户端交付了内容，此时进程崩溃
		}
	}
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = proc.Wait()
	resp.Body.Close()

	proc = start()
	var trace map[string]any
	deadline := time.Now().Add(20 * time.Second)
	for {
		code, d := api("olivia", "GET", "/requests/"+reqID, nil)
		if code == 200 {
			trace = d
			if res, _ := d["reservation"].(map[string]any); res != nil && res["state"] == ledger.StateProvisional {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("crashed request %s not provisionally settled: %v", reqID, trace)
		}
		time.Sleep(200 * time.Millisecond)
	}
	res := trace["reservation"].(map[string]any)
	attempts := trace["attempts"].([]any)
	if res["settled_micros"] != res["reserve_micros"] || len(attempts) != 1 || attempts[0].(map[string]any)["usage_state"] != ledger.UsageAmbiguous {
		t.Fatalf("crash without evidence must charge the whole hold provisionally: %v", trace)
	}
	_, items := api("olivia", "GET", "/reconciliation?reservation_id="+reqID, nil)
	list := items["items"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["reason"] != "crash_no_evidence" || list[0].(map[string]any)["status"] != "open" {
		t.Fatalf("reconciliation item: %v", items)
	}
	if err := proc.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- proc.Wait() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("jevgw did not exit after SIGINT")
	}
	st, err := store.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rep, err := ledger.New(st, nil).Verify(context.Background())
	if err != nil || !rep.OK() {
		t.Fatalf("ledger drift after crash recovery: %v %v", err, rep.Drifts)
	}
}

func tail(s string, n int) string {
	lines := strings.Split(s, "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
