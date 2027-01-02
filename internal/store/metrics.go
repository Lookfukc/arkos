package store

import "time"

// DiskSpace 给出数据目录所在盘的容量、剩余空间，以及本机此刻是否因为盘快满了而不接收新的写入。
// 查不到盘的容量时前两个值是 0。
func (e *Engine) DiskSpace() (total, free int64, low bool) {
	return e.diskTotal.Load(), e.diskFree.Load(), e.diskLow.Load()
}

// Uptime 给出本节点启动了多久。
func (e *Engine) Uptime() time.Duration {
	if e.started.IsZero() {
		return 0
	}
	return time.Since(e.started)
}
