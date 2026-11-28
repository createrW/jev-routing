package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// ErrInstanceLocked 表示另一个进程正在使用同一个数据库（单实例保护，计划 003 的 KTD15）。
var ErrInstanceLocked = errors.New("store: another process is already using this database")

// instanceLock 是数据库同目录下 <数据库文件>.lock 上的独占文件锁。
// 启动清扫假设“所有 held 预留都来自上一个进程”，所以同一个数据库只能有一个可写进程；
// 锁随进程退出由操作系统释放，进程被强杀也不会留下陈旧的锁。
type instanceLock struct{ f *os.File }

func acquireInstanceLock(dbPath string) (*instanceLock, error) {
	path := dbPath + ".lock"
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: open lock file %s: %w", filepath.Base(path), err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w (lock file %s); stop the other jevgw first", ErrInstanceLocked, path)
		}
		return nil, fmt.Errorf("store: lock %s: %w", path, err)
	}
	// 写入 pid 只为排障，锁本身由 flock 保证。
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return &instanceLock{f: f}, nil
}

func (l *instanceLock) release() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	return errors.Join(err, l.f.Close())
}
