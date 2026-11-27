package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

func embeddedMigrations() fs.FS {
	sub, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}

// 迁移失败的类型化原因（KTD2：一律拒绝启动）。
var (
	ErrChecksumMismatch = errors.New("store: applied migration checksum mismatch")
	ErrDatabaseNewer    = errors.New("store: database schema is newer than this binary")
	ErrMissingMigration = errors.New("store: applied migration file is missing")
	ErrOutOfOrder       = errors.New("store: pending migration is older than the latest applied one")
)

var migrationNameRe = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// Migration 是一个迁移文件。
type Migration struct {
	Version  int
	Name     string
	SQL      string
	Checksum string
}

// LoadMigrations 读取 fsys 根目录下的 NNNN_name.sql，按版本排序。
func LoadMigrations(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var out []Migration
	seen := map[int]string{}
	for _, e := range entries {
		m := migrationNameRe.FindStringSubmatch(e.Name())
		if e.IsDir() || m == nil {
			continue
		}
		v, _ := strconv.Atoi(m[1])
		if prev, dup := seen[v]; dup {
			return nil, fmt.Errorf("store: duplicate migration version %d (%s, %s)", v, prev, e.Name())
		}
		seen[v] = e.Name()
		data, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		out = append(out, Migration{Version: v, Name: m[2], SQL: string(data), Checksum: hex.EncodeToString(sum[:])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// Migrate 在一个 BEGIN IMMEDIATE 事务内校验已应用的迁移并按序应用待执行的迁移：
// 整个过程持有写锁；任何一步失败都回滚全部待执行迁移，版本表保持不变（KTD2）。
// 迁移文件中不得包含不能在事务内执行的语句（VACUUM、修改 journal_mode 等）。
func Migrate(ctx context.Context, db *sql.DB, fsys fs.FS) error {
	migrations, err := LoadMigrations(fsys)
	if err != nil {
		return err
	}
	known := map[int]Migration{}
	maxKnown := 0
	for _, m := range migrations {
		known[m.Version] = m
		maxKnown = max(maxKnown, m.Version)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS jev_schema_migrations (
		version     INTEGER PRIMARY KEY,
		name        TEXT NOT NULL,
		checksum    TEXT NOT NULL,
		applied_at  INTEGER NOT NULL
	) STRICT`); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT version, name, checksum FROM jev_schema_migrations ORDER BY version`)
	if err != nil {
		return err
	}
	maxApplied := 0
	type appliedRow struct {
		version        int
		name, checksum string
	}
	var applied []appliedRow
	for rows.Next() {
		var a appliedRow
		if err := rows.Scan(&a.version, &a.name, &a.checksum); err != nil {
			rows.Close()
			return err
		}
		applied = append(applied, a)
	}
	rows.Close()
	appliedSet := map[int]bool{}
	for _, a := range applied {
		appliedSet[a.version] = true
		maxApplied = max(maxApplied, a.version)
		if a.version > maxKnown {
			return fmt.Errorf("%w: database has version %d (%s), binary knows up to %d", ErrDatabaseNewer, a.version, a.name, maxKnown)
		}
		m, ok := known[a.version]
		if !ok {
			return fmt.Errorf("%w: version %d (%s)", ErrMissingMigration, a.version, a.name)
		}
		if m.Checksum != a.checksum {
			return fmt.Errorf("%w: version %d (%s) was modified after it was applied", ErrChecksumMismatch, a.version, a.name)
		}
	}
	for _, m := range migrations {
		if appliedSet[m.Version] {
			continue
		}
		if m.Version < maxApplied {
			return fmt.Errorf("%w: %04d_%s is older than applied version %d", ErrOutOfOrder, m.Version, m.Name, maxApplied)
		}
		if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
			return fmt.Errorf("apply migration %04d_%s: %w", m.Version, m.Name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO jev_schema_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, strftime('%s','now') * 1000)`,
			m.Version, m.Name, m.Checksum); err != nil {
			return err
		}
	}
	return classify(tx.Commit())
}

// SchemaVersion 返回已应用的最高迁移版本。
func SchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var v sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT max(version) FROM jev_schema_migrations`).Scan(&v)
	return int(v.Int64), err
}
