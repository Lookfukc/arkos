package store

import (
	"os"
	"path/filepath"
	"runtime"
)

// dirLock 是数据目录的占用标记：同一个目录同时只能有一个 arkos 在用。
type dirLock struct {
	f *os.File
}

// lockDir 占住一个数据目录。目录被别的进程占着时返回错误。
func lockDir(dir string) (*dirLock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return &dirLock{f: f}, nil
}

// Close 放开占用。
func (l *dirLock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	unlockFile(l.f)
	err := l.f.Close()
	l.f = nil
	return err
}

var goos = runtime.GOOS
