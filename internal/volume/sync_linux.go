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
	// 第三个参数是 FALLOC_FL_KEEP_SIZE（0x01）：占位不改长度。漏了它文件会被撑到 n 那么长，
	// 多出来的一段全是零，重新打开时会被当成坏掉的记录头。
	_, _, errno := syscall.Syscall6(syscall.SYS_FALLOCATE, f.Fd(), 0x01, 0, uintptr(n), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
