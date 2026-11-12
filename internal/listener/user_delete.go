package listener

import (
	"encoding/json"
	"errors"

	"arkos/internal/eventBus"
	"arkos/internal/global"
	repo "arkos/internal/repositories"
	"arkos/pkg/mq"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/sirupsen/logrus"
)

// StartUserDeleteConsumer 启动删除用户硬删消费者
func StartUserDeleteConsumer() {
	if global.RabbitMQ == nil {
		logrus.Warn("[Listener] RabbitMQ 未初始化，跳过删除用户硬删消费者")
		return
	}
	// 声明拓扑
	if err := eventBus.DeclareUserDeleteTopology(); err != nil {
		logrus.Errorf("[Listener] 声明删除用户拓扑失败: %v", err)
		return
	}

	// 注册消费者
	deliveries, cleanup, err := global.RabbitMQ.Consume(mq.ConsumeOptions{
		Queue:    eventBus.UserDeleteExecQueue,
		Consumer: "user-delete-hard-delete",
		AutoAck:  false,
		Prefetch: 5,
	})

	if err != nil {
		logrus.Errorf("[Listener] 注册删除用户消费者失败: %v", err)
		return
	}
	_ = cleanup // 进程生命周期内不释放
	go func() {
		for d := range deliveries {
			handleUserDelete(d)
		}
		logrus.Warn("[Listener] 删除用户消费者通道已关闭")
	}()
	logrus.Info("[Listener] 删除用户硬删消费者已启动")
}

func handleUserDelete(d amqp.Delivery) {
	var p eventBus.UserDeletePayload
	if err := json.Unmarshal(d.Body, &p); err != nil {
		logrus.Errorf("[Listener] 删除用户消息解析失败: %v", err)
		_ = d.Nack(false, false) // 消息格式错，丢掉
		return
	}
	hardDeleteRepo := repo.NewHardDeleteRepository(global.Db)
	if err := hardDeleteRepo.HardDeleteUser(p.UserID); err != nil {
		// ErrUserNotDeleted：用户未处于已删除状态（可能已恢复），不能重投（否则无限循环），直接 Ack 丢掉
		if errors.Is(err, repo.ErrUserNotDeleted) {
			logrus.Warnf("[Listener] 跳过硬删除，用户 %d 未处于删除状态（可能已恢复）", p.UserID)
			_ = d.Ack(false)
			return
		}
		// 其他错误（DB 故障等），Nack 重投
		logrus.Errorf("[Listener] 硬删除用户 %d 失败: %v", p.UserID, err)
		_ = d.Nack(false, true)
		return
	}
	logrus.Infof("[Listener] 硬删除用户完成 id=%d", p.UserID)
	_ = d.Ack(false)
}
