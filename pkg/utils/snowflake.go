package utils

import (
	"sync"

	"github.com/bwmarrin/snowflake"
)

// SnowflakeModel 标记接口：实现它的 models，其数值主键由雪花算法生成（非数据库自增）。
// 由 internal/core 的 GORM Create 回调识别；未实现的旧表继续走自增，互不影响。
type SnowflakeModel interface {
	SnowflakePrimaryKey()
}

var (
	node *snowflake.Node
	mu   sync.Mutex
)

// InitSnowflake 初始化雪花节点。
//   - nodeID 范围 0~1023；多实例部署时每个实例必须唯一，否则会生成重复 ID。
//   - 在 core.Init 中调用一次。
func InitSnowflake(nodeID int64) error {
	mu.Lock()
	defer mu.Unlock()
	if node != nil {
		return nil
	}
	n, err := snowflake.NewNode(nodeID)
	if err != nil {
		return err
	}
	node = n
	return nil
}

// NextID 生成下一个雪花 ID（uint64）。
// 未初始化时以 nodeID=0 兜底，避免返回 0（0 会被回调误判为"未填"）。
func NextID() uint64 {
	if node == nil {
		_ = InitSnowflake(0)
	}
	if node == nil {
		return 0
	}
	return uint64(node.Generate().Int64())
}
