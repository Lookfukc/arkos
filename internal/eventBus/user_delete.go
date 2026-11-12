package eventBus

import (
	"context"
	"encoding/json"
	"strconv"

	"arkos/internal/global"
	"arkos/pkg/mq"
	"arkos/pkg/utils"

	amqp "github.com/rabbitmq/amqp091-go"
)

// ---- 删除用户延迟硬删拓扑 ----
// 事件模式示例：service 软删用户后投递一条 7 天延迟消息，到期由 listener 硬删物理行，
// MQ 不可用时靠 tasks 里的兜底扫描，两条路互为补充
const (
	// UserDeleteTTLMS 删除后多少毫秒执行硬删除（7 天，期间可人工恢复）
	UserDeleteTTLMS = 7 * 24 * 60 * 60 * 1000

	// UserDeleteExchange 死信交换机
	UserDeleteExchange = "user.delete.dlx"
	// UserDeleteDelayQueue 延迟队列：消息在这里待 7 天，TTL 到期后死信到执行队列
	UserDeleteDelayQueue = "user.delete.delay"
	// UserDeleteExecQueue 执行队列：listener 消费这个队列做硬删除
	UserDeleteExecQueue = "user.delete.execute"
	// UserDeleteRoutingKey 死信路由键
	UserDeleteRoutingKey = "execute"
)

// UserDeletePayload 删除用户消息体
type UserDeletePayload struct {
	UserID uint64 `json:"user_id"`
}

// DeclareUserDeleteTopology 声明删除用户延迟硬删拓扑
func DeclareUserDeleteTopology() error {
	cli := global.RabbitMQ
	if cli == nil {
		return nil
	}
	// 死信交换机
	if err := cli.DeclareExchange(UserDeleteExchange, "direct", true, false); err != nil {
		return err
	}

	// 延迟队列：TTL 到期 转发到 DLX
	if _, err := cli.DeclareQueueWithArgs(UserDeleteDelayQueue, true, false, amqp.Table{
		"x-message-ttl":             int32(UserDeleteTTLMS),
		"x-dead-letter-exchange":    UserDeleteExchange,
		"x-dead-letter-routing-key": UserDeleteRoutingKey,
	}); err != nil {
		return err
	}

	// 执行队列：listener 真正消费
	if _, err := cli.DeclareQueue(UserDeleteExecQueue, true, false); err != nil {
		return err
	}
	// 执行队列绑定到 DLX
	if err := cli.QueueBind(UserDeleteExecQueue, UserDeleteRoutingKey, UserDeleteExchange); err != nil {
		return err
	}
	return nil
}

// PublishUserDelete 投递一条 7 天后到期的删除用户消息
func PublishUserDelete(userID uint64) error {
	if global.RabbitMQ == nil {
		return nil // MQ 未启用，依赖兜底扫描
	}

	body, _ := json.Marshal(UserDeletePayload{UserID: userID})
	return global.RabbitMQ.Publish(
		context.Background(),
		"",                   // 默认交换机
		UserDeleteDelayQueue, // 直接进延迟队列
		body,
		mq.WithPersistent(),
		mq.WithContentType("application/json"),
		mq.WithMessageID(strconv.FormatUint(utils.NextID(), 10)),
	)
}
