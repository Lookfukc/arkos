package repositories

import (
	"context"

	"arkos/internal/models/dto"
	"arkos/internal/models/entity"

	"gorm.io/gorm"
)

type UserRepository struct {
	db *gorm.DB
}

func NewUserRepository(db *gorm.DB) *UserRepository {
	return &UserRepository{db: db}
}

// FirstByID 根据ID查询用户
func (r *UserRepository) FirstByID(ctx context.Context, id uint64) (*entity.User, error) {
	var user entity.User
	err := r.db.WithContext(ctx).
		Where("id = ? AND is_deleted = 0", id).
		First(&user).Error
	return &user, err
}

// FirstByUserName 根据登录名查询用户
func (r *UserRepository) FirstByUserName(ctx context.Context, userName string) (*entity.User, error) {
	var user entity.User
	err := r.db.WithContext(ctx).
		Where("user_name = ? AND is_deleted = 0", userName).
		First(&user).Error
	return &user, err
}

// Count 用户总数，启动引导判断表是否为空
func (r *UserRepository) Count(ctx context.Context) (int64, error) {
	var cnt int64
	err := r.db.WithContext(ctx).Model(&entity.User{}).
		Where("is_deleted = 0").
		Count(&cnt).Error
	return cnt, err
}

// Create 创建用户
func (r *UserRepository) Create(ctx context.Context, user *entity.User) error {
	return r.db.WithContext(ctx).Create(user).Error
}

// UpdatePassword 修改密码
func (r *UserRepository) UpdatePassword(ctx context.Context, id uint64, password string) error {
	res := r.db.WithContext(ctx).Model(&entity.User{}).
		Where("id = ? AND is_deleted = 0", id).
		Update("password", password)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// PageQuery 分页查询用户
func (r *UserRepository) PageQuery(ctx context.Context, q *dto.UserPageQueryDTO, scopes ...func(*gorm.DB) *gorm.DB) (int64, []entity.User, error) {
	db := r.db.WithContext(ctx).Model(&entity.User{}).Where("is_deleted = 0")
	if len(scopes) > 0 {
		db = db.Scopes(scopes...)
	}
	if q.Keyword != "" {
		kw := "%" + q.Keyword + "%"
		db = db.Where("user_name LIKE ? OR real_name LIKE ? OR nick_name LIKE ?", kw, kw, kw)
	}
	if q.Status != nil {
		db = db.Where("enabled = ?", *q.Status)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	var list []entity.User
	err := db.Order("id DESC").
		Offset(q.Offset).Limit(q.Limit).
		Find(&list).Error
	return total, list, err
}

// UpdateByID 更新用户
func (r *UserRepository) UpdateByID(ctx context.Context, id uint64, m map[string]interface{}) error {
	res := r.db.WithContext(ctx).Model(&entity.User{}).
		Where("id = ? AND is_deleted = 0", id).
		Updates(m)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// DeleteByID 软删除
func (r *UserRepository) DeleteByID(ctx context.Context, id uint64) error {
	res := r.db.WithContext(ctx).Model(&entity.User{}).
		Where("id = ? AND is_deleted = 0", id).
		Update("is_deleted", 1)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// UpdateStatus 更新状态：0 正常 / 1 禁用
func (r *UserRepository) UpdateStatus(ctx context.Context, id uint64, enabled int8) error {
	res := r.db.WithContext(ctx).Model(&entity.User{}).
		Where("id = ? AND is_deleted = 0", id).
		Update("enabled", enabled)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}
