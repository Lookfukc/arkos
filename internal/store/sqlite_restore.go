package store

import (
	"database/sql"
	"fmt"
	"os"
)

// restoreFrom 用另一份完整的库（Raft 快照，或加入集群时主节点发来的库）整体替换本机元数据。
// 快照里 schema 版本、节点名册、业务数据、已应用到的日志位置都在，原样照搬，不做迁移。
// 调用之前要把只读连接关掉，换完文件再重开——旧连接指着的是被换掉的那个文件。
func restoreFrom(snapPath, metaPath string) error {
	// 先单独打开这份库看一眼：能打开、结构版本对、带着日志位置。
	db, err := sql.Open("sqlite", "file:"+sqlQuote(snapPath)+"?mode=ro&_pragma=query_only(true)")
	if err != nil {
		return err
	}
	var v int
	if err = db.QueryRow(`PRAGMA user_version`).Scan(&v); err == nil && v != schemaVersion {
		err = fmt.Errorf("结构版本是 %d，本程序只认 %d", v, schemaVersion)
	}
	if err == nil {
		err = db.QueryRow(`SELECT value FROM raft_state WHERE key = 'applied'`).Scan(new(string))
	}
	db.Close()
	if err != nil {
		return fmt.Errorf("检查快照库失败: %w", err)
	}

	// 快照是单个文件；换上去之前把旧的预写日志和共享内存文件清掉，别和新库混在一起。
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(metaPath + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Rename(snapPath, metaPath); err != nil {
		return err
	}
	_ = os.Chmod(metaPath, 0o600)
	return nil
}
