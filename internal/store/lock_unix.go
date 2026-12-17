//go:build !windows

package store

import (
	"errors"
	"os"
	"syscall"
)

var errDirLocked = errors.New("数据目录正被另一个进程使用")

func lockFile(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errDirLocked
	}
	return nil
}

func unlockFile(f *os.File) {
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// diskStats 返回 path 所在文件系统的总容量和普通用户可用的容量。
func diskStats(path string) (total, free int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	// 各平台的 Bsize / Blocks 类型不一样（有 int64 也有 uint64），统一转成 uint64 再乘
	bs := uint64(st.Bsize)
	return int64(uint64(st.Blocks) * bs), int64(uint64(st.Bavail) * bs), nil
}
