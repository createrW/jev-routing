package robot

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/store"
)

var defaultModels = []string{"mockllm/cheap-mini", "mockllm/std-plus"}

// orgEnv 是带三个 AI 用户（alice、bob 在平台部，carol 在研究部）与一个 AI 管理员的机器人环境，开启默认 Key 开通。
func orgEnv(t *testing.T) *env {
	t.Helper()
	c := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jev.db"), store.Options{Now: c.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{t: t, ctx: context.Background(), st: st, admin: newFakeAdmin(), clock: c}
	e.sync(orgPeople...)
	e.r = New(st, e.admin, c.Now, Config{Provision: ProvisionConfig{DefaultModels: defaultModels, DefaultValidity: 365 * 24 * time.Hour,
		BudgetPolicy: "downgrade"}, DailyBreakerMicros: 676_000_000}, nil)
	return e
}

var orgPeople = []store.Principal{
	{ID: "alice", Role: "employee", DepartmentID: "platform"},
	{ID: "bob", Role: "dept_head", DepartmentID: "platform"},
	{ID: "carol", Role: "employee", DepartmentID: "research"},
	{ID: "olivia", Role: "ai_admin"},
}

func (e *env) sync(people ...store.Principal) {
	e.t.Helper()
	if _, err := e.st.SyncDirectory(e.ctx, []store.Department{{ID: "platform"}, {ID: "research"}}, nil, people); err != nil {
		e.t.Fatal(err)
	}
}

// liveDefault 返回某人存活（签发中或有效）的默认 Key；没有时返回空。
func (e *env) liveDefault(principal string) store.GrantInfo {
	e.t.Helper()
	var id string
	err := e.st.R.QueryRow(`SELECT id FROM grants WHERE principal_id = ? AND kind = 'default' AND status IN ('issuing', 'active')`, principal).Scan(&id)
	if err != nil {
		return store.GrantInfo{}
	}
	return e.grant(id)
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.st.R.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) provision() ProvisionReport {
	e.t.Helper()
	rep, err := e.r.Provision(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return rep
}

func TestProvisionIssuesOneDefaultKeyPerAIUser(t *testing.T) {
	e := orgEnv(t)
	rep := e.provision()
	if len(rep.Issued) != 3 || len(rep.Revoked) != 0 {
		t.Fatalf("first provision = %+v, want 3 issued", rep)
	}
	if e.liveDefault("olivia").ID != "" {
		t.Fatal("a principal without a department must not get a key")
	}
	if _, err := e.r.ProcessOutbox(e.ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"alice", "bob", "carol"} {
		g := e.liveDefault(p)
		if g.Status != "active" || g.Kind != KindDefault || g.VKID == "" || strings.Join(g.Models, ",") != strings.Join(defaultModels, ",") {
			t.Fatalf("%s default key = %+v", p, g)
		}
		// 不设上限的授权账户：每日额度是唯一的封顶手段。
		if n := e.count(`SELECT count(*) FROM budget_accounts WHERE id = ? AND limit_micros IS NULL`, "grant:"+g.ID); n != 1 {
			t.Fatalf("%s default key account must be unlimited", p)
		}
		// VK 熔断按天重置。
		vk := e.admin.byName(VKName(g.ID))[0]
		if len(vk.Budgets) != 1 || vk.Budgets[0].ResetDuration != "1d" || vk.Budgets[0].MaxLimit != 676 {
			t.Fatalf("%s VK budget = %+v", p, vk.Budgets)
		}
	}
	if acts := e.count(`SELECT count(*) FROM audit_log WHERE action = 'provision.default_key' AND actor_kind = 'system' AND actor_id = 'provisioner'`); acts != 3 {
		t.Fatalf("provision audits = %d", acts)
	}
	if rep := e.provision(); len(rep.Issued)+len(rep.Revoked) != 0 {
		t.Fatalf("a second provision must be a no-op: %+v", rep)
	}
	if e.r.locks.size() != 0 {
		t.Fatalf("per-grant locks leaked: %d", e.r.locks.size())
	}
}

func TestConcurrentProvisionersIssueOneKey(t *testing.T) {
	e := orgEnv(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.r.Provision(e.ctx); err != nil {
				t.Errorf("provision: %v", err)
			}
		}()
	}
	wg.Wait()
	for _, p := range []string{"alice", "bob", "carol"} {
		if n := e.count(`SELECT count(*) FROM grants WHERE principal_id = ? AND kind = 'default'`, p); n != 1 {
			t.Fatalf("%s has %d default keys after concurrent provisioning", p, n)
		}
	}
}

// AE6：人员从配置中移除后，回收撤销他名下全部 Key 并写审计；之后不再为他签发。
func TestRemovedPrincipalLosesAllKeys(t *testing.T) {
	e := orgEnv(t)
	e.provision()
	applied := e.approve(1_000_000) // alice 另有一个申请所得的 Key
	e.r.ProcessOutbox(e.ctx)
	e.sync(orgPeople[1:]...) // alice 离开
	rep := e.provision()
	if len(rep.Revoked) != 2 || len(rep.Issued) != 0 {
		t.Fatalf("provision after removal = %+v, want both of alice's keys revoked", rep)
	}
	if g := e.grant(applied); g.Status != "revoked" {
		t.Fatalf("applied key = %+v", g)
	}
	var by, reason string
	e.st.R.QueryRow(`SELECT revoked_by_kind || ':' || revoked_by_id, revoke_reason FROM grants WHERE id = ?`, applied).Scan(&by, &reason)
	if by != "system:directory" || reason != "removed from the organisation" {
		t.Fatalf("revocation = %s %q", by, reason)
	}
	e.r.ProcessOutbox(e.ctx)
	for _, vk := range e.admin.byName(VKName(applied)) {
		if vk.IsActive {
			t.Fatal("the VK of a revoked key must be deactivated")
		}
	}
	if rep := e.provision(); len(rep.Issued) != 0 || e.liveDefault("alice").ID != "" {
		t.Fatalf("a removed principal must not get a new key: %+v", rep)
	}
}

// AE7：停用后不换发；重新开通后签发新的默认 Key；只撤销默认 Key（未停用）时下一轮开通换发。
func TestSuspendReprovisionAndRotate(t *testing.T) {
	e := orgEnv(t)
	e.provision()
	e.r.ProcessOutbox(e.ctx)
	first := e.liveDefault("alice")
	admin := Actor{Kind: store.ActorPrincipal, ID: "olivia"}

	res, err := e.r.Suspend(e.ctx, "alice", admin, "离职交接")
	if err != nil || !res.Changed || len(res.Revoked) != 1 || res.Revoked[0] != first.ID {
		t.Fatalf("suspend = %+v err %v", res, err)
	}
	if again, err := e.r.Suspend(e.ctx, "alice", admin, "again"); err != nil || again.Changed {
		t.Fatalf("second suspend = %+v err %v, want a no-op", again, err)
	}
	if rep := e.provision(); len(rep.Issued) != 0 || e.liveDefault("alice").ID != "" {
		t.Fatalf("a suspended principal must not get a key: %+v", rep)
	}
	p, _ := e.st.GetPrincipal(e.ctx, "alice")
	if !p.AISuspended {
		t.Fatal("alice must be suspended")
	}
	// 目录同步不会解除停用。
	e.sync(orgPeople...)
	if p, _ := e.st.GetPrincipal(e.ctx, "alice"); !p.AISuspended {
		t.Fatal("directory sync must keep the suspension")
	}

	issued, err := e.r.Reprovision(e.ctx, "alice", admin, "交接完成")
	if err != nil || len(issued) != 1 {
		t.Fatalf("reprovision = %v err %v", issued, err)
	}
	second := e.grant(issued[0])
	if second.Kind != KindDefault || second.Status != "issuing" {
		t.Fatalf("new default key = %+v", second)
	}
	var rotated string
	e.st.R.QueryRow(`SELECT coalesce(rotated_from, '') FROM grants WHERE id = ?`, second.ID).Scan(&rotated)
	if rotated != first.ID {
		t.Fatalf("rotated_from = %q, want %s", rotated, first.ID)
	}
	if _, err := e.r.Reprovision(e.ctx, "olivia", admin, "x"); err != ErrNotAIUser {
		t.Fatalf("reprovision of a non-AI user: %v", err)
	}
	if err := e.r.IssueNow(e.ctx, second.ID); err != nil {
		t.Fatal(err)
	}

	// 只撤销默认 Key：下一轮开通换发。
	if changed, err := e.r.RequestRevocation(e.ctx, second.ID, admin, "Key 泄漏"); err != nil || !changed {
		t.Fatalf("revoke: %v %v", changed, err)
	}
	if rep, err := e.r.ProvisionPrincipal(e.ctx, "alice"); err != nil || len(rep.Issued) != 1 {
		t.Fatalf("provision after revoking the default key = %+v err %v", rep, err)
	}
	for _, a := range []string{"principal.suspend", "principal.reprovision"} {
		if n := e.count(`SELECT count(*) FROM audit_log WHERE action = ? AND object_id = 'alice' AND actor_id = 'olivia'`, a); n != 1 {
			t.Fatalf("%s audits = %d", a, n)
		}
	}
}

// 默认 Key 到期后被标为过期，下一轮开通换发新 Key；换部门的人按新部门重新开通。
func TestExpiredOrMovedKeysAreReplaced(t *testing.T) {
	e := orgEnv(t)
	e.provision()
	e.r.ProcessOutbox(e.ctx)
	old := e.liveDefault("carol")
	e.clock.Add(366 * 24 * time.Hour)
	if n, err := e.r.ExpireGrants(e.ctx); err != nil || n != 3 {
		t.Fatalf("expired %d (%v), want 3", n, err)
	}
	if rep := e.provision(); len(rep.Issued) != 3 {
		t.Fatalf("provision after expiry = %+v", rep)
	}
	if fresh := e.liveDefault("carol"); fresh.ID == "" || fresh.ID == old.ID {
		t.Fatalf("carol's replacement = %+v", fresh)
	}
	// carol 换到平台部：研究部的 Key 被回收，按平台部重新开通。
	moved := append([]store.Principal(nil), orgPeople...)
	moved[2].DepartmentID = "platform"
	e.sync(moved...)
	rep := e.provision()
	if len(rep.Revoked) != 1 || len(rep.Issued) != 1 {
		t.Fatalf("provision after the move = %+v", rep)
	}
	if g := e.liveDefault("carol"); g.DepartmentID != "platform" {
		t.Fatalf("carol's key after the move = %+v", g)
	}
}

// 仍在组织中、但不再属于任何部门的人：默认 Key 被回收，原因写明失去部门，之后不再为其签发（评审 #8）。
func TestPrincipalWithoutDepartmentLosesTheDefaultKey(t *testing.T) {
	e := orgEnv(t)
	e.provision()
	e.r.ProcessOutbox(e.ctx)
	old := e.liveDefault("carol")
	if old.ID == "" {
		t.Fatal("carol should have a default key before losing the department")
	}
	people := append([]store.Principal(nil), orgPeople...)
	people[2].DepartmentID = ""
	e.sync(people...)
	rep := e.provision()
	if len(rep.Revoked) != 1 || len(rep.Issued) != 0 {
		t.Fatalf("provision after carol lost the department = %+v", rep)
	}
	var by, reason string
	e.st.R.QueryRow(`SELECT revoked_by_kind || ':' || revoked_by_id, revoke_reason FROM grants WHERE id = ?`, old.ID).Scan(&by, &reason)
	if g := e.grant(old.ID); g.Status != "revoked" || by != "system:directory" || reason != "no longer a member of a department" {
		t.Fatalf("carol's old key = %+v, revoked by %s %q", g, by, reason)
	}
	if rep := e.provision(); len(rep.Issued) != 0 || e.liveDefault("carol").ID != "" {
		t.Fatalf("a principal without a department must not get a new default key: %+v", rep)
	}
}

// outbox：后台循环与 RevokeNow 同时处理同一个撤销任务时，“VK 已停用”的审计只有一条；认领过期的任务可以被接管。
func TestOutboxClaimPreventsDoubleProcessing(t *testing.T) {
	e := orgEnv(t)
	gid := e.approve(1_000_000)
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatal(err)
	}
	if changed, err := e.r.RequestRevocation(e.ctx, gid, Actor{Kind: store.ActorPrincipal, ID: "olivia"}, "test"); err != nil || !changed {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); e.r.ProcessOutbox(e.ctx) }()
		go func() { defer wg.Done(); e.r.RevokeNow(e.ctx, gid) }()
	}
	wg.Wait()
	if n := e.count(`SELECT count(*) FROM audit_log WHERE object_id = ? AND action = 'robot.revoke.vk_deactivated'`, gid); n != 1 {
		t.Fatalf("vk_deactivated audits = %d, want 1", n)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE grant_id = ? AND kind = 'revoke_vk' AND status = 'done' AND claim_token IS NULL`, gid); n != 1 {
		t.Fatal("the revoke task must be done and released")
	}

	// 一个被（崩溃的进程）认领后没有完成的任务：租约内不被处理，过期后被接管。
	g2 := e.approve(1_000_000)
	now := store.Millis(e.clock.Now())
	if _, err := e.st.W.Exec(`UPDATE outbox SET claim_token = 'dead', claimed_at = ? WHERE grant_id = ? AND kind = 'issue_vk'`, now, g2); err != nil {
		t.Fatal(err)
	}
	if done, _ := e.r.ProcessOutbox(e.ctx); done != 0 || e.grant(g2).Status != "issuing" {
		t.Fatal("a task within its lease must not be taken over")
	}
	e.clock.Add(3 * time.Minute)
	if done, err := e.r.ProcessOutbox(e.ctx); err != nil || done != 1 || e.grant(g2).Status != "active" {
		t.Fatalf("an expired claim must be taken over: done %d err %v status %s", done, err, e.grant(g2).Status)
	}
}

// 同一轮清扫（到期 → 处理队列 → 漂移）中正常到期的 Key 只产生到期与停用审计，不产生漂移审计。
func TestNormalExpiryIsNotReportedAsDrift(t *testing.T) {
	e := orgEnv(t)
	gid := e.approve(1_000_000)
	if err := e.r.IssueNow(e.ctx, gid); err != nil {
		t.Fatal(err)
	}
	e.clock.Add(25 * time.Hour)
	if _, err := e.r.ExpireGrants(e.ctx); err != nil {
		t.Fatal(err)
	}
	// 漂移清扫先于队列运行时也不应误报：仍有待处理撤销任务的 Key 被跳过。
	if rep, err := e.r.DriftSweep(e.ctx); err != nil || rep.Deactivated != 0 {
		t.Fatalf("drift sweep before the queue = %+v err %v", rep, err)
	}
	if _, err := e.r.ProcessOutbox(e.ctx); err != nil {
		t.Fatal(err)
	}
	if rep, err := e.r.DriftSweep(e.ctx); err != nil || rep.Deactivated != 0 {
		t.Fatalf("drift sweep after the queue = %+v err %v", rep, err)
	}
	acts := strings.Join(e.auditActions(gid), " ")
	if !strings.Contains(acts, "robot.expire/ok") || !strings.Contains(acts, "robot.revoke.vk_deactivated/ok") || strings.Contains(acts, "robot.drift") {
		t.Fatalf("audit = %s", acts)
	}
}

// 到期前没签发成功的 Key：标为过期、排入停用任务，按名称停用之前可能已创建的 VK。
func TestKeyExpiringBeforeIssueDeactivatesALostVK(t *testing.T) {
	e := orgEnv(t)
	gid := e.approve(1_000_000)
	e.admin.lostCreate = true // 第一次签发在 Bifrost 成功但响应丢失
	if err := e.r.IssueNow(e.ctx, gid); err == nil {
		t.Fatal("the first issue must fail")
	}
	e.clock.Add(25 * time.Hour)
	if _, err := e.st.W.Exec(`UPDATE outbox SET next_attempt_at = 0 WHERE grant_id = ?`, gid); err != nil {
		t.Fatal(err)
	}
	if _, err := e.r.ProcessOutbox(e.ctx); err != nil {
		t.Fatal(err)
	}
	if g := e.grant(gid); g.Status != "expired" {
		t.Fatalf("grant = %+v", g)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE grant_id = ? AND kind = 'revoke_vk'`, gid); n != 1 {
		t.Fatal("expiring before issue must queue a revoke task")
	}
	if _, err := e.r.ProcessOutbox(e.ctx); err != nil {
		t.Fatal(err)
	}
	for _, vk := range e.admin.byName(VKName(gid)) {
		if vk.IsActive {
			t.Fatal("a VK created by the lost attempt must be deactivated")
		}
	}
}
