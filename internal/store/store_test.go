package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "jev.db"), Options{Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// seed 写入一个部门、两个 principal 与一个申请。
func seed(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.SyncDirectory(context.Background(),
		[]Department{{ID: "platform", Name: "平台"}},
		[]Principal{{ID: "alice", Role: "engineer", DepartmentID: "platform"}, {ID: "bob", Role: "manager", DepartmentID: "platform"}}); err != nil {
		t.Fatal(err)
	}
	exec(t, s, `INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
		VALUES ('app-1', 'alice', 'platform', '["mockllm/cheap-mini"]', 1000000, 86400, 'downgrade', 'need it', 'pending', 0, 0)`)
}

func exec(t *testing.T, s *Store, q string, args ...any) {
	t.Helper()
	if _, err := s.W.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func execErr(s *Store, q string, args ...any) error {
	_, err := s.W.Exec(q, args...)
	return err
}

const grantInsert = `INSERT INTO grants (id, application_id, principal_id, department_id, models_json, budget_policy, status, expires_at, vk_name, created_at, updated_at)
	VALUES (?, 'app-1', 'alice', 'platform', '["mockllm/cheap-mini"]', 'downgrade', 'issuing', 0, ?, 0, 0)`

func TestPoolsReadExpectedPragmasOnFreshConnections(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	// 同时持有两个读连接，确保读到的是池中不同的物理连接。
	c1, err := s.R.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := s.R.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	for i, c := range []*sql.Conn{c1, c2} {
		p, err := readPragmasConn(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		if p.JournalMode != "wal" || p.Synchronous != 2 || p.ForeignKeys != 1 || p.QueryOnly != 1 {
			t.Errorf("read conn %d pragmas = %+v", i, p)
		}
	}
	p, err := ReadPragmas(ctx, s.W)
	if err != nil {
		t.Fatal(err)
	}
	if p.JournalMode != "wal" || p.Synchronous != 2 || p.ForeignKeys != 1 || p.QueryOnly != 0 {
		t.Errorf("write conn pragmas = %+v", p)
	}
	if _, err := c1.ExecContext(ctx, `INSERT INTO departments (id, name, created_at, updated_at) VALUES ('x', 'x', 0, 0)`); err == nil {
		t.Error("read pool accepted a write")
	}
}

func TestConstraintsRejectInvalidRows(t *testing.T) {
	s := openTestStore(t)
	seed(t, s)

	if err := execErr(s, `UPDATE applications SET status = 'weird' WHERE id = 'app-1'`); !IsConstraint(err) {
		t.Errorf("invalid status: err = %v, want CHECK violation", err)
	}
	exec(t, s, grantInsert, "g-1", "jev-grant-g-1")
	if err := execErr(s, grantInsert, "g-2", "jev-grant-g-2"); !IsUnique(err) {
		t.Errorf("second grant for the same application: err = %v, want UNIQUE violation", err)
	}
	if err := execErr(s, `INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
		VALUES ('app-2', 'ghost', 'platform', '[]', 1, 1, 'downgrade', 'r', 'pending', 0, 0)`); !IsConstraint(err) {
		t.Errorf("unknown applicant: err = %v, want FOREIGN KEY violation", err)
	}
	if err := execErr(s, `INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros, validity_seconds, budget_policy, reason, status, created_at, updated_at)
		VALUES ('app-3', 'alice', 'platform', 'not json', 1, 1, 'downgrade', 'r', 'pending', 0, 0)`); !IsConstraint(err) {
		t.Errorf("invalid models_json: err = %v, want CHECK violation", err)
	}
	if err := execErr(s, `UPDATE grants SET status = 'active' WHERE id = 'g-1'`); !IsConstraint(err) {
		t.Errorf("active grant without VK: err = %v, want CHECK violation", err)
	}

	exec(t, s, `INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at) VALUES ('grant:g-1', 'grant', 'g-1', 100, 0, 0)`)
	if err := execErr(s, `UPDATE budget_accounts SET held_micros = 60, settled_micros = 50 WHERE id = 'grant:g-1'`); !IsConstraint(err) {
		t.Errorf("settled - excess + held > limit: err = %v, want CHECK violation", err)
	}
	// 记录 overrun 后（excess 计入）不变量仍成立。
	exec(t, s, `UPDATE budget_accounts SET held_micros = 60, settled_micros = 50, excess_micros = 10 WHERE id = 'grant:g-1'`)
	if err := execErr(s, `UPDATE budget_accounts SET held_micros = -1 WHERE id = 'grant:g-1'`); !IsConstraint(err) {
		t.Errorf("negative held: err = %v, want CHECK violation", err)
	}

	entry := `INSERT INTO ledger_entries (idem_key, account_id, kind, amount_micros, held_delta_micros, actor_kind, actor_id, department_id, created_at)
		VALUES ('res:r1:hold:grant:g-1', 'grant:g-1', 'hold', 5, 5, 'system', 'gateway', 'platform', 0)`
	exec(t, s, entry)
	if err := execErr(s, entry); !IsUnique(err) {
		t.Errorf("duplicate idempotency key: err = %v, want UNIQUE violation", err)
	}
	if err := execErr(s, `INSERT INTO ledger_entries (idem_key, account_id, kind, amount_micros, actor_kind, actor_id, department_id, created_at)
		VALUES ('adj-1', 'grant:g-1', 'adjust', 5, 'system', 'reconciler', 'platform', 0)`); !IsConstraint(err) {
		t.Errorf("adjust without reason and reconciliation item: err = %v, want CHECK violation", err)
	}
}

func TestLedgerAndAuditAreAppendOnly(t *testing.T) {
	s := openTestStore(t)
	seed(t, s)
	exec(t, s, `INSERT INTO budget_accounts (id, owner_kind, owner_id, created_at, updated_at) VALUES ('grant:g-1', 'grant', 'g-1', 0, 0)`)
	exec(t, s, `INSERT INTO ledger_entries (idem_key, account_id, kind, amount_micros, actor_kind, actor_id, department_id, created_at)
		VALUES ('k1', 'grant:g-1', 'hold', 5, 'system', 'gateway', 'platform', 0)`)
	exec(t, s, `INSERT INTO audit_log (at, actor_kind, actor_id, action, object_type, object_id, result) VALUES (0, 'system', 'boot', 'x', 'y', 'z', 'ok')`)
	for _, q := range []string{
		`UPDATE ledger_entries SET amount_micros = 0`,
		`DELETE FROM ledger_entries`,
		`UPDATE audit_log SET action = 'tampered'`,
		`DELETE FROM audit_log`,
	} {
		err := execErr(s, q)
		if err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: err = %v, want append-only rejection", q, err)
		}
	}
}

func TestSyncDirectoryDeactivatesButNeverDeletes(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seed(t, s)
	res, err := s.SyncDirectory(ctx, []Department{{ID: "platform"}}, []Principal{{ID: "alice", Role: "engineer", DepartmentID: "platform"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deactivated != 1 {
		t.Errorf("deactivated = %d, want 1 (bob)", res.Deactivated)
	}
	bob, err := s.GetPrincipal(ctx, "bob")
	if err != nil || bob.Active {
		t.Fatalf("bob = %+v err %v, want present and inactive", bob, err)
	}
	if _, err := s.SyncDirectory(ctx, []Department{{ID: "platform"}}, []Principal{
		{ID: "alice", Role: "engineer", DepartmentID: "platform"}, {ID: "bob", Role: "manager", DepartmentID: "platform"}}); err != nil {
		t.Fatal(err)
	}
	if bob, _ = s.GetPrincipal(ctx, "bob"); !bob.Active {
		t.Error("re-added principal should be active again")
	}
	if _, err := s.GetPrincipal(ctx, "nobody"); err != ErrNotFound {
		t.Errorf("unknown principal err = %v, want ErrNotFound", err)
	}
}

// KeyHash 的编码是签发、领取与准入三处共同依赖的契约，用已知向量固定下来。
func TestKeyHashIsHexSHA256(t *testing.T) {
	if got, want := KeyHash("abc"), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"; got != want {
		t.Fatalf("KeyHash(abc) = %s, want %s", got, want)
	}
}
