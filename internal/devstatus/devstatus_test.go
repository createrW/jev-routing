package devstatus

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jevrouting/internal/gateway"
	"jevrouting/internal/jev"
	"jevrouting/internal/reconcile"
	"jevrouting/internal/robot"
	"jevrouting/internal/store"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newOverview(t *testing.T, evalPath string) (*Overview, *clock) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "data", "jev.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	o := New(Sources{
		Version: "test", StartedAt: c.t.Add(-time.Hour), Listen: "127.0.0.1:8080", Loopback: true,
		Providers: map[string]string{"mockllm": "http://127.0.0.1:18080"}, JevMode: "mock", JevBaseHost: "in-process mock",
		JevGuard:    func() jev.GuardSnapshot { return jev.GuardSnapshot{State: "closed", MaxConcurrency: 32} },
		InFlight:    func(int) gateway.InFlightStats { return gateway.InFlightStats{Capacity: 10000} },
		PerKeyLimit: 16,
		Robot: func(context.Context) (robot.Status, error) {
			return robot.Status{Running: true, Pending: map[string]int{}}, nil
		},
		Reconciler: func() reconcile.LastRun { return reconcile.LastRun{} },
		Store:      st, Settings: map[string]any{"timezone": "Asia/Shanghai"},
		Security:       Security{ListenLoopback: true, TokensLoaded: 3, AdminCredentialConfigured: true},
		EvalReportPath: evalPath, WorkDir: dir, Now: c.now,
	})
	return o, c
}

func TestOverviewHasEverySectionAndCaches(t *testing.T) {
	o, c := newOverview(t, filepath.Join(t.TempDir(), "missing.json"))
	got, err := o.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := got.(map[string]any)
	for _, k := range []string{"generated_at", "server", "services", "concurrency", "database", "traffic", "jobs", "settings", "security", "evals"} {
		if _, ok := m[k]; !ok {
			t.Errorf("section %s missing", k)
		}
	}
	db := m["database"].(map[string]any)
	if db["path"] != filepath.Join("data", "jev.db") {
		t.Errorf("database path = %v, want a relative path", db["path"])
	}
	evals := m["evals"].(map[string]any)
	if evals["routing"].(map[string]any)["status"] != "not_run" || evals["routing"].(map[string]any)["disclaimer"] == "" {
		t.Errorf("routing eval = %v", evals["routing"])
	}
	if evals["support_intents"].(map[string]any)["status"] != "not_run" {
		t.Errorf("support intents eval = %v", evals["support_intents"])
	}
	if jobs := m["jobs"].(map[string]any); jobs["reconciler"].(map[string]any)["status"] != "not_run" {
		t.Errorf("reconciler = %v", jobs["reconciler"])
	}
	// 5 秒内的重复请求命中缓存。
	for i := 0; i < 3; i++ {
		o.Overview(context.Background())
	}
	if o.Collects() != 1 {
		t.Fatalf("collects = %d within the cache window, want 1", o.Collects())
	}
	c.t = c.t.Add(6 * time.Second)
	o.Overview(context.Background())
	if o.Collects() != 2 {
		t.Fatalf("collects = %d after the cache expired, want 2", o.Collects())
	}
}

func TestOverviewReadsTheEvalReportAndRegisteredSections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.json")
	rep := `{"disclaimer":"mock provider 结果，只证明工程行为，不代表回答质量。","generated_at":"2026-11-27T10:00:00Z","dataset_size":40,
		"strategies":[{"strategy":"jev","total":40,"admitted":39,"rejected":1,"violations":0},{"strategy":"static","total":40,"violations":2}],
		"invalid":["jev：1 个请求没有拿到请求 ID（传输失败等）"]}`
	if err := os.WriteFile(path, []byte(rep), 0o644); err != nil {
		t.Fatal(err)
	}
	o, _ := newOverview(t, path)
	o.Register("support_intents", func() any { return map[string]any{"status": "ok", "accuracy": 0.95} })
	got, err := o.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	evals := got.(map[string]any)["evals"].(map[string]any)
	routing := evals["routing"].(map[string]any)
	if inv, _ := routing["invalid"].([]string); routing["status"] != "ok" || routing["dataset_size"] != 40 || routing["violations"] != 2 ||
		routing["generated_at"] != "2026-11-27T10:00:00Z" || len(inv) != 1 || inv[0] != "jev：1 个请求没有拿到请求 ID（传输失败等）" {
		t.Fatalf("routing eval = %v", routing)
	}
	if evals["support_intents"].(map[string]any)["accuracy"] != 0.95 {
		t.Fatalf("support intents = %v", evals["support_intents"])
	}
	// 损坏的报告不让看板失败。
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	o2, _ := newOverview(t, path)
	got, _ = o2.Overview(context.Background())
	if s := got.(map[string]any)["evals"].(map[string]any)["routing"].(map[string]any)["status"]; s != "unreadable" {
		t.Fatalf("corrupt report status = %v", s)
	}
}

// 看板只报告“是否已配置”：即使数据来源里出现凭据样的字符串，序列化结果也只有布尔值与计数。
func TestOverviewNeverCarriesCredentials(t *testing.T) {
	o, _ := newOverview(t, "")
	got, err := o.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(got)
	for _, k := range []string{"password", "secret", "token\":\"", "sk-bf-"} {
		if strings.Contains(strings.ToLower(string(data)), k) {
			t.Errorf("overview contains %q: %s", k, data)
		}
	}
}
