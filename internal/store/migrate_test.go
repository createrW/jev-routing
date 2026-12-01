package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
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
		"reservations", "attempts", "ledger_entries", "request_traces", "reconciliation_items", "idempotency_keys", "audit_log",
		"user_connections", "gateway_token_revocations", "issued_gateway_tokens"} {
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

const fkParentChild = `CREATE TABLE parent (id TEXT PRIMARY KEY, kind TEXT NOT NULL CHECK (kind IN ('a', 'b'))) STRICT;
CREATE TABLE child (id TEXT PRIMARY KEY, parent_id TEXT NOT NULL REFERENCES parent(id)) STRICT;
INSERT INTO parent VALUES ('p1', 'a'), ('p2', 'b');
INSERT INTO child VALUES ('c1', 'p1'), ('c2', 'p2');`

// rebuildParent 按“建新表 → 拷贝 → 删除旧表 → 新表改名”重建被 child 引用的 parent，放宽 kind 的 CHECK。
const rebuildParent = "-- jev:foreign-keys-off\n" + `CREATE TABLE parent_new (id TEXT PRIMARY KEY, kind TEXT NOT NULL CHECK (kind IN ('a', 'b', 'c'))) STRICT;
INSERT INTO parent_new SELECT id, kind FROM parent;
DROP TABLE parent;
ALTER TABLE parent_new RENAME TO parent;`

func foreignKeysOn(t *testing.T, db *sql.DB) int {
	t.Helper()
	var on int
	if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&on); err != nil {
		t.Fatal(err)
	}
	return on
}

func TestForeignKeysOffDirectiveIsOnlyHonouredOnTheFirstLine(t *testing.T) {
	ms, err := LoadMigrations(mfs(map[string]string{
		"0001_a.sql": "-- jev:foreign-keys-off\nSELECT 1;",
		"0002_b.sql": "  -- jev:foreign-keys-off  \r\nSELECT 1;",
		"0003_c.sql": "SELECT 1;\n-- jev:foreign-keys-off",
		"0004_d.sql": "-- jev:foreign-keys-offx\nSELECT 1;",
	}))
	if err != nil {
		t.Fatal(err)
	}
	got := []bool{ms[0].ForeignKeysOff, ms[1].ForeignKeysOff, ms[2].ForeignKeysOff, ms[3].ForeignKeysOff}
	if got[0] != true || got[1] != true || got[2] != false || got[3] != false {
		t.Fatalf("ForeignKeysOff = %v, want [true true false false]", got)
	}
}

func TestForeignKeysOffMigrationRebuildsAReferencedTable(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	files := map[string]string{"0001_init.sql": fkParentChild}
	if err := Migrate(ctx, db, mfs(files)); err != nil {
		t.Fatal(err)
	}
	// 不带声明时，删除被引用的表会因外键检查失败，迁移整体回滚。
	files["0002_rebuild.sql"] = strings.TrimPrefix(rebuildParent, "-- jev:foreign-keys-off\n")
	if err := Migrate(ctx, db, mfs(files)); err == nil {
		t.Fatal("rebuilding a referenced table with foreign keys on should fail")
	}
	files["0002_rebuild.sql"] = rebuildParent
	if err := Migrate(ctx, db, mfs(files)); err != nil {
		t.Fatalf("rebuild with jev:foreign-keys-off: %v", err)
	}
	if v, _ := SchemaVersion(ctx, db); v != 2 {
		t.Errorf("schema version = %d, want 2", v)
	}
	if on := foreignKeysOn(t, db); on != 1 {
		t.Errorf("foreign_keys = %d after the migration, want 1", on)
	}
	if _, err := db.Exec(`INSERT INTO parent VALUES ('p3', 'c')`); err != nil {
		t.Errorf("the rebuilt table should accept the new CHECK value: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO child VALUES ('c9', 'nobody')`); !IsConstraint(err) {
		t.Errorf("child referencing a missing parent: err = %v, want a foreign key violation", err)
	}
	var n int
	db.QueryRow(`SELECT count(*) FROM child JOIN parent ON parent.id = child.parent_id`).Scan(&n)
	if n != 2 {
		t.Errorf("children still joined to their parents = %d, want 2", n)
	}
}

func TestForeignKeysOffMigrationRefusesDanglingReferences(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	files := map[string]string{"0001_init.sql": fkParentChild}
	if err := Migrate(ctx, db, mfs(files)); err != nil {
		t.Fatal(err)
	}
	// 重建时漏拷了 p2：c2 失去父行，提交前的外键检查必须拦下并回滚。
	files["0002_rebuild.sql"] = strings.Replace(rebuildParent, "SELECT id, kind FROM parent;", "SELECT id, kind FROM parent WHERE id = 'p1';", 1)
	err := Migrate(ctx, db, mfs(files))
	if !errors.Is(err, ErrForeignKeyViolation) || !strings.Contains(err.Error(), "child") {
		t.Fatalf("err = %v, want ErrForeignKeyViolation naming the child table", err)
	}
	if v, _ := SchemaVersion(ctx, db); v != 1 {
		t.Errorf("schema version = %d after the refused migration, want 1", v)
	}
	if on := foreignKeysOn(t, db); on != 1 {
		t.Errorf("foreign_keys = %d after the refused migration, want 1", on)
	}
	var n int
	db.QueryRow(`SELECT count(*) FROM parent`).Scan(&n)
	if n != 2 || tableExists(t, db, "parent_new") {
		t.Errorf("parent rows = %d, parent_new exists = %v; want the original table untouched", n, tableExists(t, db, "parent_new"))
	}
}

func TestForeignKeysOffMigrationFailureRestoresForeignKeys(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	files := map[string]string{"0001_init.sql": fkParentChild}
	if err := Migrate(ctx, db, mfs(files)); err != nil {
		t.Fatal(err)
	}
	files["0002_rebuild.sql"] = rebuildParent + "\nINSERT INTO no_such_table VALUES (1);"
	if err := Migrate(ctx, db, mfs(files)); err == nil {
		t.Fatal("expected the failing migration to error")
	}
	if on := foreignKeysOn(t, db); on != 1 {
		t.Errorf("foreign_keys = %d after a failed migration, want 1", on)
	}
	if v, _ := SchemaVersion(ctx, db); v != 1 || tableExists(t, db, "parent_new") {
		t.Errorf("failed migration was not rolled back (version %d)", v)
	}
	if _, err := db.Exec(`INSERT INTO child VALUES ('c9', 'nobody')`); !IsConstraint(err) {
		t.Errorf("foreign keys must be enforced again: err = %v", err)
	}
}
