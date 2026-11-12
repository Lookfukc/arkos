package repositories

import (
	"context"

	"arkos/internal/models/dto"
	"arkos/internal/models/entity"

	"gorm.io/gorm"
)

// AttachmentRepository 附件登记仓储
type AttachmentRepository struct {
	db *gorm.DB
}

func NewAttachmentRepository(db *gorm.DB) *AttachmentRepository {
	return &AttachmentRepository{db: db}
}

// Create 登记附件
func (r *AttachmentRepository) Create(ctx context.Context, a *entity.Attachment) error {
	return r.db.WithContext(ctx).Create(a).Error
}

// FirstByIDAndOwner 按ID与归属者查询，删除与换链接前校验归属
func (r *AttachmentRepository) FirstByIDAndOwner(ctx context.Context, id uint64, userID uint64) (*entity.Attachment, error) {
	var a entity.Attachment
	err := r.db.WithContext(ctx).
		Where("id = ? AND user_id = ? AND is_deleted = 0", id, userID).
		First(&a).Error
	return &a, err
}

// FindByOwner 归属者的文件分页查询，user_id 定位归属，bizType 与媒体类型可选过滤
func (r *AttachmentRepository) FindByOwner(ctx context.Context, userID uint64, q *dto.AttachmentPageDTO) (int64, []entity.Attachment, error) {
	db := r.db.WithContext(ctx).Model(&entity.Attachment{}).
		Where("user_id = ? AND is_deleted = 0", userID)
	if q.BizType != "" {
		db = db.Where("biz_type = ?", q.BizType)
	}
	if q.Type != nil {
		db = db.Where("type = ?", *q.Type)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	var list []entity.Attachment
	err := db.Order("id DESC").
		Offset(q.Offset).Limit(q.Limit).
		Find(&list).Error
	return total, list, err
}

// ListByBiz 查业务单挂的全部附件
func (r *AttachmentRepository) ListByBiz(ctx context.Context, bizType string, bizID uint64) ([]entity.Attachment, error) {
	var list []entity.Attachment
	err := r.db.WithContext(ctx).
		Where("biz_type = ? AND biz_id = ? AND is_deleted = 0", bizType, bizID).
		Find(&list).Error
	return list, err
}

// DeleteByBiz 按业务单物理删除登记行，返回删除行数
func (r *AttachmentRepository) DeleteByBiz(ctx context.Context, bizType string, bizID uint64) (int64, error) {
	res := r.db.WithContext(ctx).
		Where("biz_type = ? AND biz_id = ?", bizType, bizID).
		Delete(&entity.Attachment{})
	return res.RowsAffected, res.Error
}

// DeleteByID 按ID物理删除单条登记
func (r *AttachmentRepository) DeleteByID(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).
		Where("id = ?", id).
		Delete(&entity.Attachment{}).Error
}
