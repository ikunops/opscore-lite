// Package instlock 为数据目录提供跨进程的单实例锁。
// 同一 dataDir 上起第二个 opscore 会直接失败退出, 避免 SQLite/JSON 文件被两个进程写坏。
package instlock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrAlreadyLocked 表示同一数据目录已被另一个实例占用。
var ErrAlreadyLocked = errors.New("another opscore instance is already using this data directory")

// Lock 持有数据目录的独占锁。
type Lock struct{ f *os.File }

// Acquire 在 dataDir 上取得单实例锁 (进程退出时由 OS 自动释放)。
func Acquire(dataDir string) (*Lock, error) {
	p := filepath.Join(dataDir, ".opscore.lock")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%w (%s)", ErrAlreadyLocked, p)
	}
	return &Lock{f: f}, nil
}

// Release 释放锁并关闭文件句柄。
func (l *Lock) Release() {
	if l == nil || l.f == nil {
		return
	}
	unlockFile(l.f)
	_ = l.f.Close()
	l.f = nil
}
