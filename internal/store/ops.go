package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// MigrationInfo 是一条内置迁移及其在某个数据库中的应用状态。
type MigrationInfo struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
	Applied bool   `json:"applied"`
}

// MigrationStatus 只读地报告数据库的 schema 版本与本二进制内置的迁移（不执行迁移）。
func MigrationStatus(ctx context.Context, path string) (int, []MigrationInfo, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, nil, err
	}
	if _, err := os.Stat(abs); err != nil {
		return 0, nil, err
	}
	db, err := sql.Open("sqlite3", dsn(abs, 5*time.Second, false))
	if err != nil {
		return 0, nil, err
	}
	defer db.Close()
	all, err := LoadMigrations(embeddedMigrations())
	if err != nil {
		return 0, nil, err
	}
	v, err := SchemaVersion(ctx, db)
	if err != nil {
		return 0, nil, err
	}
	out := make([]MigrationInfo, 0, len(all))
	for _, m := range all {
		out = append(out, MigrationInfo{Version: m.Version, Name: m.Name, Applied: m.Version <= v})
	}
	return v, out, nil
}

// Backup 用 VACUUM INTO 生成源数据库的一致快照（目标文件必须不存在），再对快照运行 integrity_check。
// 源数据库只以只读方式打开，jevgw 运行期间也可以执行（WAL 模式下读不阻塞写）。
func Backup(ctx context.Context, src, dst string) error {
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	absDst, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	if _, err := os.Stat(absDst); err == nil {
		return fmt.Errorf("backup target %s already exists", absDst)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	db, err := sql.Open("sqlite3", "file:"+absSrc+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, absDst); err != nil {
		return fmt.Errorf("vacuum into %s: %w", absDst, err)
	}
	if err := os.Chmod(absDst, 0o600); err != nil {
		return err
	}
	snap, err := sql.Open("sqlite3", "file:"+absDst+"?mode=ro")
	if err != nil {
		return err
	}
	defer snap.Close()
	var res string
	if err := snap.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
		return err
	}
	if res != "ok" {
		return fmt.Errorf("backup %s failed integrity_check: %s", absDst, res)
	}
	return nil
}

// SnapshotBeforeMigrate 在已有数据的库上应用新迁移之前，用 VACUUM INTO 生成快照
// <db>.pre-v<NNNN>-<UTC 时间>.bak（0600），供迁移出错时恢复（U5 加固）。新库或没有待应用迁移时不做任何事。
func SnapshotBeforeMigrate(ctx context.Context, db *sql.DB, dbPath string, fsys fs.FS, now time.Time) (string, error) {
	all, err := LoadMigrations(fsys)
	if err != nil || len(all) == 0 {
		return "", err
	}
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'jev_schema_migrations'`).Scan(&exists); err != nil {
		return "", err
	}
	if exists == 0 {
		return "", nil
	}
	v, err := SchemaVersion(ctx, db)
	if err != nil {
		return "", err
	}
	if v == 0 || v >= all[len(all)-1].Version {
		return "", nil
	}
	dst := fmt.Sprintf("%s.pre-v%04d-%s.bak", dbPath, all[len(all)-1].Version, now.UTC().Format("20060102T150405Z"))
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return "", fmt.Errorf("snapshot before migrating %s: %w", dbPath, err)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return "", err
	}
	return dst, nil
}
