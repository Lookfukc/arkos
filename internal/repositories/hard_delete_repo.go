package repositories

import (
	"errors"

	"arkos/internal/models/entity"

	"gorm.io/gorm"
)

// HardDeleteRepository 跨表硬删除
type HardDeleteRepository struct {
	db *gorm.DB
}

func NewHardDeleteRepository(db *gorm.DB) *HardDeleteRepository {
	return &HardDeleteRepository{db: db}
}

// ErrUserNotDeleted 表示目标用户未处于已删除状态，拒绝硬删除
var ErrUserNotDeleted = errors.New("user not in deleted state, refuse to hard delete")

// HardDeleteUser 级联删除用户所有相关数据
// 登录日志与操作日志保留，审计需要；只清账号本体与凭证
func (r *HardDeleteRepository) HardDeleteUser(userID uint64) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		// 先校验目标用户确实处于已删除状态
		var cnt int64
		if err := tx.Model(&entity.User{}).
			Where("id = ? AND is_deleted = 1", userID).
			Count(&cnt).Error; err != nil {
			return err
		}
		if cnt == 0 {
			// 用户不存在（已物理删除）或仍是活跃账号，分两种情况
			var exists int64
			if err := tx.Model(&entity.User{}).
				Where("id = ?", userID).
				Count(&exists).Error; err != nil {
				return err
			}
			if exists == 0 {
				// 用户已被物理删除（重复消费、兜底与 MQ 双跑），幂等返回成功
				return nil
			}
			// 用户存在但 is_deleted=0，这是个不应该出现的异常情况
			// 比如未来加了恢复功能但消息还在队列里
			return ErrUserNotDeleted
		}

		// 确认是已删除账号，级联硬删除
		if err := tx.Where("id = ?", userID).Delete(&entity.User{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", userID).Delete(&entity.UserCredential{}).Error; err != nil {
			return err
		}
		return nil
	})
}
