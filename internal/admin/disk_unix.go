//go:build unix

package admin

import "syscall"

// diskUsage 返回 path 所在文件系统的总容量和普通用户可用的容量。
func diskUsage(path string) (total, free int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	// 各平台的 Bsize / Blocks 类型不一样（有 int64 也有 uint64），统一转成 uint64 再乘
	bs := uint64(st.Bsize)
	return int64(uint64(st.Blocks) * bs), int64(uint64(st.Bavail) * bs), nil
}
