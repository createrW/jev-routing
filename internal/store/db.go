// Package store 管理 jev.db：连接池、迁移、基础仓储与只追加的审计（KTD2、KTD22）。
//
// 写操作走单连接写池（每个事务都是 BEGIN IMMEDIATE），报表与查询走只读池；
// 任何写事务内都不得发起网络调用。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mattn/go-sqlite3"
)

// ErrBusy 表示数据库忙（busy_timeout 已耗尽）。准入路径据此 fail closed（503 ledger_unavailable）。
var ErrBusy = errors.New("store: database is busy")

// Store 是 jev.db 的句柄。
type Store struct {
	// W 是单连接写池，事务以 BEGIN IMMEDIATE 开始。
	W *sql.DB
	// R 是只读池（query_only）。
	R    *sql.DB
	Path string
	now  func() time.Time
	lock *instanceLock
}

// Options 配置 Open。
type Options struct {
	Now         func() time.Time
	ReadConns   int
	BusyTimeout time.Duration
	// Migrations 默认为内嵌的 migrations/*.sql。
	Migrations fs.FS
}

// Open 打开（必要时创建）数据库，执行迁移并自检连接参数。
func Open(ctx context.Context, path string, opt Options) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.ReadConns <= 0 {
		opt.ReadConns = 8
	}
	if opt.BusyTimeout <= 0 {
		opt.BusyTimeout = 5 * time.Second
	}
	if opt.Migrations == nil {
		opt.Migrations = embeddedMigrations()
	}

	lock, err := acquireInstanceLock(abs)
	if err != nil {
		return nil, err
	}
	w, err := sql.Open("sqlite3", dsn(abs, opt.BusyTimeout, true))
	if err != nil {
		lock.release()
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	if _, err := SnapshotBeforeMigrate(ctx, w, abs, opt.Migrations, opt.Now()); err != nil {
		w.Close()
		lock.release()
		return nil, err
	}
	if err := Migrate(ctx, w, opt.Migrations); err != nil {
		w.Close()
		lock.release()
		return nil, err
	}
	r, err := sql.Open("sqlite3", dsn(abs, opt.BusyTimeout, false))
	if err != nil {
		w.Close()
		lock.release()
		return nil, err
	}
	r.SetMaxOpenConns(opt.ReadConns)
	r.SetMaxIdleConns(opt.ReadConns)
	s := &Store{W: w, R: r, Path: abs, now: opt.Now, lock: lock}
	if err := s.CheckPragmas(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// dsn 构造连接串；参数由驱动在池中每个新连接上执行（KTD2）。
// synchronous=FULL：账本是金钱数据，WAL 下的 NORMAL 可能在断电时丢失最近提交。
func dsn(path string, busy time.Duration, write bool) string {
	q := url.Values{}
	q.Set("_synchronous", "FULL")
	q.Set("_foreign_keys", "on")
	q.Set("_busy_timeout", fmt.Sprint(busy.Milliseconds()))
	if write {
		q.Set("_journal_mode", "WAL")
		q.Set("_txlock", "immediate")
	} else {
		q.Set("_query_only", "true")
		q.Set("_txlock", "deferred")
	}
	return "file:" + uriPath(path) + "?" + q.Encode()
}

// uriPath 转义 SQLite URI 文件名里有特殊含义的字符：路径含 ?、# 或 % 时，
// 不转义会被误当成参数、片段或转义序列（审计确认的防御性问题，计划 003 的 KTD15）。
func uriPath(path string) string {
	return strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
}

// CheckPragmas 从两个池各取一个新连接读回关键参数。
func (s *Store) CheckPragmas(ctx context.Context) error {
	for _, p := range []struct {
		name      string
		db        *sql.DB
		queryOnly int
	}{{"write", s.W, 0}, {"read", s.R, 1}} {
		got, err := ReadPragmas(ctx, p.db)
		if err != nil {
			return fmt.Errorf("%s pool pragmas: %w", p.name, err)
		}
		if got.JournalMode != "wal" || got.Synchronous != 2 || got.ForeignKeys != 1 || got.QueryOnly != p.queryOnly {
			return fmt.Errorf("%s pool has unexpected pragmas: %+v", p.name, got)
		}
	}
	return nil
}

// Pragmas 是连接上生效的关键参数。
type Pragmas struct {
	JournalMode string
	Synchronous int
	ForeignKeys int
	QueryOnly   int
}

// ReadPragmas 在池中取一个连接读回参数。
func ReadPragmas(ctx context.Context, db *sql.DB) (Pragmas, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return Pragmas{}, err
	}
	defer conn.Close()
	return readPragmasConn(ctx, conn)
}

func readPragmasConn(ctx context.Context, conn *sql.Conn) (Pragmas, error) {
	var p Pragmas
	for _, q := range []struct {
		sql  string
		dest any
	}{
		{"PRAGMA journal_mode", &p.JournalMode},
		{"PRAGMA synchronous", &p.Synchronous},
		{"PRAGMA foreign_keys", &p.ForeignKeys},
		{"PRAGMA query_only", &p.QueryOnly},
	} {
		if err := conn.QueryRowContext(ctx, q.sql).Scan(q.dest); err != nil {
			return p, fmt.Errorf("%s: %w", q.sql, err)
		}
	}
	return p, nil
}

// Close 关闭已打开的池。
func (s *Store) Close() error {
	var errs []error
	if s.R != nil {
		errs = append(errs, s.R.Close())
	}
	if s.W != nil {
		errs = append(errs, s.W.Close())
	}
	errs = append(errs, s.lock.release())
	s.lock = nil
	return errors.Join(errs...)
}

// Now 返回注入的当前时间（UTC）。
func (s *Store) Now() time.Time { return s.now().UTC() }

// WriteTx 在写池上执行一个 BEGIN IMMEDIATE 事务；fn 返回错误时回滚。
func (s *Store) WriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.W.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return classify(err)
	}
	return classify(tx.Commit())
}

// ReadTx 在只读池上执行一个快照一致的只读事务。
func (s *Store) ReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.R.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return classify(err)
	}
	defer tx.Rollback()
	return classify(fn(tx))
}

func classify(err error) error {
	if err == nil {
		return nil
	}
	var se sqlite3.Error
	if errors.As(err, &se) && (se.Code == sqlite3.ErrBusy || se.Code == sqlite3.ErrLocked) {
		return fmt.Errorf("%w: %v", ErrBusy, err)
	}
	return err
}

// IsConstraint 报告错误是否为约束冲突（UNIQUE、CHECK、FOREIGN KEY、触发器 RAISE）。
func IsConstraint(err error) bool {
	var se sqlite3.Error
	return errors.As(err, &se) && se.Code == sqlite3.ErrConstraint
}

// IsUnique 报告错误是否为 UNIQUE/PRIMARY KEY 冲突。
func IsUnique(err error) bool {
	var se sqlite3.Error
	return errors.As(err, &se) && (se.ExtendedCode == sqlite3.ErrConstraintUnique || se.ExtendedCode == sqlite3.ErrConstraintPrimaryKey)
}

// NewID 返回按时间排序的 UUIDv7 字符串。
func NewID() string {
	return uuid.Must(uuid.NewV7()).String()
}

// Millis 把时间转换为 UTC 毫秒时间戳（库中所有时间列的格式）。
func Millis(t time.Time) int64 { return t.UTC().UnixMilli() }

// FromMillis 把毫秒时间戳转换为 UTC 时间。
func FromMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// OpenReadOnly 只打开只读池，不执行迁移；schema 版本必须与本二进制内嵌的最新迁移一致（供 jevctl 等只读工具使用）。
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	r, err := sql.Open("sqlite3", dsn(abs, 5*time.Second, false))
	if err != nil {
		return nil, err
	}
	all, err := LoadMigrations(embeddedMigrations())
	if err != nil {
		r.Close()
		return nil, err
	}
	v, err := SchemaVersion(ctx, r)
	if err != nil {
		r.Close()
		return nil, fmt.Errorf("read schema version of %s: %w", abs, err)
	}
	if want := all[len(all)-1].Version; v != want {
		r.Close()
		return nil, fmt.Errorf("schema version of %s is %d, this binary expects %d (start jevgw once to migrate)", abs, v, want)
	}
	return &Store{R: r, Path: abs, now: time.Now}, nil
}
