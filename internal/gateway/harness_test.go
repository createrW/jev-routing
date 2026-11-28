package gateway_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/bifrostboot"
	"jevrouting/internal/config"
	"jevrouting/internal/gateway"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/router"
	"jevrouting/internal/store"
	"jevrouting/internal/testutil"
)

// countingClassifier 统计 Jev 被调用的次数。
type countingClassifier struct {
	inner jev.Classifier
	calls atomic.Int64
}

func (c *countingClassifier) Classify(ctx context.Context, in jev.Input) (*jev.Result, error) {
	c.calls.Add(1)
	return c.inner.Classify(ctx, in)
}

type harnessOpts struct {
	strategy        router.Strategy
	devMode         bool
	capacity        int
	providerTimeout time.Duration
	extraPlugins    []bifrostboot.Plugin
}

type harness struct {
	t      *testing.T
	ctx    context.Context
	st     *store.Store
	led    *ledger.Ledger
	jev    *countingClassifier
	plugin *gateway.Plugin
	stack  *testutil.Stack
	seq    int
}

func newHarness(t *testing.T, o harnessOpts) *harness {
	t.Helper()
	if testutil.RaceEnabled {
		t.Skip("embedded Bifrost has known upstream data races; integration tests run in the non-race pass")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jev.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.SyncDirectory(ctx, []store.Department{{ID: "platform"}}, nil, []store.Principal{
		{ID: "alice", Role: "employee", DepartmentID: "platform"}, {ID: "bob", Role: "dept_head", DepartmentID: "platform"}}); err != nil {
		t.Fatal(err)
	}
	reg, err := models.Load(filepath.Join(testutil.RepoRoot(), "config", "models.yaml"), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cls := &countingClassifier{inner: jev.NewMock(cfg.Jev.MaxStateChars)}
	rt := router.New(cls, config.Router{StaticDefaultTier: "cheap", StaticRules: []config.StaticRule{
		{Name: "tools", HasTools: ptrBool(true), Tier: "std"},
		{Name: "long_prompt", MinPromptTokens: 6000, Tier: "strong"},
	}}, cfg.Jev)
	if o.strategy == "" {
		o.strategy = router.StrategyStatic
	}
	led := ledger.New(st, nil)
	p := gateway.New(gateway.Deps{
		Store: st, Ledger: led, Registry: reg, Router: rt,
		Policy:          policy.Settings{MaxFallbacks: 2, DefaultMaxOutputTokens: 1024, TailAllowanceTokens: 512},
		DefaultStrategy: o.strategy, DevMode: o.devMode, ManagerCapacity: o.capacity,
	})
	plugins := append([]bifrostboot.Plugin{{Plugin: p, Placement: schemas.PluginPlacementPreBuiltin, Order: 0}}, o.extraPlugins...)
	stack := testutil.StartStack(t, testutil.StackOptions{Plugins: plugins, ProviderRequestTimeout: o.providerTimeout})
	return &harness{t: t, ctx: ctx, st: st, led: led, jev: cls, plugin: p, stack: stack}
}

func ptrBool(b bool) *bool { return &b }

type grantSpec struct {
	models   []string // 完整 id，如 mockllm/cheap-mini
	limit    int64
	policy   string
	expires  time.Duration
	status   string
	override bool
}

// grant 模拟机器人签发：在 Bifrost 中创建 VK，再写入 grant、Key 哈希与预算账户。返回 grant id 与 Key 明文。
func (h *harness) grant(s grantSpec) (string, string) {
	h.t.Helper()
	h.seq++
	if s.policy == "" {
		s.policy = "downgrade"
	}
	if s.expires == 0 {
		s.expires = 24 * time.Hour
	}
	if s.status == "" {
		s.status = "active"
	}
	var names []string
	for _, m := range s.models {
		names = append(names, strings.TrimPrefix(m, "mockllm/"))
	}
	gid := store.NewID()
	vk := h.stack.CreateVK("jev-grant-"+gid, names)
	sum := sha256.Sum256([]byte(vk.Value))
	modelsJSON, _ := json.Marshal(s.models)
	now := time.Now()
	appID := "app-" + gid
	exec := func(q string, args ...any) {
		h.t.Helper()
		if _, err := h.st.W.Exec(q, args...); err != nil {
			h.t.Fatalf("%s: %v", q, err)
		}
	}
	override := 0
	if s.override {
		override = 1
	}
	exec(`INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
		VALUES (?, 'alice', 'platform', ?, ?, 86400, ?, 'test', 'approved', ?, ?)`, appID, string(modelsJSON), max(s.limit, 1), s.policy, store.Millis(now), store.Millis(now))
	exec(`INSERT INTO grants (id, application_id, principal_id, department_id, models_json, budget_policy, allow_strategy_override, status, expires_at,
		vk_name, vk_id, key_prefix, key_sha256, created_at, updated_at) VALUES (?, ?, 'alice', 'platform', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		gid, appID, string(modelsJSON), s.policy, override, s.status, store.Millis(now.Add(s.expires)), "jev-grant-"+gid, vk.ID, vk.Value[:10],
		hex.EncodeToString(sum[:]), store.Millis(now), store.Millis(now))
	exec(`INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at) VALUES (?, 'grant', ?, ?, ?, ?)`,
		ledger.GrantAccountID(gid), gid, s.limit, store.Millis(now), store.Millis(now))
	return gid, vk.Value
}

func (h *harness) chat(key string, body []byte, headers map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	all := map[string]string{"Authorization": "Bearer " + key}
	for k, v := range headers {
		all[k] = v
	}
	return h.stack.Do(http.MethodPost, "/v1/chat/completions", body, all)
}

func (h *harness) count(q string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.st.R.QueryRow(q, args...).Scan(&n); err != nil {
		h.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (h *harness) reservationState(id string) string {
	h.t.Helper()
	var s string
	if err := h.st.R.QueryRow(`SELECT state FROM reservations WHERE id = ?`, id).Scan(&s); err != nil {
		h.t.Fatalf("reservation %s: %v", id, err)
	}
	return s
}

// waitFinal 等待 reservation 离开 held（结算可能由流式定时器异步完成）。
func (h *harness) waitFinal(id string) string {
	h.t.Helper()
	var state string
	testutil.Eventually(h.t, 10*time.Second, "reservation "+id+" finalized", func() bool {
		state = h.reservationState(id)
		return state != ledger.StateHeld
	})
	return state
}

func (h *harness) verifyLedger() {
	h.t.Helper()
	rep, err := h.led.Verify(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	if !rep.OK() {
		h.t.Fatalf("ledger drift: %v", rep.Drifts)
	}
}

func (h *harness) balance(gid string) ledger.AccountBalance {
	h.t.Helper()
	b, err := h.led.Balance(h.ctx, ledger.GrantAccountID(gid))
	if err != nil {
		h.t.Fatal(err)
	}
	return b
}

type traceRow struct {
	Decision, RouteSource, RouteReason, Target, Served, Settlement, RejectCode, CandidatesJSON, JevJSON, BifrostRequestID string
	Attempts                                                                                                              int
	Cost, Reserve                                                                                                         int64
}

func (h *harness) trace(id string) traceRow {
	h.t.Helper()
	var r traceRow
	err := h.st.R.QueryRow(`SELECT decision, coalesce(route_source, ''), coalesce(route_reason, ''), coalesce(target_model, ''),
		coalesce(served_model, ''), coalesce(settlement_state, ''), coalesce(reject_code, ''), coalesce(candidates_json, ''), coalesce(jev_json, ''),
		coalesce(bifrost_request_id, ''), coalesce(attempts_count, 0), coalesce(cost_micros, 0), coalesce(reserve_micros, 0)
		FROM request_traces WHERE jev_request_id = ?`, id).Scan(&r.Decision, &r.RouteSource, &r.RouteReason, &r.Target, &r.Served, &r.Settlement,
		&r.RejectCode, &r.CandidatesJSON, &r.JevJSON, &r.BifrostRequestID, &r.Attempts, &r.Cost, &r.Reserve)
	if err != nil {
		h.t.Fatalf("trace %s: %v", id, err)
	}
	return r
}

func errorCode(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error.Code
}
