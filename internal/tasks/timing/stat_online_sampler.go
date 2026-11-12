package timing

import (
	"time"

	"arkos/internal/global"
	"arkos/internal/services"
)

// StartOnlinePeakSampler 每分钟采样一次在线峰值，tasks 启动时调用一次
// 峰值状态在 services.OnlineTracker 内，进程重启先从 Redis 恢复当日峰值
func StartOnlinePeakSampler() {
	services.GetOnlineTracker().RestorePeak()
	go func() {
		ticker := time.NewTicker(time.Minute)
		for range ticker.C {
			services.GetOnlineTracker().SamplePeak()
		}
	}()
	global.Log.Info("[online] 在线峰值采样已启动，每分钟一次")
}
