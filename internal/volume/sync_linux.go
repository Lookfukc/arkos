//go:build linux

package volume

import (
	"os"
	"syscall"
)

// syncData 只把数据和「读回这些数据要用的那一点信息」（文件长度）落到盘上。
// 完整的 Sync 还要等修改时间这些用不着的东西，在这类盘上慢一半以上。
func syncData(f *os.File) error {
	return syscall.Fdatasync(int(f.Fd()))
}

// keepSize 在盘上给文件占出 0 到 n 这一段位置，但不改变文件长度。
func keepSize(f *os.File, n int64) error {
	// FALLOC_FL_KEEP_SIZE = 0：占位不改长度。
	_, _, errno := syscall.Syscall6(syscall.SYS_FALLOCATE, f.Fd(), 0, 0, uintptr(n), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
