//go:build windows

package chunk

import "golang.org/x/sys/windows"

// diskUsage 返回 path 所在磁盘的总容量和可用容量。
func diskUsage(path string) (total, free int64, err error) {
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
