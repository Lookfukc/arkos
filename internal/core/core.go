package core

import (
	"arkos/internal/config"
	"arkos/internal/core/initializer"
	"arkos/internal/global"
	"arkos/internal/seed"
	"arkos/pkg/utils"
	"os"
	"os/signal"
	"syscall"
)

// Init 启动初始化，顺序：Log → MySQL → 雪花 → GORM 回调 → Redis → MinIO → RabbitMQ → 引导种子
func Init() {
	// 先初始化日志
	global.Log = initializer.InitLogger()
	// 初始化mysql
	if err := initializer.MysqlInit(); err != nil {
		global.Log.WithError(err).Fatal("MySQL 初始化失败")
	}

	// 初始化雪花 ID 生成器
	if err := utils.InitSnowflake(config.Config.System.NodeID); err != nil {
		global.Log.Fatalf("初始化雪花ID节点失败: %v", err)
	}
	// 注册 GORM 雪花回调
	RegisterSnowflakeCallback(global.Db)

	// 初始化redis
	if err := initializer.InitRedis(); err != nil {
		global.Log.WithError(err).Warn("Redis 初始化失败，依赖 Redis 的功能（Token 黑名单/版本校验、分片上传、缓存）将降级或不可用")
	}
	// 初始化 MinIO
	initializer.InitMinioClient()

	// 短信服务，需要时打开（阿里云短信与号码认证，未配置密钥会初始化失败）
	if err := initializer.InitSMS(); err != nil {
		global.Log.WithError(err).Fatal("短信服务 初始化失败")
	}
	if err := initializer.InitSmsAuth(); err != nil {
		global.Log.WithError(err).Warn("号码认证服务 初始化失败，相关功能将不可用")
	}
	//if err := initializer.InitES(); err != nil {
	//	global.Log.WithError(err).Warn("ElasticSearch 配置 初始化失败")
	//}
	// RabbitMQ
	if err := initializer.RabbitMQInit(); err != nil {
		global.Log.WithError(err).Warn("RabbitMQ 初始化失败，相关功能将不可用")
	}

	// 引导种子：内置字典与初始账号，失败仅告警
	if err := seed.Bootstrap(); err != nil {
		global.Log.WithError(err).Warn("引导种子失败，系统功能可能不完整")
	}

	// 程序退出关闭日志资源
	defer initializer.CloseLoggers()
	// 捕捉退出信息
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		initializer.CloseRabbitMQ() // 关闭 RabbitMQ 连接
		initializer.CloseLoggers()
		os.Exit(0)
	}()
}
