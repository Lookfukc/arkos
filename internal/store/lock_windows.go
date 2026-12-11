//go:build windows

package store

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockFile 对文件加进程间的独占锁；锁已被别的进程持有时返回错误。关闭文件即释放。
func lockFile(f *os.File) error {
	ol := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
}
