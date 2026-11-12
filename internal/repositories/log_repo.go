package repositories

import (
	"context"

	"arkos/internal/models/dto"
	"arkos/internal/models/entity"
	"arkos/pkg/common"

	"gorm.io/gorm"
)

// LogRepository 登录日志与操作日志仓储
type LogRepository struct {
	db *gorm.DB
}

func NewLogRepository(db *gorm.DB) *LogRepository {
	return &LogRepository{db: db}
}

// SaveLoginLog 写一条登录日志
func (r *LogRepository) SaveLoginLog(ctx context.Context, log *entity.LoginLog) error {
	return r.db.WithContext(ctx).Create(log).Error
}

// PageLoginLog 分页查询登录日志，按登录名模糊、结果精确过滤
func (r *LogRepository) PageLoginLog(ctx context.Context, q *dto.LogPageQueryDTO) (int64, []entity.LoginLog, error) {
	db := r.db.WithContext(ctx).Model(&entity.LoginLog{})
	if q.UserName != "" {
		db = db.Where("user_name LIKE ?", "%"+q.UserName+"%")
	}
	if q.Status != nil {
		db = db.Where("status = ?", *q.Status)
	}
	if q.Operation != "" {
		db = db.Where("operation = ?", q.Operation)
	}
	db = applyLogFilters(db, q)
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	var list []entity.LoginLog
	err := db.Order("id DESC").
		Offset(q.Offset).Limit(q.Limit).
		Find(&list).Error
	return total, list, err
}

// PageLoginLogByUserID 我的登录日志，按用户ID过滤，个人中心接口用
func (r *LogRepository) PageLoginLogByUserID(ctx context.Context, userID uint64, q *common.PageDTO) (int64, []entity.LoginLog, error) {
	db := r.db.WithContext(ctx).Model(&entity.LoginLog{}).
		Where("user_id = ?", userID)
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	var list []entity.LoginLog
	err := db.Order("id DESC").
		Offset(q.Offset).Limit(q.Limit).
		Find(&list).Error
	return total, list, err
}

// DeleteLoginLogByID 删除单条登录日志
func (r *LogRepository) DeleteLoginLogByID(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).
		Where("id = ?", id).
		Delete(&entity.LoginLog{}).Error
}

// SaveOperationLog 写一条操作日志
func (r *LogRepository) SaveOperationLog(ctx context.Context, log *entity.OperationLog) error {
	return r.db.WithContext(ctx).Create(log).Error
}

// PageOperationLog 分页查询操作日志，按登录名模糊、路径模糊过滤
func (r *LogRepository) PageOperationLog(ctx context.Context, q *dto.LogPageQueryDTO) (int64, []entity.OperationLog, error) {
	db := r.db.WithContext(ctx).Model(&entity.OperationLog{})
	if q.UserName != "" {
		db = db.Where("user_name LIKE ?", "%"+q.UserName+"%")
	}
	if q.Path != "" {
		db = db.Where("path LIKE ?", "%"+q.Path+"%")
	}
	db = applyLogFilters(db, q)
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	var list []entity.OperationLog
	err := db.Order("id DESC").
		Offset(q.Offset).Limit(q.Limit).
		Find(&list).Error
	return total, list, err
}

// applyLogFilters 两类日志共用的过滤条件，IP 模糊匹配与时间区间
// 时间入参是日期 仓库层扩成当天首尾时刻
func applyLogFilters(db *gorm.DB, q *dto.LogPageQueryDTO) *gorm.DB {
	if q.IP != "" {
		db = db.Where("ip LIKE ?", "%"+q.IP+"%")
	}
	if q.Start != "" {
		db = db.Where("create_time >= ?", q.Start+" 00:00:00")
	}
	if q.End != "" {
		db = db.Where("create_time <= ?", q.End+" 23:59:59")
	}
	return db
}

// DeleteOperationLogByID 删除单条操作日志
func (r *LogRepository) DeleteOperationLogByID(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).
		Where("id = ?", id).
		Delete(&entity.OperationLog{}).Error
}
