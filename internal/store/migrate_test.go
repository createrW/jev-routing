package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"testing/fstest"
)

func openRaw(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", dsn(filepath.Join(t.TempDir(), "m.db"), 0, true))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func mfs(files map[string]string) fstest.MapFS {
	m := fstest.MapFS{}
	for name, body := range files {
		m[name] = &fstest.MapFile{Data: []byte(body)}
	}
	return m
}

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func TestFreshDatabaseAppliesEmbeddedMigrationsAndRerunIsNoop(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	v, err := SchemaVersion(ctx, s.W)
	if err != nil {
		t.Fatal(err)
	}
	all, _ := LoadMigrations(embeddedMigrations())
	if v != all[len(all)-1].Version {
		t.Fatalf("schema version %d, want %d", v, all[len(all)-1].Version)
	}
	for _, table := range []string{"departments", "principals", "applications", "approvals", "grants", "outbox", "budget_accounts",
		"reservations", "attempts", "ledger_entries", "request_traces", "reconciliation_items", "idempotency_keys", "audit_log"} {
		if !tableExists(t, s.W, table) {
			t.Errorf("table %s missing", table)
		}
	}
	var before int
	s.W.QueryRow(`SELECT count(*) FROM jev_schema_migrations`).Scan(&before)
	if err := Migrate(ctx, s.W, embeddedMigrations()); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	var after int
	s.W.QueryRow(`SELECT count(*) FROM jev_schema_migrations`).Scan(&after)
	if before != after {
		t.Errorf("re-running migrations changed the version table: %d -> %d", before, after)
	}
}

func TestModifiedAppliedMigrationIsRefused(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	if err := Migrate(ctx, db, mfs(map[string]string{"0001_a.sql": "CREATE TABLE a (x INTEGER);"})); err != nil {
		t.Fatal(err)
	}
	err := Migrate(ctx, db, mfs(map[string]string{"0001_a.sql": "CREATE TABLE a (x INTEGER, y INTEGER);"}))
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("err = %v, want ErrChecksumMismatch", err)
	}
}

func TestDatabaseNewerThanBinaryIsRefused(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	files := map[string]string{"0001_a.sql": "CREATE TABLE a (x INTEGER);", "0002_b.sql": "CREATE TABLE b (x INTEGER);"}
	if err := Migrate(ctx, db, mfs(files)); err != nil {
		t.Fatal(err)
	}
	delete(files, "0002_b.sql")
	if err := Migrate(ctx, db, mfs(files)); !errors.Is(err, ErrDatabaseNewer) {
		t.Fatalf("err = %v, want ErrDatabaseNewer", err)
	}
}

func TestMissingAppliedMigrationFileIsRefused(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	files := map[string]string{"0001_a.sql": "CREATE TABLE a (x);", "0002_b.sql": "CREATE TABLE b (x);", "0003_c.sql": "CREATE TABLE c (x);"}
	if err := Migrate(ctx, db, mfs(files)); err != nil {
		t.Fatal(err)
	}
	delete(files, "0002_b.sql")
	if err := Migrate(ctx, db, mfs(files)); !errors.Is(err, ErrMissingMigration) {
		t.Fatalf("err = %v, want ErrMissingMigration", err)
	}
}

func TestOutOfOrderPendingMigrationIsRefused(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	files := map[string]string{"0001_a.sql": "CREATE TABLE a (x);", "0003_c.sql": "CREATE TABLE c (x);"}
	if err := Migrate(ctx, db, mfs(files)); err != nil {
		t.Fatal(err)
	}
	files["0002_b.sql"] = "CREATE TABLE b (x);"
	if err := Migrate(ctx, db, mfs(files)); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("err = %v, want ErrOutOfOrder", err)
	}
}

func TestFailingMigrationRollsBackSchemaAndVersionTable(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	files := map[string]string{"0001_a.sql": "CREATE TABLE a (x INTEGER);"}
	if err := Migrate(ctx, db, mfs(files)); err != nil {
		t.Fatal(err)
	}
	// 第二条语句失败：第一条语句（建表 b）也必须回滚。
	files["0002_b.sql"] = "CREATE TABLE b (x INTEGER);\nINSERT INTO no_such_table VALUES (1);"
	if err := Migrate(ctx, db, mfs(files)); err == nil {
		t.Fatal("expected the failing migration to error")
	}
	if tableExists(t, db, "b") {
		t.Error("table b from the failed migration was not rolled back")
	}
	if v, _ := SchemaVersion(ctx, db); v != 1 {
		t.Errorf("schema version = %d after failed migration, want 1", v)
	}
}
