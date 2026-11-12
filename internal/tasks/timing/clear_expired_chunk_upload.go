package timing

import (
	"arkos/internal/global"
	"arkos/pkg/utils"
	"time"
)

// StartChunkUploadCleanup 每小时清理过期的分片上传任务，内部起协程，调用即返回
func StartChunkUploadCleanup() {
	ticker := time.NewTicker(1 * time.Hour)
	go func() {
		for range ticker.C {
			if err := utils.CleanupExpiredChunkUploads(); err != nil {
				global.Log.Errorf("清理过期上传任务失败: %v", err)
			}
		}
	}()
	global.Log.Info("[Tasks] 分片上传清理任务已启动，每小时执行一次")
}
