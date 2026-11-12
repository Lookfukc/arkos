package initializer

import (
	"arkos/internal/config"
	"arkos/internal/global"
	"arkos/pkg/mq"
)

// RabbitMQInit 初始化 RabbitMQ 连接。
// 失败直接 Fatal（与 MySQL/Redis 一致，因为 RabbitMQ 通常是核心依赖）。
// 如果你想改为非致命，把 Fatal 改成 Warn 并跳过即可。
func RabbitMQInit() error {
	cfg := config.Config.RabbitMQ
	if cfg.Host == "" {
		global.Log.Warn("RabbitMQ 未配置 host，跳过初始化")
		return nil
	}

	client, err := mq.NewClient(mq.Config{
		Host:     cfg.Host,
		Port:     cfg.Port,
		Username: cfg.Username,
		Password: cfg.Password,
		VHost:    cfg.VHost, // 这是虚拟主机，用于隔离不同应用的队列
	})
	if err != nil {
		return err
	}
	global.RabbitMQ = client
	global.Log.Debugf("RabbitMQ 连接成功: %s:%d vhost=%s", cfg.Host, cfg.Port, cfg.VHost)
	return nil
}

// CloseRabbitMQ 关闭 RabbitMQ 连接（程序退出时调用）
func CloseRabbitMQ() {
	if global.RabbitMQ != nil {
		_ = global.RabbitMQ.Close()
		global.RabbitMQ = nil
	}
}
