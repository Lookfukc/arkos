package repositories

import (
	"context"

	"arkos/internal/models/entity"

	"gorm.io/gorm"
)

// DictTypeRepository 字典类型仓储
type DictTypeRepository struct {
	db *gorm.DB
}

func NewDictTypeRepository(db *gorm.DB) *DictTypeRepository {
	return &DictTypeRepository{db: db}
}

// ListAll 全部字典类型
func (r *DictTypeRepository) ListAll(ctx context.Context) ([]entity.DictType, error) {
	var list []entity.DictType
	err := r.db.WithContext(ctx).
		Where("is_deleted = 0").
		Order("dict_type ASC").
		Find(&list).Error
	return list, err
}

// FirstByID 根据ID查询
func (r *DictTypeRepository) FirstByID(ctx context.Context, id uint64) (*entity.DictType, error) {
	var t entity.DictType
	err := r.db.WithContext(ctx).
		Where("id = ? AND is_deleted = 0", id).
		First(&t).Error
	return &t, err
}

// FirstByType 根据类型标识查询
func (r *DictTypeRepository) FirstByType(ctx context.Context, dictType string) (*entity.DictType, error) {
	var t entity.DictType
	err := r.db.WithContext(ctx).
		Where("dict_type = ? AND is_deleted = 0", dictType).
		First(&t).Error
	return &t, err
}

// Create 创建
func (r *DictTypeRepository) Create(ctx context.Context, t *entity.DictType) error {
	return r.db.WithContext(ctx).Create(t).Error
}

// UpdateByID 按 map 更新
func (r *DictTypeRepository) UpdateByID(ctx context.Context, id uint64, m map[string]interface{}) error {
	res := r.db.WithContext(ctx).Model(&entity.DictType{}).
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
func (r *DictTypeRepository) DeleteByID(ctx context.Context, id uint64) error {
	res := r.db.WithContext(ctx).Model(&entity.DictType{}).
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

// DictDataRepository 字典数据仓储
type DictDataRepository struct {
	db *gorm.DB
}

func NewDictDataRepository(db *gorm.DB) *DictDataRepository {
	return &DictDataRepository{db: db}
}

// ListByType 某类型下的全部数据项
func (r *DictDataRepository) ListByType(ctx context.Context, dictType string) ([]entity.DictData, error) {
	var list []entity.DictData
	err := r.db.WithContext(ctx).
		Where("dict_type = ? AND is_deleted = 0", dictType).
		Order("dict_sort ASC, id ASC").
		Find(&list).Error
	return list, err
}

// ListAllEnabled 全部启用数据项，缓存全部加载用
func (r *DictDataRepository) ListAllEnabled(ctx context.Context) ([]entity.DictData, error) {
	var list []entity.DictData
	err := r.db.WithContext(ctx).
		Where("is_deleted = 0 AND enabled = 0").
		Order("dict_sort ASC, id ASC").
		Find(&list).Error
	return list, err
}

// FirstByID 根据ID查询
func (r *DictDataRepository) FirstByID(ctx context.Context, id uint64) (*entity.DictData, error) {
	var d entity.DictData
	err := r.db.WithContext(ctx).
		Where("id = ? AND is_deleted = 0", id).
		First(&d).Error
	return &d, err
}

// Create 创建
func (r *DictDataRepository) Create(ctx context.Context, d *entity.DictData) error {
	return r.db.WithContext(ctx).Create(d).Error
}

// UpdateByID 按 map 更新
func (r *DictDataRepository) UpdateByID(ctx context.Context, id uint64, m map[string]interface{}) error {
	res := r.db.WithContext(ctx).Model(&entity.DictData{}).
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
func (r *DictDataRepository) DeleteByID(ctx context.Context, id uint64) error {
	res := r.db.WithContext(ctx).Model(&entity.DictData{}).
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

// DeleteByType 按类型软删除全部数据项，删除类型时级联
func (r *DictDataRepository) DeleteByType(ctx context.Context, dictType string) error {
	return r.db.WithContext(ctx).Model(&entity.DictData{}).
		Where("dict_type = ? AND is_deleted = 0", dictType).
		Update("is_deleted", 1).Error
}
