package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func countAudit(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.R.QueryRow(`SELECT count(*) FROM audit_log`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAuditIsWrittenInTheSameTransactionAsTheStateChange(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seed(t, s)
	// 目录同步本身会写审计（人员新增），所以比较的是业务事务前后的行数。
	before := countAudit(t, s)
	boom := errors.New("business failure")
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE applications SET status = 'rejected' WHERE id = 'app-1'`); err != nil {
			return err
		}
		if err := InsertAudit(ctx, tx, fixedNow, AuditEntry{ActorKind: ActorPrincipal, ActorID: "bob", Action: "application.reject",
			ObjectType: "application", ObjectID: "app-1", BeforeState: "pending", AfterState: "rejected"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if n := countAudit(t, s); n != before {
		t.Errorf("audit row survived a rolled-back business transaction (%d rows, %d before)", n, before)
	}
	var status string
	s.R.QueryRow(`SELECT status FROM applications WHERE id = 'app-1'`).Scan(&status)
	if status != "pending" {
		t.Errorf("status = %s, want pending after rollback", status)
	}

	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		return InsertAudit(ctx, tx, fixedNow, AuditEntry{ActorKind: ActorPrincipal, ActorID: "bob", Action: "application.approve",
			ObjectType: "application", ObjectID: "app-1", Details: map[string]any{"budget_micros": 1000000}})
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := ListAudit(ctx, s.R, "application", "app-1", 10)
	if err != nil || len(rows) != 1 || rows[0].Action != "application.approve" || rows[0].DetailsJSON != `{"budget_micros":1000000}` {
		t.Fatalf("rows = %+v err %v", rows, err)
	}
}

func TestAuditActorReferenceRules(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seed(t, s)
	insert := func(kind, id string) error {
		return s.WriteTx(ctx, func(tx *sql.Tx) error {
			return InsertAudit(ctx, tx, fixedNow, AuditEntry{ActorKind: kind, ActorID: id, Action: "x", ObjectType: "y", ObjectID: "z"})
		})
	}
	if err := insert(ActorSystem, "reconciler"); err != nil {
		t.Errorf("system actor must not require a principal reference: %v", err)
	}
	if err := insert(ActorRobot, "robot"); err != nil {
		t.Errorf("robot actor must not require a principal reference: %v", err)
	}
	if err := insert(ActorPrincipal, "alice"); err != nil {
		t.Errorf("known principal: %v", err)
	}
	if err := insert(ActorPrincipal, "mallory"); !IsConstraint(err) {
		t.Errorf("principal actor without a principals row: err = %v, want rejection", err)
	}
	if err := insert("god", "x"); !IsConstraint(err) {
		t.Errorf("unknown actor kind: err = %v, want CHECK violation", err)
	}
}
