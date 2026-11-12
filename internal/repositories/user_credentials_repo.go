package repositories

import (
	"context"

	"arkos/internal/models/entity"

	"gorm.io/gorm"
)

// UserCredentialsRepository 用户敏感凭证仓储
type UserCredentialsRepository struct {
	db *gorm.DB
}

func NewUserCredentialsRepository(db *gorm.DB) *UserCredentialsRepository {
	return &UserCredentialsRepository{db: db}
}

// FirstByUserID 根据用户ID查询凭证
func (r *UserCredentialsRepository) FirstByUserID(ctx context.Context, userID uint64) (*entity.UserCredential, error) {
	var c entity.UserCredential
	err := r.db.WithContext(ctx).
		Where("user_id = ? AND is_deleted = 0", userID).
		First(&c).Error
	return &c, err
}

// ListByUserIDs 批量查询，列表拼装脱敏值用
func (r *UserCredentialsRepository) ListByUserIDs(ctx context.Context, userIDs []uint64) (map[uint64]entity.UserCredential, error) {
	result := make(map[uint64]entity.UserCredential, len(userIDs))
	if len(userIDs) == 0 {
		return result, nil
	}
	var list []entity.UserCredential
	err := r.db.WithContext(ctx).
		Where("user_id IN ? AND is_deleted = 0", userIDs).
		Find(&list).Error
	if err != nil {
		return nil, err
	}
	for _, c := range list {
		result[c.UserID] = c
	}
	return result, nil
}

// Create 创建凭证
func (r *UserCredentialsRepository) Create(ctx context.Context, c *entity.UserCredential) error {
	return r.db.WithContext(ctx).Create(c).Error
}

// UpdateByUserID 按 map 更新凭证字段，仅更新提交的非空敏感字段
func (r *UserCredentialsRepository) UpdateByUserID(ctx context.Context, userID uint64, m map[string]interface{}) error {
	res := r.db.WithContext(ctx).Model(&entity.UserCredential{}).
		Where("user_id = ? AND is_deleted = 0", userID).
		Updates(m)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// ExistsByPhoneHash 手机号是否已被其他用户占用
func (r *UserCredentialsRepository) ExistsByPhoneHash(ctx context.Context, hash string, excludeUserID uint64) (bool, error) {
	return r.existsByHash(ctx, "phone_hash", hash, excludeUserID)
}

// ExistsByEmailHash 邮箱是否已被其他用户占用
func (r *UserCredentialsRepository) ExistsByEmailHash(ctx context.Context, hash string, excludeUserID uint64) (bool, error) {
	return r.existsByHash(ctx, "email_hash", hash, excludeUserID)
}

// ExistsByIDCardHash 身份证是否已建过档
func (r *UserCredentialsRepository) ExistsByIDCardHash(ctx context.Context, hash string, excludeUserID uint64) (bool, error) {
	return r.existsByHash(ctx, "id_card_hash", hash, excludeUserID)
}

func (r *UserCredentialsRepository) existsByHash(ctx context.Context, column, hash string, excludeUserID uint64) (bool, error) {
	var cnt int64
	err := r.db.WithContext(ctx).Model(&entity.UserCredential{}).
		Where(column+" = ? AND is_deleted = 0 AND user_id <> ?", hash, excludeUserID).
		Count(&cnt).Error
	return cnt > 0, err
}
