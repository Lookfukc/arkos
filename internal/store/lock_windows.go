//go:build windows

package store

import (
	"errors"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
	errDirLocked     = errors.New("数据目录正被另一个进程使用")
)

const (
	lockExExclusive     = uintptr(0x2)
	lockFailImmediately = uintptr(0x1)
)

func lockFile(f *os.File) error {
	var ol syscall.Overlapped
	r, _, _ := procLockFileEx.Call(f.Fd(), lockExExclusive|lockFailImmediately, 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	if r == 0 {
		return errDirLocked
	}
	return nil
}

func unlockFile(f *os.File) {
	var ol syscall.Overlapped
	procUnlockFileEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
}

// diskStats 返回 path 所在磁盘的总容量和可用容量。
func diskStats(path string) (total, free int64, err error) {
	var available, totalBytes, freeBytes uint64
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	if err := windows.GetDiskFreeSpaceEx(p, &available, &totalBytes, &freeBytes); err != nil {
		return 0, 0, err
	}
	return int64(totalBytes), int64(available), nil
}
