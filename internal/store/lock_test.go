package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInstanceLockIsExclusiveAndReleasable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "with space", "jev.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	first, err := acquireInstanceLock(path)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if _, err := acquireInstanceLock(path); !errors.Is(err, ErrInstanceLocked) {
		t.Fatalf("second lock err = %v, want ErrInstanceLocked", err)
	}
	if err := first.release(); err != nil {
		t.Fatal(err)
	}
	again, err := acquireInstanceLock(path)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	again.release()
}

func TestSecondOpenOfTheSameDatabaseIsRefused(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jev.db")
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path, Options{}); !errors.Is(err, ErrInstanceLocked) {
		t.Fatalf("second Open err = %v, want ErrInstanceLocked", err)
	}
	// 只读打开（jevctl）不受锁影响。
	ro, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatalf("read-only open while locked: %v", err)
	}
	ro.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatalf("Open after Close: %v", err)
	}
	s2.Close()
}

// 路径里的 ?、#、% 在 SQLite URI 里有特殊含义，必须转义后才能打开到正确的文件。
func TestOpenHandlesURISpecialCharactersInThePath(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "a?b#c%41d e")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "jev.db")
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file not created at the escaped path: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Dir(dir))
	if len(entries) != 1 {
		t.Errorf("Open created files outside the intended directory: %d entries", len(entries))
	}
}
