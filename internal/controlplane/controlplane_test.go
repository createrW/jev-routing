package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/config"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/pricing"
	"jevrouting/internal/reconcile"
	"jevrouting/internal/robot"
	"jevrouting/internal/store"
)

// memAdmin 是内存中的 Bifrost admin（控制面测试只需要签发、读取与停用）。
type memAdmin struct {
	mu  sync.Mutex
	vks map[string]*bifrostadmin.VirtualKey
	n   int
}

func (m *memAdmin) EnsureTeam(context.Context, string) (string, error) { return "team-1", nil }

func (m *memAdmin) CreateVirtualKey(_ context.Context, spec bifrostadmin.VKSpec) (bifrostadmin.VirtualKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, vk := range m.vks {
		if vk.Name == spec.Name {
			return bifrostadmin.VirtualKey{}, bifrostadmin.ErrConflict
		}
	}
	m.n++
	exp, team, dcl := spec.ExpiresAt, spec.TeamID, spec.DisableContentLogging
	vk := &bifrostadmin.VirtualKey{ID: fmt.Sprintf("vk-%d", m.n), Name: spec.Name, Value: fmt.Sprintf("sk-bf-test-%04d-0123456789", m.n),
		IsActive: spec.IsActive, ExpiresAt: &exp, TeamID: &team, ProviderConfigs: spec.ProviderConfigs, Budgets: spec.Budgets,
		DisableContentLogging: &dcl}
	m.vks[vk.ID] = vk
	return *vk, nil
}

func (m *memAdmin) FindVirtualKeyByName(_ context.Context, name string) (bifrostadmin.VirtualKey, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, vk := range m.vks {
		if vk.Name == name {
			return *vk, true, nil
		}
	}
	return bifrostadmin.VirtualKey{}, false, nil
}

func (m *memAdmin) GetVirtualKey(_ context.Context, id string) (bifrostadmin.VirtualKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if vk, ok := m.vks[id]; ok {
		return *vk, nil
	}
	return bifrostadmin.VirtualKey{}, bifrostadmin.ErrNotFound
}

func (m *memAdmin) UpdateVirtualKey(_ context.Context, existing bifrostadmin.VirtualKey, _ bifrostadmin.VKSpec) (bifrostadmin.VirtualKey, error) {
	return existing, nil
}

func (m *memAdmin) SetActive(_ context.Context, id string, active bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if vk, ok := m.vks[id]; ok {
		vk.IsActive = active
		return nil
	}
	return bifrostadmin.ErrNotFound
}

// 测试组织：平台部（infra、web 两个团队）与研究部（nlp 团队），八种角色都有人。
var teams = []store.Team{{ID: "infra", DepartmentID: "platform", Name: "基础设施组"}, {ID: "web", DepartmentID: "platform", Name: "前端组"},
	{ID: "nlp", DepartmentID: "research", Name: "自然语言组"}}

var principals = []config.Principal{
	{ID: "alice", Role: "employee", Department: "platform", Team: "infra"}, {ID: "amy", Role: "employee", Department: "platform", Team: "web"},
	{ID: "bob", Role: "dept_head", Department: "platform"}, {ID: "bea", Role: "dept_head", Department: "platform"},
	{ID: "carol", Role: "employee", Department: "research", Team: "nlp"}, {ID: "dan", Role: "dept_head", Department: "research"},
	{ID: "erin", Role: "team_lead", Department: "platform", Team: "infra"}, {ID: "hank", Role: "team_lead", Department: "research", Team: "nlp"},
	{ID: "devin", Role: "developer", Department: "platform", Team: "infra"}, {ID: "grace", Role: "executive"},
	{ID: "olivia", Role: "ai_admin"}, {ID: "frank", Role: "finance"}, {ID: "root", Role: "admin"},
}

// roleUser 是每种角色的代表人员（矩阵测试与字段过滤测试使用）。
var roleUser = map[string]string{roleEmployee: "alice", roleTeamLead: "erin", roleDeptHead: "bob", roleExecutive: "grace",
	roleAIAdmin: "olivia", roleDeveloper: "devin", roleFinance: "frank", roleAdmin: "root"}

func storePrincipals(ps []config.Principal) []store.Principal {
	var out []store.Principal
	for _, p := range ps {
		out = append(out, store.Principal{ID: p.ID, Name: p.ID, Role: string(p.Role), DepartmentID: p.Department, TeamID: p.Team})
	}
	return out
}

func token(id string) string { return "tok-" + id + "-0123456789abcdef0123456789abcdef" }

type cp struct {
	t     *testing.T
	st    *store.Store
	led   *ledger.Ledger
	admin *memAdmin
	reg   *models.Registry
	srv   *Server
	now   time.Time
}

func newCP(t *testing.T) *cp {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jev.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.SyncDirectory(ctx, []store.Department{{ID: "platform", Name: "平台"}, {ID: "research", Name: "研究"}}, teams, storePrincipals(principals)); err != nil {
		t.Fatal(err)
	}
	_, file, _, _ := runtime.Caller(0)
	reg, err := models.Load(filepath.Join(filepath.Dir(file), "..", "..", "config", "models.yaml"), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	toks, missing, err := LoadTokens(principals, func(name string) string {
		for _, p := range principals {
			if TokenEnvName(p.ID) == name {
				return token(p.ID)
			}
		}
		return ""
	})
	if err != nil || len(missing) != 0 {
		t.Fatalf("tokens: %v %v", missing, err)
	}
	admin := &memAdmin{vks: map[string]*bifrostadmin.VirtualKey{}}
	led := ledger.New(st, nil)
	pol := config.Defaults().Policy
	rec := reconcile.New(st, led, nil, nil, reconcile.Config{Grace: 0, SweepThreshold: time.Hour}, nil, nil)
	srv := New(Deps{Store: st, Ledger: led, Registry: reg, Robot: robot.New(st, admin, nil, robot.Config{}, nil), Reconciler: rec, Policy: pol, Tokens: toks})
	return &cp{t: t, st: st, led: led, admin: admin, reg: reg, srv: srv, now: time.Now()}
}

// call 以 principal 身份调用 API，返回状态码、响应体与响应头。
func (c *cp) call(who, method, path string, body any) (int, map[string]any, http.Header) {
	c.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		data, _ := json.Marshal(b)
		rd = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, APIPrefix+path, rd)
	if who != "" {
		req.Header.Set("Authorization", "Bearer "+token(who))
	}
	rec := httptest.NewRecorder()
	c.srv.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Header()
}

func errCode(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func (c *cp) apply(who string, models ...string) string {
	c.t.Helper()
	if len(models) == 0 {
		models = []string{"mockllm/cheap-mini"}
	}
	code, out, _ := c.call(who, "POST", "/applications", map[string]any{"models": models, "budget_micros": 2_000_000,
		"validity_seconds": 86400, "reason": "接入内部问答机器人"})
	if code != http.StatusCreated {
		c.t.Fatalf("apply as %s: %d %v", who, code, out)
	}
	return out["id"].(string)
}

func (c *cp) approve(who, appID string) (int, map[string]any) {
	c.t.Helper()
	code, out, _ := c.call(who, "POST", "/applications/"+appID+"/approve", map[string]any{"comment": "ok"})
	return code, out
}

func grantOf(out map[string]any) map[string]any {
	g, _ := out["grant"].(map[string]any)
	return g
}

func TestAuthentication(t *testing.T) {
	c := newCP(t)
	if code, out, h := c.call("", "GET", "/me", nil); code != 401 || errCode(out) != "unauthorized" || h.Get("WWW-Authenticate") == "" {
		t.Fatalf("missing token: %d %v", code, out)
	}
	req := httptest.NewRequest("GET", APIPrefix+"/me", nil)
	req.Header.Set("Authorization", "Bearer "+token("alice")+"x")
	rec := httptest.NewRecorder()
	c.srv.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("wrong token: %d", rec.Code)
	}
	code, out, h := c.call("alice", "GET", "/me", nil)
	if code != 200 || out["id"] != "alice" || out["department_name"] != "平台" || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("me: %d %v %v", code, out, h)
	}
	// principal 从配置中移除（inactive）后 token 失效。
	var keep []config.Principal
	for _, p := range principals {
		if p.ID != "alice" {
			keep = append(keep, p)
		}
	}
	if _, err := c.st.SyncDirectory(context.Background(), []store.Department{{ID: "platform", Name: "平台"}, {ID: "research", Name: "研究"}}, teams, storePrincipals(keep)); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := c.call("alice", "GET", "/me", nil); code != 401 {
		t.Fatalf("inactive principal: %d", code)
	}
	if code, out, _ := c.call("bob", "GET", "/nope", nil); code != 404 || errCode(out) != "not_found" {
		t.Fatalf("unknown endpoint: %d %v", code, out)
	}
}

func TestTokenLoading(t *testing.T) {
	if TokenEnvName("ops-1.x") != "JEV_TOKEN_OPS_1_X" {
		t.Fatalf("env name = %s", TokenEnvName("ops-1.x"))
	}
	ps := []config.Principal{{ID: "a"}, {ID: "b"}}
	if _, _, err := LoadTokens(ps, func(n string) string { return "short" }); err == nil {
		t.Fatal("short token must be rejected")
	}
	same := strings.Repeat("x", 40)
	if _, _, err := LoadTokens(ps, func(n string) string { return same }); err == nil {
		t.Fatal("shared token must be rejected")
	}
	toks, missing, err := LoadTokens(ps, func(n string) string {
		if n == "JEV_TOKEN_A" {
			return strings.Repeat("a", 40)
		}
		return ""
	})
	if err != nil || len(missing) != 1 || missing[0] != "b" {
		t.Fatalf("missing = %v %v", missing, err)
	}
	if id, ok := toks.Lookup(strings.Repeat("a", 40)); !ok || id != "a" {
		t.Fatal("lookup failed")
	}
	if _, ok := toks.Lookup(""); ok {
		t.Fatal("empty token must not match")
	}
}

func TestApplicationValidation(t *testing.T) {
	c := newCP(t)
	base := map[string]any{"models": []string{"mockllm/cheap-mini"}, "budget_micros": 1_000_000, "validity_seconds": 3600, "reason": "x"}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for kk, vv := range base {
			m[kk] = vv
		}
		m[k] = v
		return m
	}
	for name, body := range map[string]any{
		"unknown model":     with("models", []string{"mockllm/nope"}),
		"disabled model":    with("models", []string{"openai/gpt-4o-mini"}),
		"duplicate model":   with("models", []string{"mockllm/cheap-mini", "mockllm/cheap-mini"}),
		"no models":         with("models", []string{}),
		"zero budget":       with("budget_micros", 0),
		"budget over cap":   with("budget_micros", 50_000_001),
		"validity over cap": with("validity_seconds", 720*3600+1),
		"zero validity":     with("validity_seconds", 0),
		"bad policy":        with("budget_policy", "upgrade"),
		"empty reason":      with("reason", "   "),
		"long reason":       with("reason", strings.Repeat("长", 2001)),
		"unknown field":     with("extra", true),
	} {
		if code, out, _ := c.call("alice", "POST", "/applications", body); code != 400 || errCode(out) != "invalid_request" {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
	if code, _, _ := c.call("alice", "POST", "/applications", `{"models":["mockllm/cheap-mini"]}{}`); code != 400 {
		t.Errorf("trailing data: %d", code)
	}
	for _, who := range []string{"olivia", "frank", "root"} {
		if code, _, _ := c.call(who, "POST", "/applications", base); code != 403 {
			t.Errorf("%s must not apply: %d", who, code)
		}
	}
	code, out, _ := c.call("alice", "POST", "/applications", base)
	if code != 201 || out["status"] != "pending" || out["budget_policy"] != "downgrade" || out["department_id"] != "platform" {
		t.Fatalf("valid application: %d %v", code, out)
	}
}

func TestApprovalRolesAndIdempotency(t *testing.T) { // AE4
	c := newCP(t)
	app := c.apply("alice", "mockllm/cheap-mini", "mockllm/std-plus")
	for _, who := range []string{"alice", "amy", "carol", "olivia", "root", "frank"} {
		if code, out := c.approve(who, app); code != 403 {
			t.Errorf("%s approve: %d %v", who, code, out)
		}
	}
	if code, _ := c.approve("dan", app); code != 404 {
		t.Errorf("other-department manager must get 404 (no cross-department existence leak): %d", code)
	}
	if code, _ := c.approve("bob", "does-not-exist"); code != 404 {
		t.Errorf("missing application: %d", code)
	}
	own := c.apply("bob")
	if code, out := c.approve("bob", own); code != 403 {
		t.Errorf("self-approval: %d %v", code, out)
	}
	// 两个经理并发批准：都返回 200，且是同一个 grant；库中恰好一个 grant、一个 VK。
	var wg sync.WaitGroup
	results := make([]map[string]any, 2)
	codes := make([]int, 2)
	for i, who := range []string{"bob", "bea"} {
		wg.Add(1)
		go func(i int, who string) {
			defer wg.Done()
			codes[i], results[i] = c.approve(who, app)
		}(i, who)
	}
	wg.Wait()
	if codes[0] != 200 || codes[1] != 200 {
		t.Fatalf("concurrent approvals: %v %v", codes, results)
	}
	g0, g1 := grantOf(results[0]), grantOf(results[1])
	// 负责签发的请求返回时 grant 已 active；另一个幂等返回的请求可能读到签发进行中的 issuing。
	if g0["id"] != g1["id"] {
		t.Fatalf("grants differ: %v / %v", g0, g1)
	}
	if _, g, _ := c.call("bob", "GET", "/grants/"+g0["id"].(string), nil); g["status"] != "active" {
		t.Fatalf("grant not active after both approvals returned: %v", g)
	}
	var grants, approvals, vks int
	c.st.R.QueryRow(`SELECT count(*) FROM grants WHERE application_id = ?`, app).Scan(&grants)
	c.st.R.QueryRow(`SELECT count(*) FROM approvals WHERE application_id = ?`, app).Scan(&approvals)
	vks = len(c.admin.vks)
	if grants != 1 || approvals != 1 || vks != 1 {
		t.Fatalf("grants=%d approvals=%d vks=%d", grants, approvals, vks)
	}
	if code, out, _ := c.call("bob", "POST", "/applications/"+app+"/reject", map[string]any{"reason": "late"}); code != 409 || errCode(out) != "conflict" {
		t.Fatalf("reject after approve: %d %v", code, out)
	}
	// 拒绝：原因必填；拒绝后再批准 409；重复拒绝无副作用。
	app2 := c.apply("amy")
	if code, _, _ := c.call("bob", "POST", "/applications/"+app2+"/reject", map[string]any{}); code != 400 {
		t.Fatalf("reject without reason: %d", code)
	}
	if code, out, _ := c.call("bob", "POST", "/applications/"+app2+"/reject", map[string]any{"reason": "budget too high"}); code != 200 ||
		out["application"].(map[string]any)["status"] != "rejected" {
		t.Fatalf("reject: %d %v", code, out)
	}
	if code, _, _ := c.call("bea", "POST", "/applications/"+app2+"/reject", map[string]any{"reason": "again"}); code != 200 {
		t.Fatalf("repeated reject: %d", code)
	}
	if code, _ := c.approve("bob", app2); code != 409 {
		t.Fatalf("approve after reject: %d", code)
	}
	var audits int
	c.st.R.QueryRow(`SELECT count(*) FROM audit_log WHERE object_id IN (?, ?) AND action IN ('application.approve', 'application.reject')`, app, app2).Scan(&audits)
	if audits != 2 {
		t.Fatalf("decision audit rows = %d, want exactly 2 (repeats have no effect)", audits)
	}
}

func TestVisibilityAndPagination(t *testing.T) {
	c := newCP(t)
	var mine []string
	for i := 0; i < 5; i++ {
		mine = append(mine, c.apply("alice"))
	}
	other := c.apply("carol")
	seen := map[string]bool{}
	cursor := ""
	for pages := 0; ; pages++ {
		path := "/applications?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		code, out, _ := c.call("alice", "GET", path, nil)
		if code != 200 || pages > 5 {
			t.Fatalf("page %d: %d %v", pages, code, out)
		}
		for _, it := range out["items"].([]any) {
			id := it.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("duplicate %s across pages", id)
			}
			seen[id] = true
		}
		next, _ := out["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 5 || seen[other] {
		t.Fatalf("alice saw %d applications (other=%v)", len(seen), seen[other])
	}
	count := func(who string) int {
		code, out, _ := c.call(who, "GET", "/applications", nil)
		if code != 200 {
			return -code
		}
		return len(out["items"].([]any))
	}
	if count("bob") != 5 || count("dan") != 1 || count("olivia") != 6 || count("root") != 6 || count("frank") != -403 {
		t.Fatalf("visibility: bob=%d dan=%d olivia=%d root=%d frank=%d", count("bob"), count("dan"), count("olivia"), count("root"), count("frank"))
	}
	if code, _, _ := c.call("carol", "GET", "/applications/"+mine[0], nil); code != 404 {
		t.Fatalf("cross-department detail must be 404: %d", code)
	}
	if code, _, _ := c.call("amy", "GET", "/applications/"+mine[0], nil); code != 404 {
		t.Fatalf("another engineer's application must be 404: %d", code)
	}
	if code, _, _ := c.call("bob", "GET", "/applications?status=pending&limit=500", nil); code != 400 {
		t.Fatalf("limit over 200 must be rejected: %d", code)
	}
}

func TestRevealAndRevoke(t *testing.T) {
	c := newCP(t)
	app := c.apply("alice")
	_, out := c.approve("bob", app)
	gid := grantOf(out)["id"].(string)
	if _, ok := grantOf(out)["vk_id"]; ok {
		t.Fatal("vk_id must only be shown to ops/admin")
	}
	for _, who := range []string{"bob", "olivia", "amy"} {
		if code, _, _ := c.call(who, "POST", "/grants/"+gid+"/reveal", nil); code != 404 {
			t.Fatalf("%s reveal: %d", who, code)
		}
	}
	code, rv, h := c.call("alice", "POST", "/grants/"+gid+"/reveal", nil)
	key, _ := rv["key"].(string)
	if code != 200 || !strings.HasPrefix(key, "sk-bf-") || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("reveal: %d %v %v", code, rv, h)
	}
	if code, out, _ := c.call("alice", "POST", "/grants/"+gid+"/reveal", nil); code != 410 || errCode(out) != "already_revealed" {
		t.Fatalf("second reveal: %d %v", code, out)
	}
	_, g, _ := c.call("alice", "GET", "/grants/"+gid, nil)
	if g["reveal_state"] != "revealed" || g["key_prefix"] != key[:12] || g["budget"].(map[string]any)["remaining_micros"] != float64(2_000_000) {
		t.Fatalf("grant after reveal: %v", g)
	}
	if code, _, _ := c.call("olivia", "GET", "/grants/"+gid, nil); code != 200 {
		t.Fatalf("ops grant detail: %d", code)
	}
	if _, g, _ := c.call("olivia", "GET", "/grants/"+gid, nil); g["vk_id"] == nil {
		t.Fatal("ops should see vk_id")
	}
	for _, who := range []string{"alice", "bob", "frank"} {
		if code, _, _ := c.call(who, "POST", "/grants/"+gid+"/revoke", map[string]any{"reason": "x"}); code != 403 {
			t.Fatalf("%s revoke: %d", who, code)
		}
	}
	if code, _, _ := c.call("olivia", "POST", "/grants/"+gid+"/revoke", map[string]any{}); code != 400 {
		t.Fatalf("revoke without reason: %d", code)
	}
	code, out, _ = c.call("olivia", "POST", "/grants/"+gid+"/revoke", map[string]any{"reason": "离职"})
	if code != 200 || out["changed"] != true || grantOf(out)["status"] != "revoked" {
		t.Fatalf("revoke: %d %v", code, out)
	}
	for _, vk := range c.admin.vks {
		if vk.IsActive {
			t.Fatal("revocation must deactivate the VK")
		}
	}
	if code, out, _ := c.call("root", "POST", "/grants/"+gid+"/revoke", map[string]any{"reason": "again"}); code != 200 || out["changed"] != false {
		t.Fatalf("repeated revoke: %d %v", code, out)
	}
	if code, _, _ := c.call("olivia", "POST", "/grants/missing/revoke", map[string]any{"reason": "x"}); code != 404 {
		t.Fatalf("revoke missing grant: %d", code)
	}
	if code, _, _ := c.call("frank", "GET", "/grants", nil); code != 403 {
		t.Fatalf("finance grant list: %d", code)
	}
}

// seedRequest 经真实账本准入并结算一个请求，同时写入对应的追踪行；返回结算金额。
func (c *cp) seedRequest(grantID, principal, dept, model string, completion int64) (string, int64) {
	c.t.Helper()
	ctx := context.Background()
	m, ok := c.reg.Get(model)
	if !ok {
		c.t.Fatalf("model %s", model)
	}
	id := store.NewID()
	chain := []ledger.ChainAttempt{{Model: model, Price: m.Price, MaxOutputTokens: 256}}
	w := pricing.ReserveMicros(100, []pricing.AttemptBound{{Price: m.Price, MaxOutputTokens: 256}}, 64)
	if _, err := c.led.Admit(ctx, ledger.AdmitRequest{ReservationID: id, GrantID: grantID, DesiredTier: string(m.Tier),
		Candidates:      []ledger.Candidate{{Model: model, Tier: string(m.Tier), Chain: chain, ReserveMicros: w}},
		PromptTokensEst: 100, MaxOutputTokens: 256, TailAllowanceTokens: 64}); err != nil {
		c.t.Fatalf("admit: %v", err)
	}
	now := store.Millis(time.Now())
	// 与网关一致：追踪记录准入时人员所在团队的快照。路由细节字段用于验证按角色过滤（KTD10）。
	if _, err := c.st.W.Exec(`INSERT INTO request_traces (jev_request_id, grant_id, principal_id, team_id, department_id, received_at, endpoint, stream,
		requested_model, strategy, route_source, route_reason, desired_tier, target_model, fallbacks_json, candidates_json, jev_json,
		jev_content_sent, jev_chars_sent, routing_cost_micros, decision)
		VALUES (?, ?, ?, (SELECT team_id FROM principals WHERE id = ?), ?, ?, '/v1/chat/completions', 0,
		'auto', 'static', 'static', 'default', 'cheap', ?, '[]', '[{"model":"x"}]', '{"task_type":"simple_qa"}', 0, 0, 7, 'admitted')`,
		id, grantID, principal, principal, dept, now, model); err != nil {
		c.t.Fatal(err)
	}
	if err := c.led.RegisterAttempt(ctx, ledger.AttemptStart{ReservationID: id, AttemptNo: 0, Model: model}); err != nil {
		c.t.Fatal(err)
	}
	logID := "log-" + id
	res, err := c.led.Finalize(ctx, ledger.FinalizeRequest{ReservationID: id, Attempts: []ledger.AttemptEvidence{{AttemptNo: 0,
		UsageState: "reported", Outcome: "success", StatusCode: 200, PromptTokens: 80, CompletionTokens: completion, BifrostLogID: logID}}})
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.st.W.Exec(`UPDATE request_traces SET served_model = ?, attempts_count = 1, cost_micros = ?, settlement_state = ?,
		completed_at = ? WHERE jev_request_id = ?`, model, res.SettledMicros, res.State, now, id); err != nil {
		c.t.Fatal(err)
	}
	return id, res.SettledMicros
}

func TestTracesAndCosts(t *testing.T) {
	c := newCP(t)
	_, out := c.approve("bob", c.apply("alice", "mockllm/cheap-mini", "mockllm/std-plus"))
	ga := grantOf(out)["id"].(string)
	_, out = c.approve("dan", c.apply("carol"))
	gc := grantOf(out)["id"].(string)
	r1, cost1 := c.seedRequest(ga, "alice", "platform", "mockllm/std-plus", 500)
	_, cost2 := c.seedRequest(ga, "alice", "platform", "mockllm/cheap-mini", 50)
	r3, cost3 := c.seedRequest(gc, "carol", "research", "mockllm/cheap-mini", 20)
	if cost1 <= 0 || cost2 <= 0 || cost3 <= 0 {
		t.Fatalf("costs %d %d %d", cost1, cost2, cost3)
	}
	list := func(who, q string) (int, []any) {
		code, out, _ := c.call(who, "GET", "/requests"+q, nil)
		items, _ := out["items"].([]any)
		return code, items
	}
	if code, items := list("alice", ""); code != 200 || len(items) != 2 {
		t.Fatalf("alice requests: %d %d", code, len(items))
	}
	if _, items := list("bob", ""); len(items) != 2 {
		t.Fatalf("bob (manager) must see the department's 2 requests, got %d", len(items))
	}
	if _, items := list("olivia", ""); len(items) != 3 {
		t.Fatalf("ops must see all 3 requests, got %d", len(items))
	}
	if code, _ := list("frank", ""); code != 403 {
		t.Fatalf("finance request list: %d", code)
	}
	if _, items := list("olivia", "?request_id="+r3); len(items) != 1 || items[0].(map[string]any)["jev_request_id"] != r3 {
		t.Fatalf("filter by request id: %v", items)
	}
	if code, _, _ := c.call("carol", "GET", "/requests/"+r1, nil); code != 404 {
		t.Fatalf("cross-department trace detail must be 404: %d", code)
	}
	// 不属于部门的财务没有任何请求可见范围：直接 403（计划 003 的 U3）。
	if code, _, _ := c.call("frank", "GET", "/requests/"+r1, nil); code != 403 {
		t.Fatalf("finance trace detail: %d", code)
	}
	code, d, _ := c.call("alice", "GET", "/requests/"+r1, nil)
	attempts, _ := d["attempts"].([]any)
	if code != 200 || len(attempts) != 1 || d["reservation"].(map[string]any)["state"] != "settled" {
		t.Fatalf("trace detail: %d %v", code, d)
	}
	if _, ok := attempts[0].(map[string]any)["bifrost_log_url"]; ok {
		t.Fatal("bifrost_log_url must only be shown to ops/admin")
	}
	_, d, _ = c.call("olivia", "GET", "/requests/"+r1, nil)
	if u, _ := d["attempts"].([]any)[0].(map[string]any)["bifrost_log_url"].(string); u != "/api/logs/log-"+r1 {
		t.Fatalf("ops bifrost_log_url = %q", u)
	}

	for _, who := range []string{"alice", "bob", "olivia"} {
		if code, _, _ := c.call(who, "GET", "/costs/departments", nil); code != 403 {
			t.Fatalf("%s costs: %d", who, code)
		}
	}
	code, costs, _ := c.call("frank", "GET", "/costs/departments", nil)
	if code != 200 {
		t.Fatalf("costs: %d %v", code, costs)
	}
	byDept := map[string]map[string]any{}
	for _, it := range costs["departments"].([]any) {
		m := it.(map[string]any)
		byDept[m["department_id"].(string)] = m
	}
	if byDept["platform"]["total_micros"] != float64(cost1+cost2) || byDept["research"]["total_micros"] != float64(cost3) {
		t.Fatalf("department totals: %v", byDept)
	}
	if byDept["platform"]["requests_admitted"] != float64(2) || byDept["platform"]["in_flight_held_micros"] != float64(0) {
		t.Fatalf("platform row: %v", byDept["platform"])
	}
	var ledgerSum int64
	c.st.R.QueryRow(`SELECT coalesce(sum(settled_delta_micros), 0) FROM ledger_entries WHERE account_id LIKE 'grant:%'`).Scan(&ledgerSum)
	if costs["totals"].(map[string]any)["total_micros"] != float64(ledgerSum) {
		t.Fatalf("totals %v != ledger sum %d", costs["totals"], ledgerSum)
	}
	past := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	pastEnd := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	_, empty, _ := c.call("root", "GET", "/costs/departments?from="+past+"&to="+pastEnd, nil)
	if empty["totals"].(map[string]any)["total_micros"] != float64(0) {
		t.Fatalf("time filter: %v", empty["totals"])
	}
	if code, _, _ := c.call("root", "GET", "/costs/departments?from=yesterday", nil); code != 400 {
		t.Fatalf("bad from: %d", code)
	}
	if rep, err := c.led.Verify(context.Background()); err != nil || !rep.OK() {
		t.Fatalf("ledger drift: %v %v", err, rep.Drifts)
	}
	if ledger.GrantAccountID("x") != "grant:x" {
		t.Fatal("cost and grant queries assume grant accounts are named grant:<id>")
	}
}
