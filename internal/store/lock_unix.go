//go:build !windows

package store

import (
	"os"
	"syscall"
)

// lockFile 对文件加进程间的独占锁；锁已被别的进程持有时返回错误。关闭文件即释放。
func lockFile(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	_, _ = f.WriteAt([]byte("arkos data dir lock\n"), 0)
	return nil
}
