package listener

// StartListeners 启动所有实时消费者。
func StartListeners() {
	// 启动删除用户延迟硬删消费者
	StartUserDeleteConsumer()
}
