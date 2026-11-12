package timing

import (
	"time"

	"arkos/internal/global"
	"arkos/internal/models/entity"
	repo "arkos/internal/repositories"

	"github.com/sirupsen/logrus"
)

// StartUserDeleteFallback 兜底扫描：每小时跑一次。
func StartUserDeleteFallback() {
	ticker := time.NewTicker(time.Hour)
	go func() {
		runUserDeleteFallbackOnce()
		for range ticker.C {
			runUserDeleteFallbackOnce()
		}
	}()
	logrus.Info("[Tasks] 删除用户兜底扫描已启动")
}

func runUserDeleteFallbackOnce() {
	// 已删除且超过 7 天的，按 delete_time 索引扫
	deadline := time.Now().AddDate(0, 0, -7)
	hardDeleteRepo := repo.NewHardDeleteRepository(global.Db)

	// 分批扫，清光为止；单批 Limit 控制单次事务数量，避免 DB 压力尖刺
	const batchSize = 200
	for {
		var batch []entity.User
		if err := global.Db.
			Where("is_deleted = 1 AND delete_time <= ?", deadline).
			Order("delete_time ASC").
			Limit(batchSize).
			Find(&batch).Error; err != nil {
			logrus.Errorf("[Tasks] 删除用户兜底扫描失败: %v", err)
			return
		}
		if len(batch) == 0 {
			return
		}

		for _, u := range batch {
			if err := hardDeleteRepo.HardDeleteUser(u.ID); err != nil {
				logrus.Errorf("[Tasks] 兜底硬删除 %d 失败: %v", u.ID, err)
				continue
			}
			logrus.Infof("[Tasks] 兜底硬删除完成 id=%d", u.ID)
		}
	}
}
