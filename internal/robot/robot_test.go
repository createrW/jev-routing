package robot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/store"
)

// fakeAdmin 是内存中的 Bifrost admin。
type fakeAdmin struct {
	mu          sync.Mutex
	vks         map[string]*bifrostadmin.VirtualKey
	nextID      int
	createErr   int  // 接下来这么多次创建返回网络错误（不创建）
	lostCreate  bool // 下一次创建在 Bifrost 中成功但响应丢失
	ignorePuts  bool // 更新被忽略（无法修正配置）
	getErr      error
	onCreate    func()
	createCalls int
}

func newFakeAdmin() *fakeAdmin { return &fakeAdmin{vks: map[string]*bifrostadmin.VirtualKey{}} }

func (f *fakeAdmin) EnsureTeam(context.Context, string) (string, error) { return "team-platform", nil }

func (f *fakeAdmin) CreateVirtualKey(_ context.Context, spec bifrostadmin.VKSpec) (bifrostadmin.VirtualKey, error) {
	if f.onCreate != nil {
		f.onCreate()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if f.createErr > 0 {
		f.createErr--
		return bifrostadmin.VirtualKey{}, errors.New("connection refused")
	}
	for _, vk := range f.vks {
		if vk.Name == spec.Name {
			return bifrostadmin.VirtualKey{}, bifrostadmin.ErrConflict
		}
	}
	f.nextID++
	vk := f.fromSpec(fmt.Sprintf("vk-%d", f.nextID), fmt.Sprintf("sk-bf-%08d-secret", f.nextID), spec)
	f.vks[vk.ID] = vk
	if f.lostCreate {
		f.lostCreate = false
		return bifrostadmin.VirtualKey{}, errors.New("connection reset after write")
	}
	return *vk, nil
}

func (f *fakeAdmin) fromSpec(id, value string, spec bifrostadmin.VKSpec) *bifrostadmin.VirtualKey {
	exp, team := spec.ExpiresAt, spec.TeamID
	dcl := spec.DisableContentLogging
	return &bifrostadmin.VirtualKey{ID: id, Name: spec.Name, Value: value, IsActive: spec.IsActive, ExpiresAt: &exp, TeamID: &team,
		ProviderConfigs: spec.ProviderConfigs, Budgets: spec.Budgets, Metadata: spec.Metadata, DisableContentLogging: &dcl}
}

func (f *fakeAdmin) FindVirtualKeyByName(_ context.Context, name string) (bifrostadmin.VirtualKey, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, vk := range f.vks {
		if vk.Name == name {
			return *vk, true, nil
		}
	}
	return bifrostadmin.VirtualKey{}, false, nil
}

func (f *fakeAdmin) GetVirtualKey(_ context.Context, id string) (bifrostadmin.VirtualKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return bifrostadmin.VirtualKey{}, f.getErr
	}
	vk, ok := f.vks[id]
	if !ok {
		return bifrostadmin.VirtualKey{}, bifrostadmin.ErrNotFound
	}
	return *vk, nil
}

func (f *fakeAdmin) UpdateVirtualKey(_ context.Context, existing bifrostadmin.VirtualKey, spec bifrostadmin.VKSpec) (bifrostadmin.VirtualKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vk, ok := f.vks[existing.ID]
	if !ok {
		return bifrostadmin.VirtualKey{}, bifrostadmin.ErrNotFound
	}
	if !f.ignorePuts {
		*vk = *f.fromSpec(existing.ID, vk.Value, spec)
	}
	return *vk, nil
}

func (f *fakeAdmin) SetActive(_ context.Context, id string, active bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	vk, ok := f.vks[id]
	if !ok {
		return bifrostadmin.ErrNotFound
	}
	vk.IsActive = active
	return nil
}

func (f *fakeAdmin) byName(name string) []*bifrostadmin.VirtualKey {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*bifrostadmin.VirtualKey
	for _, vk := range f.vks {
		if vk.Name == name {
			out = append(out, vk)
		}
	}
	return out
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type env struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	admin *fakeAdmin
	clock *clock
	r     *Robot
}

func newEnv(t *testing.T) *env {
	t.Helper()
	c := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jev.db"), store.Options{Now: c.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.SyncDirectory(context.Background(), []store.Department{{ID: "platform"}}, nil, []store.Principal{
		{ID: "alice", Role: "employee", DepartmentID: "platform"}, {ID: "olivia", Role: "ai_admin"}}); err != nil {
		t.Fatal(err)
	}
	a := newFakeAdmin()
	return &env{t: t, ctx: context.Background(), st: st, admin: a, clock: c, r: New(st, a, c.Now, Config{}, nil)}
}

// approve 写入申请并在审批事务中创建 grant 与 outbox（与控制面的审批路径一致）。
func (e *env) approve(limit int64) string {
	e.t.Helper()
	gid := store.NewID()
	app := "app-" + gid
	err := e.st.WriteTx(e.ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
			VALUES (?, 'alice', 'platform', '["mockllm/cheap-mini","mockllm/std-plus"]', ?, 86400, 'downgrade', 'test', 'approved', 0, 0)`, app, limit); err != nil {
			return err
		}
		return EnqueueIssue(e.ctx, tx, NewGrant{ID: gid, Kind: KindApplied, ApplicationID: app, PrincipalID: "alice", DepartmentID: "platform",
			Models: []string{"mockllm/cheap-mini", "mockllm/std-plus"}, BudgetPolicy: "downgrade",
			ExpiresAt: e.clock.Now().Add(24 * time.Hour), LimitMicros: &limit}, e.clock.Now())
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return gid
}

func (e *env) grant(id string) store.GrantInfo {
	e.t.Helper()
	g, err := e.st.GrantByID(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return g
}

func (e *env) auditActions(grantID string) []string {
	e.t.Helper()
	rows, err := store.ListAudit(e.ctx, e.st.R, "grant", grantID, 100)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.Action+"/"+r.Result)
	}
	return out
}

func TestIssueCreatesVKWithGrantConfiguration(t *testing.T) {
	e := newEnv(t)
	gid := e.approve(2_000_000)
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatal(err)
	}
	g := e.grant(gid)
	vks := e.admin.byName(VKName(gid))
	if g.Status != "active" || len(vks) != 1 || g.VKID != vks[0].ID {
		t.Fatalf("grant %+v, vks %+v", g, vks)
	}
	vk := vks[0]
	sum := sha256.Sum256([]byte(vk.Value))
	var hash string
	e.st.R.QueryRow(`SELECT key_sha256 FROM grants WHERE id = ?`, gid).Scan(&hash)
	if hash != hex.EncodeToString(sum[:]) || !strings.HasPrefix(vk.Value, g.KeyPrefix) {
		t.Fatalf("hash/prefix not recorded correctly")
	}
	if len(vk.ProviderConfigs) != 1 || vk.ProviderConfigs[0].Provider != "mockllm" || strings.Join(vk.ProviderConfigs[0].AllowedModels, ",") != "cheap-mini,std-plus" {
		t.Fatalf("allowed models = %+v", vk.ProviderConfigs)
	}
	if !vk.ExpiresAt.Equal(g.ExpiresAt.Truncate(time.Second)) || *vk.TeamID != "team-platform" || !*vk.DisableContentLogging {
		t.Fatalf("vk = %+v", vk)
	}
	if len(vk.Budgets) != 1 || vk.Budgets[0].MaxLimit != 5.0 || vk.Budgets[0].ResetDuration != "1Y" {
		t.Fatalf("breaker budget = %+v, want 2*$2 + $1 = $5 with 1Y reset", vk.Budgets)
	}
	if vk.Metadata["jev.grant_id"] != gid || vk.Metadata["jev.department"] != "platform" {
		t.Fatalf("metadata = %v", vk.Metadata)
	}
	var status string
	e.st.R.QueryRow(`SELECT status FROM outbox WHERE grant_id = ? AND kind = 'issue_vk'`, gid).Scan(&status)
	if status != "done" {
		t.Fatalf("outbox status = %s", status)
	}
}

func TestConcurrentIssuanceProducesOneVK(t *testing.T) { // AE4（机器人层）
	e := newEnv(t)
	gid := e.approve(1_000_000)
	// 两个不共享锁的机器人实例并发签发：一个创建，另一个遇到 409 后采用同一个 VK。
	r2 := New(e.st, e.admin, e.clock.Now, Config{}, nil)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rb := e.r
			if i%2 == 1 {
				rb = r2
			}
			errs[i] = rb.issue(e.ctx, gid)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("issue: %v", err)
		}
	}
	vks := e.admin.byName(VKName(gid))
	g := e.grant(gid)
	if len(vks) != 1 || g.Status != "active" || g.VKID != vks[0].ID || !vks[0].IsActive {
		t.Fatalf("vks %+v grant %+v: exactly one active VK must back the grant", vks, g)
	}
}

func TestRetryAfterLostCreateAdoptsExistingVK(t *testing.T) {
	e := newEnv(t)
	gid := e.approve(1_000_000)
	e.admin.lostCreate = true
	if err := e.r.IssueNow(e.ctx, gid); err == nil {
		t.Fatal("first attempt should fail (response lost after Bifrost created the VK)")
	}
	if g := e.grant(gid); g.Status != "issuing" {
		t.Fatalf("grant must stay issuing: %s", g.Status)
	}
	e.clock.Add(time.Minute)
	if _, err := e.r.ProcessOutbox(e.ctx); err != nil {
		t.Fatal(err)
	}
	vks := e.admin.byName(VKName(gid))
	if g := e.grant(gid); len(vks) != 1 || g.Status != "active" || g.VKID != vks[0].ID {
		t.Fatalf("retry must adopt the VK created by the lost call: vks %+v grant %+v", vks, g)
	}
	acts := strings.Join(e.auditActions(gid), " ")
	if !strings.Contains(acts, "robot.issue.activated/ok") {
		t.Fatalf("audit = %s", acts)
	}
}

func TestMismatchedExistingVKIsNotAdopted(t *testing.T) {
	e := newEnv(t)
	gid := e.approve(1_000_000)
	exp := e.clock.Now().Add(time.Hour)
	e.admin.vks["vk-foreign"] = &bifrostadmin.VirtualKey{ID: "vk-foreign", Name: VKName(gid), Value: "sk-bf-foreign", IsActive: true, ExpiresAt: &exp,
		ProviderConfigs: []bifrostadmin.ProviderConfig{{Provider: "mockllm", AllowedModels: []string{"strong-pro"}}}}
	e.admin.ignorePuts = true
	err := e.r.IssueNow(e.ctx, gid)
	if !errors.Is(err, ErrAdoptionRefused) {
		t.Fatalf("err = %v, want ErrAdoptionRefused", err)
	}
	if g := e.grant(gid); g.Status != "issuing" || g.VKID != "" {
		t.Fatalf("grant must not adopt a mismatched VK: %+v", g)
	}
	if acts := strings.Join(e.auditActions(gid), " "); !strings.Contains(acts, "robot.issue.adoption_refused/failed") {
		t.Fatalf("audit = %s", acts)
	}
	// 能够修正时采用：
	e.admin.ignorePuts = false
	e.clock.Add(time.Hour)
	if _, err := e.r.ProcessOutbox(e.ctx); err != nil {
		t.Fatal(err)
	}
	if g := e.grant(gid); g.Status != "active" || g.VKID != "vk-foreign" {
		t.Fatalf("corrected VK should be adopted: %+v", g)
	}
}

func TestBifrostDownBacksOffThenIssues(t *testing.T) {
	e := newEnv(t)
	gid := e.approve(1_000_000)
	e.admin.createErr = 3
	for i := 0; i < 3; i++ {
		e.r.ProcessOutbox(e.ctx)
		var attempts int
		var next int64
		e.st.R.QueryRow(`SELECT attempts, next_attempt_at FROM outbox WHERE grant_id = ?`, gid).Scan(&attempts, &next)
		if attempts != i+1 || next <= store.Millis(e.clock.Now()) {
			t.Fatalf("attempt %d: attempts=%d next=%d now=%d (must back off)", i, attempts, next, store.Millis(e.clock.Now()))
		}
		if n, _ := e.r.ProcessOutbox(e.ctx); n != 0 {
			t.Fatal("task must not run again before its backoff expires")
		}
		e.clock.Add(time.Hour)
	}
	if g := e.grant(gid); g.Status != "issuing" {
		t.Fatalf("grant must stay issuing while Bifrost is down: %s", g.Status)
	}
	e.r.ProcessOutbox(e.ctx)
	if g := e.grant(gid); g.Status != "active" {
		t.Fatalf("grant should be issued once Bifrost recovers: %s", g.Status)
	}
}

func TestRevocationIsImmediateAndOutboxDeactivatesVK(t *testing.T) {
	e := newEnv(t)
	gid := e.approve(1_000_000)
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatal(err)
	}
	changed, err := e.r.RequestRevocation(e.ctx, gid, Actor{Kind: store.ActorPrincipal, ID: "olivia"}, "leaked")
	if err != nil || !changed {
		t.Fatalf("revoke: %v %v", changed, err)
	}
	if g := e.grant(gid); g.Status != "revoked" {
		t.Fatalf("revocation must be immediate: %s", g.Status)
	}
	// 模拟撤销提交后、停用 VK 之前进程崩溃：VK 仍为 active，outbox 待处理。
	if vk := e.admin.byName(VKName(gid))[0]; !vk.IsActive {
		t.Fatal("VK deactivation should be pending in the outbox")
	}
	e.r.ProcessOutbox(e.ctx)
	if vk := e.admin.byName(VKName(gid))[0]; vk.IsActive {
		t.Fatal("outbox must deactivate the VK after a restart")
	}
	if again, err := e.r.RequestRevocation(e.ctx, gid, Actor{Kind: store.ActorPrincipal, ID: "olivia"}, "again"); err != nil || again {
		t.Fatalf("second revocation must be a no-op: %v %v", again, err)
	}
	acts := strings.Join(e.auditActions(gid), " ")
	if !strings.Contains(acts, "grant.revoke/ok") || !strings.Contains(acts, "robot.revoke.vk_deactivated/ok") {
		t.Fatalf("audit = %s", acts)
	}
}

func TestRevokedWhileIssuingDeactivatesCreatedVK(t *testing.T) {
	e := newEnv(t)
	gid := e.approve(1_000_000)
	e.admin.onCreate = func() {
		e.admin.onCreate = nil
		if _, err := e.r.RequestRevocation(e.ctx, gid, Actor{Kind: store.ActorPrincipal, ID: "olivia"}, "changed mind"); err != nil {
			t.Errorf("revoke during issue: %v", err)
		}
	}
	if err := e.r.issue(e.ctx, gid); err != nil {
		t.Fatal(err)
	}
	g := e.grant(gid)
	vks := e.admin.byName(VKName(gid))
	if g.Status != "revoked" || len(vks) != 1 || vks[0].IsActive {
		t.Fatalf("conditional activation must fail and the created VK must be deactivated: grant %+v vks %+v", g, vks)
	}
}

// 查看 Key（计划 003 的 KTD6）：只有所有者能看、次数不限、每次审计、按人限频、Bifrost 不可读时失败并审计。
func TestRevealIsRepeatableForTheOwnerOnly(t *testing.T) {
	e := newEnv(t)
	gid := e.approve(1_000_000)
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatal(err)
	}
	// 其他人（包括 AI 管理员）看不到别人的 Key，也看不出它是否存在。
	if _, err := e.r.Reveal(e.ctx, gid, "olivia"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("non-owner reveal: %v", err)
	}
	e.admin.getErr = errors.New("bifrost down")
	if _, err := e.r.Reveal(e.ctx, gid, "alice"); err == nil {
		t.Fatal("reveal must fail while Bifrost is unreadable")
	}
	e.admin.getErr = nil
	first, err := e.r.Reveal(e.ctx, gid, "alice")
	if err != nil || !strings.HasPrefix(first, "sk-bf-") {
		t.Fatalf("first reveal = %q %v", first, err)
	}
	// 并发与重复查看都拿到同一个明文。
	var wg sync.WaitGroup
	results := make([]error, 5)
	values := make([]string, 5)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			values[i], results[i] = e.r.Reveal(e.ctx, gid, "alice")
		}(i)
	}
	wg.Wait()
	for i, err := range results {
		if err != nil || values[i] != first {
			t.Fatalf("concurrent reveal %d = %q %v", i, values[i], err)
		}
	}
	var leaks int
	e.st.R.QueryRow(`SELECT count(*) FROM audit_log WHERE coalesce(details_json, '') LIKE '%sk-bf-%' OR coalesce(reason, '') LIKE '%sk-bf-%'`).Scan(&leaks)
	if leaks != 0 {
		t.Fatalf("audit contains key material")
	}
	acts := e.auditActions(gid)
	ok := 0
	for _, a := range acts {
		if a == "grant.reveal/ok" {
			ok++
		}
	}
	if ok != 6 || !strings.Contains(strings.Join(acts, " "), "grant.reveal/failed") {
		t.Fatalf("audit = %v, want 6 successful reveals and one failure", acts)
	}
	hist, err := e.r.RevealHistories(e.ctx, []string{gid})
	if err != nil || hist[gid].Count7d != 6 || hist[gid].LastRevealedAt == nil {
		t.Fatalf("reveal history = %+v err %v", hist, err)
	}
	// 每人每分钟最多 10 次（失败的那一次也计数）：第 9 次之后被限频，带等待时间，并写 denied 审计。
	var limited *RevealLimitedError
	for i := 0; i < 5 && limited == nil; i++ {
		_, err = e.r.Reveal(e.ctx, gid, "alice")
		errors.As(err, &limited)
	}
	if limited == nil || limited.RetryAfter < time.Second {
		t.Fatalf("expected the reveal rate limit, last err = %v", err)
	}
	// 继续被限频的请求不再逐条写审计：一分钟内只留一条 denied（评审 #9）。
	for i := 0; i < 5; i++ {
		if _, err := e.r.Reveal(e.ctx, gid, "alice"); !errors.As(err, &limited) {
			t.Fatalf("reveal %d inside the limited window: %v", i, err)
		}
	}
	denied := 0
	for _, a := range e.auditActions(gid) {
		if a == "grant.reveal/"+store.AuditDenied {
			denied++
		}
	}
	if denied != 1 {
		t.Fatalf("rate-limited reveals audited %d times, want once per minute", denied)
	}
	e.clock.Add(time.Minute)
	if _, err := e.r.Reveal(e.ctx, gid, "alice"); err != nil {
		t.Fatalf("reveal after the window: %v", err)
	}
	// grant 非 active 或所有者已离开组织时拒绝。
	g2 := e.approve(1_000_000)
	if _, err := e.r.Reveal(e.ctx, g2, "alice"); !errors.Is(err, ErrGrantNotActive) {
		t.Fatalf("reveal of an issuing grant: %v", err)
	}
	e.r.IssueNow(e.ctx, g2)
	e.st.SyncDirectory(e.ctx, []store.Department{{ID: "platform"}}, nil, []store.Principal{{ID: "olivia", Role: "ai_admin"}})
	if _, err := e.r.Reveal(e.ctx, g2, "alice"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("reveal by an owner who left: %v", err)
	}
}

func TestExpiryAndDriftSweeps(t *testing.T) {
	e := newEnv(t)
	gid := e.approve(1_000_000)
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatal(err)
	}
	if n, err := e.r.ExpireGrants(e.ctx); err != nil || n != 0 {
		t.Fatalf("nothing expires yet: %d %v", n, err)
	}
	e.clock.Add(25 * time.Hour)
	if n, err := e.r.ExpireGrants(e.ctx); err != nil || n != 1 {
		t.Fatalf("expire: %d %v", n, err)
	}
	if g := e.grant(gid); g.Status != "expired" {
		t.Fatalf("status = %s", g.Status)
	}
	if n, _ := e.r.ExpireGrants(e.ctx); n != 0 {
		t.Fatal("repeated expiry sweep must be a no-op")
	}
	e.r.ProcessOutbox(e.ctx)
	vk := e.admin.byName(VKName(gid))[0]
	if vk.IsActive {
		t.Fatal("the expired grant's VK must be deactivated through the outbox")
	}
	// 有人在 Bifrost 控制台把 VK 改回 active：漂移清扫再次停用。
	e.admin.SetActive(e.ctx, vk.ID, true)
	rep, err := e.r.DriftSweep(e.ctx)
	if err != nil || rep.Deactivated != 1 || e.admin.byName(VKName(gid))[0].IsActive {
		t.Fatalf("drift sweep: %+v %v", rep, err)
	}
	// active grant 的 VK 在 Bifrost 中被删除：告警并审计一次，不自动重建。
	g2 := e.approve(1_000_000)
	if err := e.r.IssueNow(e.ctx, g2); err != nil {
		t.Fatal(err)
	}
	e.admin.mu.Lock()
	delete(e.admin.vks, e.grant(g2).VKID)
	e.admin.mu.Unlock()
	for i := 0; i < 2; i++ {
		if rep, err := e.r.DriftSweep(e.ctx); err != nil || rep.MissingVK != 1 {
			t.Fatalf("missing VK: %+v %v", rep, err)
		}
	}
	acts := strings.Join(e.auditActions(g2), " ")
	if strings.Count(acts, "robot.drift.vk_missing/failed") != 1 {
		t.Fatalf("missing VK must be audited exactly once: %s", acts)
	}
	if acts := strings.Join(e.auditActions(gid), " "); !strings.Contains(acts, "robot.expire/ok") || !strings.Contains(acts, "robot.drift.vk_deactivated/ok") {
		t.Fatalf("audit = %s", acts)
	}
}

// 漂移清扫必须覆盖超过一页的全部 grant。
func TestDriftSweepCoversAllPages(t *testing.T) {
	old := driftPageSize
	driftPageSize = 2
	t.Cleanup(func() { driftPageSize = old })
	e := newEnv(t)
	var gids []string
	for i := 0; i < 5; i++ {
		gid := e.approve(1_000_000)
		if err := e.r.IssueNow(e.ctx, gid); err != nil {
			t.Fatal(err)
		}
		gids = append(gids, gid)
	}
	e.admin.mu.Lock()
	for _, gid := range gids {
		delete(e.admin.vks, e.grant(gid).VKID)
	}
	e.admin.mu.Unlock()
	if rep, err := e.r.DriftSweep(e.ctx); err != nil || rep.MissingVK != 5 {
		t.Fatalf("drift sweep must visit every grant: %+v %v", rep, err)
	}
}

// 写审计失败时 Reveal 必须 fail-closed，绝不返回明文 Key。
func TestRevealFailsClosedWhenAuditFails(t *testing.T) {
	e := newEnv(t)
	gid := e.approve(1_000_000)
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatal(err)
	}
	// 用触发器阻断 grant.reveal 的 ok 审计写入，模拟审计失败。
	if _, err := e.st.W.Exec(`CREATE TRIGGER deny_reveal_ok BEFORE INSERT ON audit_log
		WHEN NEW.action = 'grant.reveal' AND NEW.result = 'ok'
		BEGIN SELECT RAISE(ABORT, 'audit disk full'); END;`); err != nil {
		t.Fatal(err)
	}
	val, err := e.r.Reveal(e.ctx, gid, "alice")
	if err == nil || val != "" {
		t.Fatalf("reveal must fail closed without returning key when audit fails: val=%q err=%v", val, err)
	}
}
