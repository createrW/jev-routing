package store_test

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"jevrouting/internal/ledger"
	"jevrouting/internal/store"
)

// v02Migrations 返回 v0.2 发布时的迁移（0001–0003），用来造出升级前的数据库。
func v02Migrations(t *testing.T) fs.FS {
	t.Helper()
	m := fstest.MapFS{}
	for _, name := range []string{"0001_init.sql", "0002_attempt_log_id.sql", "0003_application_strategy_override.sql"} {
		data, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		m[name] = &fstest.MapFile{Data: data}
	}
	return m
}

var v02Now = func() time.Time { return time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC) }

// openV02 建一个 schema 版本 3 的数据库并写入 v0.2 样例数据，关闭后返回路径。
func openV02(t *testing.T, extra ...string) string {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jev.db")
	s, err := store.Open(ctx, path, store.Options{Migrations: v02Migrations(t), Now: v02Now})
	if err != nil {
		t.Fatalf("open v0.2 database: %v", err)
	}
	sample, err := os.ReadFile(filepath.Join("testdata", "v02_sample.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.W.ExecContext(ctx, string(sample)); err != nil {
		t.Fatalf("load v0.2 sample data: %v", err)
	}
	for _, q := range extra {
		if _, err := s.W.ExecContext(ctx, q); err != nil {
			t.Fatalf("extra v0.2 statement %q: %v", q, err)
		}
	}
	if v, err := store.SchemaVersion(ctx, s.W); err != nil || v != 3 {
		t.Fatalf("v0.2 schema version = %d (%v), want 3", v, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func queryStrings(t *testing.T, db *sql.DB, q string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUpgradeFromV02KeepsDataAndAddsTheNewStructure(t *testing.T) {
	ctx := context.Background()
	path := openV02(t)
	s, err := store.Open(ctx, path, store.Options{Now: v02Now})
	if err != nil {
		t.Fatalf("upgrade v0.2 database: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	if v, _ := store.SchemaVersion(ctx, s.W); v != 6 {
		t.Fatalf("schema version = %d, want 6", v)
	}
	if got := queryStrings(t, s.W, `SELECT CAST(version AS TEXT) FROM jev_schema_migrations ORDER BY version`); strings.Join(got, ",") != "1,2,3,4,5,6" {
		t.Errorf("applied migrations = %v", got)
	}
	if got := queryStrings(t, s.W, `SELECT "table" FROM pragma_foreign_key_check`); len(got) != 0 {
		t.Errorf("foreign key violations after upgrade: %v", got)
	}
	var fk int
	if err := s.W.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Errorf("foreign_keys = %d (%v) after upgrade, want 1", fk, err)
	}

	// 角色按映射改名，其余列不变；已停用的人员保持停用。
	roles := queryStrings(t, s.W, `SELECT id || ':' || role || ':' || coalesce(department_id, '-') || ':' || active || ':' || ai_suspended || ':' || coalesce(team_id, '-')
		FROM principals ORDER BY id`)
	want := []string{"alice:employee:platform:1:0:-", "bob:dept_head:platform:1:0:-", "carol:employee:research:0:0:-",
		"frank:finance:-:1:0:-", "olivia:ai_admin:-:1:0:-", "root:admin:-:1:0:-"}
	if strings.Join(roles, " ") != strings.Join(want, " ") {
		t.Errorf("principals after upgrade:\n got %v\nwant %v", roles, want)
	}

	// 授权：kind='applied'，来源与其余列不变。
	grants := queryStrings(t, s.W, `SELECT id || ':' || kind || ':' || application_id || ':' || coalesce(approval_request_id, '-') || ':' || status || ':' ||
		vk_id || ':' || key_sha256 || ':' || allow_strategy_override || ':' || coalesce(revoke_reason, '-') || ':' || reveal_state FROM grants ORDER BY id`)
	wantGrants := []string{"g-active:applied:app-approved:-:active:vk-1:hash-active:0:-:revealed",
		"g-revoked:applied:app-revoked:-:revoked:vk-2:hash-revoked:1:离职:unrevealed"}
	if strings.Join(grants, " ") != strings.Join(wantGrants, " ") {
		t.Errorf("grants after upgrade:\n got %v\nwant %v", grants, wantGrants)
	}

	// 账户余额不变，账本零漂移。
	balances := queryStrings(t, s.W, `SELECT id || ':' || owner_kind || ':' || coalesce(limit_micros, -1) || ':' || held_micros || ':' || settled_micros || ':' || excess_micros
		FROM budget_accounts ORDER BY id`)
	wantBalances := []string{"acct-dept-platform:department:100000000:5000:1200:0", "acct-dept-research:department:-1:0:0:0",
		"acct-g-active:grant:5000000:5000:1200:0", "acct-g-revoked:grant:2000000:0:0:0"}
	if strings.Join(balances, " ") != strings.Join(wantBalances, " ") {
		t.Errorf("accounts after upgrade:\n got %v\nwant %v", balances, wantBalances)
	}
	rep, err := ledger.New(s, nil).Verify(ctx)
	if err != nil || !rep.OK() || rep.Entries != 8 || rep.Reservations != 2 {
		t.Errorf("ledger verify after upgrade: %+v err %v", rep, err)
	}

	// v0.2 的待审批申请改为已取消，其余申请不变；outbox 的待处理任务保留。
	apps := queryStrings(t, s.W, `SELECT id || ':' || status FROM applications ORDER BY id`)
	if strings.Join(apps, " ") != "app-approved:approved app-pending:cancelled app-rejected:rejected app-revoked:approved" {
		t.Errorf("applications after upgrade: %v", apps)
	}
	if got := queryStrings(t, s.W, `SELECT id || ':' || status || ':' || coalesce(claim_token, '-') FROM outbox ORDER BY id`); strings.Join(got, " ") != "ob-1:done:- ob-2:done:- ob-3:pending:-" {
		t.Errorf("outbox after upgrade: %v", got)
	}

	// 被重建的表自身的索引与查询它们的触发器都在。
	objects := map[string]bool{}
	for _, name := range queryStrings(t, s.W, `SELECT name FROM sqlite_master WHERE type IN ('index', 'trigger') AND name NOT LIKE 'sqlite_autoindex%'`) {
		objects[name] = true
	}
	for _, name := range []string{"grants_by_principal", "grants_by_status", "grants_one_live_default",
		"budget_accounts_quota_by_principal", "budget_accounts_quota_by_team", "budget_accounts_quota_by_department",
		"request_traces_by_principal", "teams_by_department", "approval_requests_by_status", "approval_steps_by_scope",
		"quota_overrides_by_principal", "support_messages_by_thread", "support_escalations_by_status",
		"audit_log_principal_actor", "ledger_entries_principal_actor", "ledger_entries_no_update", "ledger_entries_no_delete",
		"audit_log_no_update", "audit_log_no_delete"} {
		if !objects[name] {
			t.Errorf("index or trigger %s missing after upgrade", name)
		}
	}

	exec := func(q string, args ...any) error { _, err := s.W.Exec(q, args...); return err }
	// 只追加触发器与“actor 必须是已知人员”的触发器仍然生效。
	for _, q := range []string{`UPDATE ledger_entries SET amount_micros = 0`, `DELETE FROM audit_log`} {
		if err := exec(q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: err = %v, want append-only rejection", q, err)
		}
	}
	if err := exec(`INSERT INTO audit_log (at, actor_kind, actor_id, action, object_type, object_id, result) VALUES (1, 'principal', 'mallory', 'x', 'y', 'z', 'ok')`); err == nil {
		t.Error("audit row with an unknown principal actor was accepted after upgrade")
	}
	if err := exec(`INSERT INTO audit_log (at, actor_kind, actor_id, action, object_type, object_id, result) VALUES (1, 'principal', 'alice', 'x', 'y', 'z', 'ok')`); err != nil {
		t.Errorf("audit row with a known principal actor: %v", err)
	}
	// 外键检查已恢复：引用不存在的人员被拒绝。
	if err := exec(`INSERT INTO teams (id, department_id, name, created_at, updated_at) VALUES ('t1', 'nowhere', 'T', 1, 1)`); !store.IsConstraint(err) {
		t.Errorf("team with an unknown department: err = %v, want a foreign key violation", err)
	}

	// 每人最多一个签发中或有效的默认 Key；已撤销或过期的默认 Key 不受限制。
	insertDefault := func(id, status string) error {
		return exec(`INSERT INTO grants (id, kind, principal_id, department_id, models_json, budget_policy, status, expires_at, vk_name, created_at, updated_at)
			VALUES (?, 'default', 'alice', 'platform', '[]', 'downgrade', ?, 0, ?, 1, 1)`, id, status, "jev-"+id)
	}
	if err := insertDefault("d-old", "revoked"); err != nil {
		t.Fatalf("revoked default key: %v", err)
	}
	if err := insertDefault("d-expired", "expired"); err != nil {
		t.Fatalf("expired default key: %v", err)
	}
	if err := insertDefault("d-1", "issuing"); err != nil {
		t.Fatalf("first live default key: %v", err)
	}
	if err := insertDefault("d-2", "issuing"); !store.IsConstraint(err) {
		t.Errorf("second live default key: err = %v, want a unique violation", err)
	}
	// 申请所得的 Key 必须有来源。
	if err := exec(`INSERT INTO grants (id, kind, principal_id, department_id, models_json, budget_policy, status, expires_at, vk_name, created_at, updated_at)
		VALUES ('a-1', 'applied', 'alice', 'platform', '[]', 'downgrade', 'issuing', 0, 'jev-a-1', 1, 1)`); !store.IsConstraint(err) {
		t.Errorf("applied key without a source: err = %v, want a CHECK violation", err)
	}

	// quota 账户必须带人员、日期与上限；grant 与 department 账户不受影响。
	quota := func(id string, principal, day any, limit any) error {
		return exec(`INSERT INTO budget_accounts (id, owner_kind, owner_id, principal_id, quota_day, limit_micros, created_at, updated_at)
			VALUES (?, 'quota', ?, ?, ?, ?, 1, 1)`, id, id, principal, day, limit)
	}
	if err := quota("quota:alice:2026-11-27", "alice", "2026-11-27", 25000000); err != nil {
		t.Errorf("valid quota account: %v", err)
	}
	if err := quota("quota:x:1", nil, "2026-11-27", 25000000); !store.IsConstraint(err) {
		t.Errorf("quota account without a principal: err = %v", err)
	}
	if err := quota("quota:x:2", "alice", nil, 25000000); !store.IsConstraint(err) {
		t.Errorf("quota account without a day: err = %v", err)
	}
	if err := quota("quota:x:3", "alice", "2026-11-28", nil); !store.IsConstraint(err) {
		t.Errorf("quota account without a limit: err = %v", err)
	}
	if err := quota("quota:x:4", "alice", "27/11/2026", 1); !store.IsConstraint(err) {
		t.Errorf("quota account with a malformed day: err = %v", err)
	}
	if err := exec(`INSERT INTO budget_accounts (id, owner_kind, owner_id, created_at, updated_at) VALUES ('acct-g-new', 'grant', 'g-new', 1, 1)`); err != nil {
		t.Errorf("unlimited grant account: %v", err)
	}
}

func TestUpgradeFromV02RefusesForeignKeyViolationsAndKeepsTheOldSchema(t *testing.T) {
	ctx := context.Background()
	// 一个指向不存在人员的授权（只有关闭外键检查才写得进去）：迁移结束时的外键检查必须拦下它。
	path := openV02(t,
		`PRAGMA foreign_keys = OFF`,
		`INSERT INTO grants (id, application_id, principal_id, department_id, models_json, budget_policy, status, expires_at, vk_name, created_at, updated_at)
			VALUES ('g-ghost', 'app-pending', 'ghost', 'platform', '[]', 'downgrade', 'issuing', 0, 'jev-g-ghost', 1, 1)`,
		`PRAGMA foreign_keys = ON`)
	_, err := store.Open(ctx, path, store.Options{Now: v02Now})
	if !errors.Is(err, store.ErrForeignKeyViolation) {
		t.Fatalf("upgrade err = %v, want ErrForeignKeyViolation", err)
	}
	if !strings.Contains(err.Error(), "grants") {
		t.Errorf("error should name the offending table: %v", err)
	}

	// 整批回滚：仍是 v0.2 结构，旧角色仍可写入，待审批申请没有被取消。
	s, err := store.Open(ctx, path, store.Options{Migrations: v02Migrations(t), Now: v02Now})
	if err != nil {
		t.Fatalf("reopen with the v0.2 migrations: %v", err)
	}
	defer s.Close()
	if v, _ := store.SchemaVersion(ctx, s.W); v != 3 {
		t.Errorf("schema version = %d after the failed upgrade, want 3", v)
	}
	if _, err := s.W.Exec(`INSERT INTO principals (id, name, role, created_at, updated_at) VALUES ('eve', 'Eve', 'engineer', 1, 1)`); err != nil {
		t.Errorf("the v0.2 role CHECK should still be in place: %v", err)
	}
	if got := queryStrings(t, s.W, `SELECT status FROM applications WHERE id = 'app-pending'`); len(got) != 1 || got[0] != "pending" {
		t.Errorf("pending application after the failed upgrade: %v", got)
	}
	if got := queryStrings(t, s.W, `SELECT name FROM sqlite_master WHERE name IN ('teams', 'principals_new', 'grants_new', 'budget_accounts_new')`); len(got) != 0 {
		t.Errorf("tables from the failed upgrade remain: %v", got)
	}
}
