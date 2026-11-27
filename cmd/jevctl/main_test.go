package main

import (
	"context"
	"path/filepath"
	"testing"

	"jevrouting/internal/store"
)

func TestLedgerVerifyExitCodes(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jev.db")
	st, err := store.Open(ctx, path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"ledger", "verify", "-db", path}); code != 0 {
		t.Fatalf("clean ledger: exit %d, want 0", code)
	}
	// 篡改余额：held 不再等于分录之和，校验必须以非零退出码报告漂移。
	if _, err := st.W.Exec(`INSERT INTO budget_accounts (id, owner_kind, owner_id, held_micros, created_at, updated_at) VALUES ('grant:x', 'grant', 'x', 5, 0, 0)`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if code := run([]string{"ledger", "verify", "-db", path}); code != 1 {
		t.Fatalf("tampered ledger: exit %d, want 1", code)
	}
	if code := run([]string{"bogus"}); code != 2 {
		t.Fatalf("bad usage: exit %d, want 2", code)
	}
	if code := run([]string{"ledger", "verify", "-db", filepath.Join(t.TempDir(), "missing.db")}); code != 1 {
		t.Fatalf("missing/unmigrated db: exit %d, want 1", code)
	}
}

func TestBackupAndMigrateStatus(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jev.db")
	st, err := store.Open(context.Background(), path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	dst := filepath.Join(dir, "backups", "snap.db")
	if code := run([]string{"backup", "-db", path, "-out", dst}); code != 0 {
		t.Fatalf("backup exit %d", code)
	}
	if code := run([]string{"ledger", "verify", "-db", dst}); code != 0 {
		t.Fatalf("verify of the backup exit %d", code)
	}
	if code := run([]string{"backup", "-db", path, "-out", dst}); code != 1 {
		t.Fatalf("backup over an existing file must fail, got %d", code)
	}
	if code := run([]string{"migrate", "status", "-db", path}); code != 0 {
		t.Fatalf("migrate status exit %d", code)
	}
	if code := run([]string{"migrate", "status", "-db", filepath.Join(dir, "missing.db")}); code != 1 {
		t.Fatalf("migrate status of a missing db must fail, got %d", code)
	}
	if code := run([]string{"reconcile", "run", "-as", "nobody-without-token"}); code != 1 {
		t.Fatalf("reconcile run without a token must fail, got %d", code)
	}
}
