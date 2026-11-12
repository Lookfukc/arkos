package tasks

import (
	"arkos/internal/global"
	"arkos/internal/tasks/timing"

	"github.com/sirupsen/logrus"
)

func StartTasks() {
	if global.Db == nil {
		logrus.Fatal("数据库未初始化，无法启动任务系统！")
		return
	}

	// 启动周期任务
	startTimingTasks()
}

// 启动周期任务
func startTimingTasks() {
	// WS 在线峰值采样，每分钟一次
	timing.StartOnlinePeakSampler()
	// 删除用户 7 天延迟硬删除兜底（防 MQ 漏消息）
	timing.StartUserDeleteFallback()
	// 分片上传过期任务清理
	timing.StartChunkUploadCleanup()
	logrus.Info("[Tasks] 定时任务初始化完成")
}
