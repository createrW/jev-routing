package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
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
	// ForeignKeysOff 表示迁移文件首行声明了 "-- jev:foreign-keys-off"：它要重建被外键引用的表，
	// 必须在关闭外键检查的连接上执行，提交前用 PRAGMA foreign_key_check 校验（KTD13）。
	ForeignKeysOff bool
}

// foreignKeysOffDirective 是迁移文件首行的声明。
const foreignKeysOffDirective = "-- jev:foreign-keys-off"

// ErrForeignKeyViolation 表示关闭外键检查执行的迁移留下了外键不一致的数据，整批迁移已回滚。
var ErrForeignKeyViolation = errors.New("store: migration left foreign key violations")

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
		firstLine, _, _ := strings.Cut(string(data), "\n")
		out = append(out, Migration{Version: v, Name: m[2], SQL: string(data), Checksum: hex.EncodeToString(sum[:]),
			ForeignKeysOff: strings.TrimSpace(firstLine) == foreignKeysOffDirective})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// Migrate 在一个 BEGIN IMMEDIATE 事务内校验已应用的迁移并按序应用待执行的迁移：
// 整个过程持有写锁；任何一步失败都回滚全部待执行迁移，版本表保持不变（KTD2）。
// 迁移文件中不得包含不能在事务内执行的语句（VACUUM、修改 journal_mode 等）。
//
// 待执行的迁移中有声明 "-- jev:foreign-keys-off" 的，整批在一个专用连接上执行：事务开始前在该连接上关闭外键检查
// （PRAGMA foreign_keys 在事务内是空操作），提交前 PRAGMA foreign_key_check 必须为空，结束后无论成败都恢复外键检查。
// 必须先取出专用连接再开事务：直接对连接池开事务时 PRAGMA 可能落在别的连接上（KTD13）。
func Migrate(ctx context.Context, db *sql.DB, fsys fs.FS) (err error) {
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

	conn, err := db.Conn(ctx)
	if err != nil {
		return classify(err)
	}
	defer conn.Close()
	fkOff, err := pendingNeedsForeignKeysOff(ctx, conn, migrations)
	if err != nil {
		return err
	}
	if fkOff {
		if err := setForeignKeys(ctx, conn, false); err != nil {
			return err
		}
		defer func() {
			// 归还连接前恢复外键检查；恢复失败时丢弃这个连接，避免带着关闭的外键检查回到连接池。
			if rerr := setForeignKeys(context.WithoutCancel(ctx), conn, true); rerr != nil {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				if err == nil {
					err = rerr
				}
			}
		}()
	}

	tx, err := conn.BeginTx(ctx, nil)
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
	if fkOff {
		if err := checkForeignKeys(ctx, tx); err != nil {
			return err
		}
	}
	return classify(tx.Commit())
}

// pendingNeedsForeignKeysOff 报告是否有待执行的迁移声明了 jev:foreign-keys-off。
// 版本表可能还不存在（全新数据库）；那时所有迁移都是待执行的。
func pendingNeedsForeignKeysOff(ctx context.Context, conn *sql.Conn, migrations []Migration) (bool, error) {
	applied := map[int]bool{}
	var exists int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'jev_schema_migrations'`).Scan(&exists); err != nil {
		return false, classify(err)
	}
	if exists == 1 {
		rows, err := conn.QueryContext(ctx, `SELECT version FROM jev_schema_migrations`)
		if err != nil {
			return false, classify(err)
		}
		for rows.Next() {
			var v int
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return false, err
			}
			applied[v] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return false, err
		}
		rows.Close()
	}
	for _, m := range migrations {
		if m.ForeignKeysOff && !applied[m.Version] {
			return true, nil
		}
	}
	return false, nil
}

// setForeignKeys 在连接上设置外键检查并读回确认（PRAGMA 设置失败时 SQLite 不报错，只能读回判断）。
func setForeignKeys(ctx context.Context, conn *sql.Conn, on bool) error {
	want := 0
	stmt := "PRAGMA foreign_keys = OFF"
	if on {
		want, stmt = 1, "PRAGMA foreign_keys = ON"
	}
	if _, err := conn.ExecContext(ctx, stmt); err != nil {
		return classify(err)
	}
	var got int
	if err := conn.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&got); err != nil {
		return classify(err)
	}
	if got != want {
		return fmt.Errorf("store: PRAGMA foreign_keys is %d after setting it to %d", got, want)
	}
	return nil
}

// checkForeignKeys 运行 PRAGMA foreign_key_check，有任何违反就报错（最多列出 10 条）。
func checkForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return classify(err)
	}
	defer rows.Close()
	var problems []string
	n := 0
	for rows.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return err
		}
		n++
		if len(problems) < 10 {
			problems = append(problems, fmt.Sprintf("%s rowid %d -> %s", table, rowid.Int64, parent))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%w: %d row(s), e.g. %s", ErrForeignKeyViolation, n, strings.Join(problems, "; "))
	}
	return nil
}

// SchemaVersion 返回已应用的最高迁移版本。
func SchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var v sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT max(version) FROM jev_schema_migrations`).Scan(&v)
	return int(v.Int64), err
}
