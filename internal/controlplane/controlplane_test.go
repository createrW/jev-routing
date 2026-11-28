package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/approval"
	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/config"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/pricing"
	"jevrouting/internal/reconcile"
	"jevrouting/internal/robot"
	"jevrouting/internal/store"
	"jevrouting/internal/support"
)

// memAdmin 是内存中的 Bifrost admin（控制面测试只需要签发、读取与停用）。
type memAdmin struct {
	mu  sync.Mutex
	vks map[string]*bifrostadmin.VirtualKey
	n   int
	// failCreate 为 true 时签发失败（模拟 Bifrost 不可用）。
	failCreate bool
}

func (m *memAdmin) EnsureTeam(context.Context, string) (string, error) { return "team-1", nil }

func (m *memAdmin) CreateVirtualKey(_ context.Context, spec bifrostadmin.VKSpec) (bifrostadmin.VirtualKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failCreate {
		return bifrostadmin.VirtualKey{}, errors.New("bifrost unavailable")
	}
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
	robot *robot.Robot
	appr  *approval.Engine
	srv   *Server
	now   time.Time
}

// defaultModels 是测试中默认 Key 的模型范围。
var defaultModels = []string{"mockllm/cheap-mini", "mockllm/std-plus"}

// approvalConfig 是测试用的审批策略：提额总额 ≤ $100 一级，≤ $500 两级，其余三级。
func approvalConfig(reg *models.Registry, dev bool) approval.Config {
	return approval.Config{
		QuotaLevels: func(amount int64) int {
			switch {
			case amount <= 100_000_000:
				return 1
			case amount <= 500_000_000:
				return 2
			}
			return 3
		},
		NewKeyLevels: 1, MaxPending: 5, MaxRaiseDays: 30, MaxExtraPerDayMicros: 200_000_000, MaxKeyValidityDays: 30,
		ModelEnabled: func(id string) bool { _, ok := reg.Get(id); return ok }, DevMode: dev,
	}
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
	led := ledger.New(st, nil).WithQuota(ledger.QuotaConfig{DailyBaseMicros: 25_000_000, MaxExtraPerDayMicros: 200_000_000, Location: time.UTC})
	pol := config.Defaults().Policy
	rec := reconcile.New(st, led, nil, nil, reconcile.Config{Grace: 0, SweepThreshold: time.Hour}, nil, nil)
	rb := robot.New(st, admin, nil, robot.Config{Provision: robot.ProvisionConfig{DefaultModels: defaultModels, DefaultValidity: 365 * 24 * time.Hour,
		BudgetPolicy: "downgrade"}}, nil)
	appr := approval.New(st, led, approvalConfig(reg, false))
	sup := support.NewService(st, support.NewAnswerer(support.AnswererConfig{Store: st, Ledger: led, Approvals: appr, Registry: reg}), 20, nil)
	srv := New(Deps{Store: st, Ledger: led, Registry: reg, Robot: rb, Reconciler: rec, Approvals: appr, Policy: pol, Tokens: toks, Support: sup})
	return &cp{t: t, st: st, led: led, admin: admin, reg: reg, robot: rb, appr: appr, srv: srv, now: time.Now()}
}

// defaultKey 为 who 开通并签发默认 Key（与启动时的自动开通相同），返回 grant id。
func (c *cp) defaultKey(who string) string {
	c.t.Helper()
	ctx := context.Background()
	rep, err := c.robot.ProvisionPrincipal(ctx, who)
	if err != nil {
		c.t.Fatal(err)
	}
	if len(rep.Issued) != 1 {
		var id string
		if err := c.st.R.QueryRow(`SELECT id FROM grants WHERE principal_id = ? AND kind = 'default' AND status IN ('issuing', 'active')`, who).Scan(&id); err != nil {
			c.t.Fatalf("default key for %s: %v", who, err)
		}
		return id
	}
	if err := c.robot.IssueNow(ctx, rep.Issued[0]); err != nil {
		c.t.Fatal(err)
	}
	return rep.Issued[0]
}

// raise 以 who 的身份提交提额申请，返回申请 id。
func (c *cp) raise(who string, extraUSD, days int) string {
	c.t.Helper()
	code, out, _ := c.call(who, "POST", "/approval-requests", map[string]any{"kind": "quota_increase",
		"payload": map[string]any{"extra_micros_per_day": extraUSD * 1_000_000, "days": days}, "reason": "这周要跑一批评测"})
	if code != http.StatusCreated {
		c.t.Fatalf("raise as %s: %d %v", who, code, out)
	}
	return out["id"].(string)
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

// 生效时撞上每日增加额合计上限：接口返回 409 quota_extra_limit，申请仍可驳回（评审 #5）。
func TestApplyTimeExtraLimitIsAConflict(t *testing.T) {
	c := newCP(t)
	first := c.raise("alice", 150, 1)
	second := c.raise("alice", 60, 1)
	for step, who := range []string{"erin", "bob"} {
		if code, out, _ := c.call(who, "POST", "/approval-requests/"+first+"/approve", map[string]any{"step": step}); code != 200 {
			t.Fatalf("%s approving the first raise: %d %v", who, code, out)
		}
	}
	code, out, _ := c.call("erin", "POST", "/approval-requests/"+second+"/approve", map[string]any{"step": 0})
	if code != 409 || errCode(out) != "quota_extra_limit" {
		t.Fatalf("approving the second raise: %d %v", code, out)
	}
	if code, out, _ := c.call("erin", "POST", "/approval-requests/"+second+"/reject", map[string]any{"step": 0, "reason": "当天的提额已到上限"}); code != 200 || out["status"] != "rejected" {
		t.Fatalf("rejecting the second raise: %d %v", code, out)
	}
}

func TestApprovalRequestValidation(t *testing.T) {
	c := newCP(t)
	raise := func(extra any, days any) map[string]any {
		return map[string]any{"kind": "quota_increase", "payload": map[string]any{"extra_micros_per_day": extra, "days": days}, "reason": "评测"}
	}
	for name, body := range map[string]any{
		"zero days":      raise(1_000_000, 0),
		"too many days":  raise(1_000_000, 32),
		"negative extra": raise(-1, 1),
		"extra over max": raise(200_000_001, 1),
		"unknown kind":   map[string]any{"kind": "salary", "payload": map[string]any{}, "reason": "x"},
		"empty reason":   map[string]any{"kind": "quota_increase", "payload": map[string]any{"extra_micros_per_day": 1, "days": 1}, "reason": "  "},
		"long reason":    map[string]any{"kind": "quota_increase", "payload": map[string]any{"extra_micros_per_day": 1, "days": 1}, "reason": strings.Repeat("长", 2001)},
		"unknown field":  map[string]any{"kind": "quota_increase", "payload": map[string]any{"extra_micros_per_day": 1, "days": 1, "bonus": 1}, "reason": "x"},
		"unknown model": map[string]any{"kind": "new_key", "payload": map[string]any{"models": []string{"mockllm/nope"}, "validity_days": 1,
			"purpose": "p"}, "reason": "x"},
		"disabled model": map[string]any{"kind": "new_key", "payload": map[string]any{"models": []string{"openai/gpt-4o-mini"}, "validity_days": 1,
			"purpose": "p"}, "reason": "x"},
	} {
		if code, out, _ := c.call("alice", "POST", "/approval-requests", body); code != 400 || errCode(out) != "invalid_request" {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
	if code, _, _ := c.call("alice", "POST", "/approval-requests", `{"kind":"quota_increase"}{}`); code != 400 {
		t.Errorf("trailing data: %d", code)
	}
	// 企业管理层被路由层拒绝；不属于部门的财务、AI 管理员、平台管理员不是 AI 用户。
	if code, out, _ := c.call("grace", "POST", "/approval-requests", raise(1, 1)); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("executive submitting: %d %v", code, out)
	}
	for _, who := range []string{"olivia", "frank", "root"} {
		if code, out, _ := c.call(who, "POST", "/approval-requests", raise(1, 1)); code != 403 || errCode(out) != "not_ai_user" {
			t.Errorf("%s submitting: %d %v", who, code, out)
		}
	}
	code, out, _ := c.call("alice", "POST", "/approval-requests", raise(20_000_000, 3))
	if code != 201 || out["status"] != "pending" || out["amount_micros"] != float64(60_000_000) || out["total_steps"] != float64(1) ||
		out["team_name"] != "基础设施组" || out["can_cancel"] != true {
		t.Fatalf("valid request: %d %v", code, out)
	}
	for i := 0; i < 4; i++ {
		c.raise("alice", 1, 1)
	}
	if code, out, _ := c.call("alice", "POST", "/approval-requests", raise(1, 1)); code != 429 || errCode(out) != "too_many_pending" {
		t.Fatalf("sixth pending request: %d %v", code, out)
	}
}

// 分级审批经由接口：角色与范围、自批、并发决定、驳回原因、生效、新 Key 与撤回（AE2–AE5）。
func TestApprovalDecisionsThroughTheAPI(t *testing.T) {
	c := newCP(t)
	id := c.raise("alice", 20, 3) // $60 → 一级，erin
	for _, who := range []string{"alice", "amy", "olivia", "root", "frank", "devin"} {
		if code, out, _ := c.call(who, "POST", "/approval-requests/"+id+"/approve", map[string]any{}); code != 403 || errCode(out) != "forbidden" {
			t.Errorf("%s approve: %d %v", who, code, out)
		}
	}
	if code, _, _ := c.call("hank", "POST", "/approval-requests/"+id+"/approve", map[string]any{}); code != 404 {
		t.Errorf("another team's lead must get 404: %d", code)
	}
	if code, _, _ := c.call("dan", "GET", "/approval-requests/"+id, nil); code != 404 {
		t.Errorf("another department's head must not see the request: %d", code)
	}
	if code, _, _ := c.call("erin", "POST", "/approval-requests/does-not-exist/approve", map[string]any{}); code != 404 {
		t.Errorf("missing request: %d", code)
	}
	code, pending, _ := c.call("erin", "GET", "/approval-requests?view=pending", nil)
	items, _ := pending["items"].([]any)
	if code != 200 || len(items) != 1 {
		t.Fatalf("erin's queue: %d %v", code, pending)
	}
	first := items[0].(map[string]any)
	if first["can_decide"] != true || first["requester_usage"] == nil || first["requester_name"] != "alice" {
		t.Fatalf("queue item = %v", first)
	}
	// 并发通过：只生效一次。
	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _, _ = c.call("erin", "POST", "/approval-requests/"+id+"/approve", map[string]any{"comment": "同意"})
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, code := range codes {
		switch code {
		case 200:
			ok++
		case 409:
		default:
			t.Fatalf("concurrent approvals: %v", codes)
		}
	}
	if ok != 1 {
		t.Fatalf("concurrent approvals: %v, want exactly one 200", codes)
	}
	_, q, _ := c.call("alice", "GET", "/me/quota", nil)
	if lim := q["quota"].(map[string]any)["limit_micros"]; lim != float64(45_000_000) {
		t.Fatalf("today's limit after approval = %v", lim)
	}
	// 团队负责人自己的申请交给部门负责人（AE4）；不能自批。
	own := c.raise("erin", 10, 1)
	if code, out, _ := c.call("erin", "POST", "/approval-requests/"+own+"/approve", map[string]any{}); code != 403 || errCode(out) != "self_decision" {
		t.Fatalf("self approval: %d %v", code, out)
	}
	// 两级（$300）：一级通过后到部门负责人；驳回必须写原因（AE3）。
	two := c.raise("alice", 50, 6)
	if code, out, _ := c.call("bob", "POST", "/approval-requests/"+two+"/approve", map[string]any{}); code != 409 || errCode(out) != "not_your_turn" {
		t.Fatalf("bob before erin: %d %v", code, out)
	}
	if code, _, _ := c.call("erin", "POST", "/approval-requests/"+two+"/approve", map[string]any{"step": 0}); code != 200 {
		t.Fatalf("first level: %d", code)
	}
	if code, out, _ := c.call("bob", "POST", "/approval-requests/"+two+"/reject", map[string]any{}); code != 400 || errCode(out) != "invalid_request" {
		t.Fatalf("reject without a reason: %d %v", code, out)
	}
	code, out, _ := c.call("bob", "POST", "/approval-requests/"+two+"/reject", map[string]any{"reason": "本月部门预算紧张", "step": 1})
	if code != 200 || out["status"] != "rejected" {
		t.Fatalf("reject: %d %v", code, out)
	}
	_, mine, _ := c.call("alice", "GET", "/approval-requests?view=mine", nil)
	if n := len(mine["items"].([]any)); n != 2 {
		t.Fatalf("alice's requests = %d", n)
	}
	_, detail, _ := c.call("alice", "GET", "/approval-requests/"+two, nil)
	steps := detail["steps"].([]any)
	if len(steps) != 2 || steps[1].(map[string]any)["comment"] != "本月部门预算紧张" || detail["requester_usage"] != nil {
		t.Fatalf("detail for the requester = %v", detail)
	}
	if _, hist, _ := c.call("bob", "GET", "/approval-requests?view=history", nil); len(hist["items"].([]any)) != 1 {
		t.Fatalf("bob's history = %v", hist)
	}
	if code, _, _ := c.call("alice", "GET", "/approval-requests?view=pending", nil); code != 403 {
		t.Fatalf("an employee's pending view: %d", code)
	}
	// 新 Key 申请：通过后立即签发（引用这个申请）。
	code, nk, _ := c.call("alice", "POST", "/approval-requests", map[string]any{"kind": "new_key",
		"payload": map[string]any{"models": []string{"mockllm/cheap-mini"}, "validity_days": 7, "purpose": "接入问答机器人"}, "reason": "新项目"})
	if code != 201 {
		t.Fatalf("new key request: %d %v", code, nk)
	}
	code, done, _ := c.call("erin", "POST", "/approval-requests/"+nk["id"].(string)+"/approve", map[string]any{})
	if code != 200 || done["status"] != "approved" {
		t.Fatalf("approve new key: %d %v", code, done)
	}
	var status, kind string
	c.st.R.QueryRow(`SELECT status, kind FROM grants WHERE approval_request_id = ?`, nk["id"]).Scan(&status, &kind)
	if status != "active" || kind != "applied" {
		t.Fatalf("new key grant: %s %s", status, kind)
	}
	// 撤回：只能撤回自己审批中的申请。
	cancelID := c.raise("alice", 5, 1)
	if code, _, _ := c.call("amy", "POST", "/approval-requests/"+cancelID+"/cancel", nil); code != 404 {
		t.Fatalf("someone else cancelling: %d", code)
	}
	if code, out, _ := c.call("alice", "POST", "/approval-requests/"+cancelID+"/cancel", nil); code != 200 || out["status"] != "cancelled" {
		t.Fatalf("cancel: %d %v", code, out)
	}
	if code, _, _ := c.call("alice", "POST", "/approval-requests/"+cancelID+"/cancel", nil); code != 409 {
		t.Fatalf("second cancel: %d", code)
	}
}

// 查看 Key 的错误映射（评审 #6）：Bifrost 读不到 → 502，Key 已撤销 → 409，限频 → 429 且 Retry-After 为不小于 1 的整秒数。
func TestRevealErrorMapping(t *testing.T) {
	c := newCP(t)
	gid := c.defaultKey("alice")
	var vkID string
	c.admin.mu.Lock()
	for id, vk := range c.admin.vks {
		if vk.Name == robot.VKName(gid) {
			vkID = id
		}
	}
	saved := c.admin.vks[vkID]
	delete(c.admin.vks, vkID)
	c.admin.mu.Unlock()
	if code, out, _ := c.call("alice", "POST", "/grants/"+gid+"/reveal", nil); code != 502 || errCode(out) != "bifrost_unavailable" || out["key"] != nil {
		t.Fatalf("reveal while Bifrost cannot return the key: %d %v", code, out)
	}
	c.admin.mu.Lock()
	c.admin.vks[vkID] = saved
	c.admin.mu.Unlock()
	code, out, _ := c.call("olivia", "POST", "/grants/"+gid+"/revoke", map[string]any{"reason": "测试"})
	replacement, _ := out["replacement"].([]any)
	if code != 200 || len(replacement) != 1 {
		t.Fatalf("revoke: %d %v", code, out)
	}
	if code, out, _ := c.call("alice", "POST", "/grants/"+gid+"/reveal", nil); code != 409 || errCode(out) != "grant_not_active" {
		t.Fatalf("reveal of a revoked key: %d %v", code, out)
	}
	next, _ := replacement[0].(string)
	limited := false
	for i := 0; i < 12 && !limited; i++ {
		code, out, h := c.call("alice", "POST", "/grants/"+next+"/reveal", nil)
		switch code {
		case 200:
		case 429:
			secs, err := strconv.Atoi(h.Get("Retry-After"))
			if errCode(out) != "rate_limited" || err != nil || secs < 1 || out["key"] != nil {
				t.Fatalf("rate-limited reveal: %v Retry-After=%q", out, h.Get("Retry-After"))
			}
			limited = true
		default:
			t.Fatalf("reveal %d of the replacement key: %d %v", i, code, out)
		}
	}
	if !limited {
		t.Fatal("reveals were never rate limited")
	}
}

func TestRetryAfterSecondsRoundsUp(t *testing.T) {
	for d, want := range map[time.Duration]int{0: 1, 300 * time.Millisecond: 1, time.Second: 1, 1500 * time.Millisecond: 2, 6 * time.Second: 6} {
		if got := retryAfterSeconds(d); got != want {
			t.Errorf("retryAfterSeconds(%v) = %d, want %d", d, got, want)
		}
	}
}

func TestRevealAndRevoke(t *testing.T) {
	c := newCP(t)
	gid := c.defaultKey("alice")
	if _, g, _ := c.call("alice", "GET", "/grants/"+gid, nil); g["vk_id"] != nil || g["kind"] != "default" {
		t.Fatalf("the owner's view of a default key = %v (vk_id is only for AI admins, developers and admins)", g)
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
	// 查看可以重复，每次都拿到同一个 Key（计划 003 的 KTD6）。
	if code, out, _ := c.call("alice", "POST", "/grants/"+gid+"/reveal", nil); code != 200 || out["key"] != key {
		t.Fatalf("second reveal: %d %v", code, out)
	}
	_, g, _ := c.call("alice", "GET", "/grants/"+gid, nil)
	if g["key_prefix"] != key[:12] || g["budget"].(map[string]any)["limit_micros"] != nil {
		t.Fatalf("grant after reveal (default keys have no account limit): %v", g)
	}
	_, keys, _ := c.call("alice", "GET", "/me/keys", nil)
	k := keys["items"].([]any)[0].(map[string]any)
	if k["id"] != gid || k["reveals"].(map[string]any)["count_7d"] != float64(2) || k["reveals"].(map[string]any)["last_revealed_at"] == nil {
		t.Fatalf("my keys = %v", keys)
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
	code, out, _ := c.call("olivia", "POST", "/grants/"+gid+"/revoke", map[string]any{"reason": "Key 泄漏"})
	if code != 200 || out["changed"] != true || grantOf(out)["status"] != "revoked" {
		t.Fatalf("revoke: %d %v", code, out)
	}
	// 撤销默认 Key（没有停用这个人）：立即换发一个新的默认 Key（AE7）。
	replacement, _ := out["replacement"].([]any)
	if len(replacement) != 1 {
		t.Fatalf("revoking a default key must issue a replacement: %v", out)
	}
	for _, vk := range c.admin.vks {
		if vk.Name == robot.VKName(gid) && vk.IsActive {
			t.Fatal("revocation must deactivate the VK")
		}
	}
	if code, out, _ := c.call("root", "POST", "/grants/"+gid+"/revoke", map[string]any{"reason": "again"}); code != 200 || out["changed"] != false {
		t.Fatalf("repeated revoke: %d %v", code, out)
	}
	if code, _, _ := c.call("olivia", "POST", "/grants/missing/revoke", map[string]any{"reason": "x"}); code != 404 {
		t.Fatalf("revoke missing grant: %d", code)
	}
	if code, _, _ := c.call("frank", "GET", "/grants/"+gid, nil); code != 404 {
		t.Fatalf("finance grant detail: %d", code)
	}
	// 旧接口已删除。
	if code, _, _ := c.call("alice", "GET", "/applications", nil); code != 404 {
		t.Fatalf("legacy applications endpoint: %d", code)
	}
	if code, _, _ := c.call("olivia", "GET", "/grants", nil); code != 405 && code != 404 {
		t.Fatalf("legacy grant list: %d", code)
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
	ga := c.defaultKey("alice")
	gc := c.defaultKey("carol")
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
