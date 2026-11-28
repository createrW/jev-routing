package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

func TestBackupAndMigrationStatus(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := filepath.Join(dir, "jev.db")
	s, err := Open(ctx, src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncDirectory(ctx, []Department{{ID: "platform", Name: "平台"}}, nil, []Principal{{ID: "alice", Role: "employee", DepartmentID: "platform"}}); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "backup.db")
	// jevgw 运行期间（写连接打开）也能备份。
	if err := Backup(ctx, src, dst); err != nil {
		t.Fatalf("backup while open: %v", err)
	}
	s.Close()
	if err := Backup(ctx, src, dst); err == nil {
		t.Fatal("backup must refuse to overwrite an existing file")
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup file mode: %v %v", fi, err)
	}
	b, err := OpenReadOnly(ctx, dst)
	if err != nil {
		t.Fatalf("backup must open as a current-schema database: %v", err)
	}
	defer b.Close()
	if p, err := b.GetPrincipal(ctx, "alice"); err != nil || p.DepartmentID != "platform" {
		t.Fatalf("backup content: %+v %v", p, err)
	}
	v, list, err := MigrationStatus(ctx, dst)
	if err != nil || len(list) == 0 || v != list[len(list)-1].Version {
		t.Fatalf("migration status: %d %+v %v", v, list, err)
	}
	for _, m := range list {
		if !m.Applied {
			t.Fatalf("migration %d not applied", m.Version)
		}
	}
	if _, _, err := MigrationStatus(ctx, filepath.Join(dir, "missing.db")); err == nil {
		t.Fatal("status of a missing database must fail instead of creating it")
	}
}

func TestSnapshotBeforeMigrate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "jev.db")
	v1 := fstest.MapFS{"0001_a.sql": {Data: []byte("CREATE TABLE a (x INTEGER); INSERT INTO a VALUES (42);")}}
	s, err := Open(ctx, path, Options{Migrations: v1})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if matches, _ := filepath.Glob(path + ".pre-*.bak"); len(matches) != 0 {
		t.Fatalf("a fresh database must not be snapshotted: %v", matches)
	}
	v2 := fstest.MapFS{"0001_a.sql": v1["0001_a.sql"], "0002_b.sql": {Data: []byte("CREATE TABLE b (y INTEGER);")}}
	s, err = Open(ctx, path, Options{Migrations: v2})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	matches, _ := filepath.Glob(path + ".pre-v0002-*.bak")
	if len(matches) != 1 {
		t.Fatalf("expected one pre-migration snapshot, got %v", matches)
	}
	if fi, err := os.Stat(matches[0]); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot mode: %v %v", fi, err)
	}
	snap, err := sql.Open("sqlite3", "file:"+matches[0]+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	var x, tables int
	if err := snap.QueryRow(`SELECT x FROM a`).Scan(&x); err != nil || x != 42 {
		t.Fatalf("snapshot data: %d %v", x, err)
	}
	snap.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'b'`).Scan(&tables)
	if tables != 0 {
		t.Fatal("the snapshot must be taken before the new migration")
	}
	s, err = Open(ctx, path, Options{Migrations: v2})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if matches, _ := filepath.Glob(path + ".pre-*.bak"); len(matches) != 1 {
		t.Fatalf("no pending migrations → no new snapshot: %v", matches)
	}
}
