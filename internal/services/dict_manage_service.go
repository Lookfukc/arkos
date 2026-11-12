package services

import (
	"context"
	"errors"

	"arkos/internal/global"
	"arkos/internal/models/dto"
	"arkos/internal/models/entity"
	"arkos/internal/models/vo"
	"arkos/internal/repositories"
	"arkos/pkg/common"

	"gorm.io/gorm"
)

// DictManageService 字典管理
type DictManageService struct {
	typeRepo repositories.DictTypeRepository
	dataRepo repositories.DictDataRepository
}

func NewDictManageService(
	typeRepo *repositories.DictTypeRepository,
	dataRepo *repositories.DictDataRepository,
) *DictManageService {
	return &DictManageService{*typeRepo, *dataRepo}
}

// ---- 字典类型 ----

// TypeList 全部类型
func (s *DictManageService) TypeList(ctx context.Context) ([]entity.DictType, error) {
	return s.typeRepo.ListAll(ctx)
}

// TypeCreate 新增类型：通过dict_type 查重
func (s *DictManageService) TypeCreate(ctx context.Context, req *dto.DictTypeSaveDTO) error {
	if err := s.checkTypeUnused(ctx, req.DictType, 0); err != nil {
		return err
	}
	t := common.Convert[dto.DictTypeSaveDTO, entity.DictType](req)
	return s.typeRepo.Create(ctx, t)
}

// TypeUpdate 编辑类型
func (s *DictManageService) TypeUpdate(ctx context.Context, req *dto.DictTypeSaveDTO) error {
	if req.ID == 0 {
		return errors.New("缺少类型ID")
	}
	t, err := s.typeRepo.FirstByID(ctx, req.ID)
	if err != nil {
		return err
	}
	if t.DictType != req.DictType {
		if entity.BuiltinDictTypes[t.DictType] {
			return errors.New("内置字典类型的标识不可修改")
		}
		if err := s.checkTypeUnused(ctx, req.DictType, req.ID); err != nil {
			return err
		}
	}
	m := map[string]interface{}{"dict_name": req.DictName, "enabled": req.Enabled, "remark": req.Remark}
	if t.DictType != req.DictType {
		m["dict_type"] = req.DictType
		// 数据项跟随迁移到新类型标识
		if err := global.Db.Model(&entity.DictData{}).
			Where("dict_type = ? AND is_deleted = 0", t.DictType).
			Update("dict_type", req.DictType).Error; err != nil {
			return err
		}
	}
	if err := s.typeRepo.UpdateByID(ctx, req.ID, m); err != nil {
		return err
	}
	// 新旧标识的缓存都要失效，数据项可能已迁移到新标识
	DictCacheInvalidate(t.DictType, req.DictType)
	return nil
}

// TypeDelete 删除类型
func (s *DictManageService) TypeDelete(ctx context.Context, id uint64) error {
	t, err := s.typeRepo.FirstByID(ctx, id)
	if err != nil {
		return err
	}
	if entity.BuiltinDictTypes[t.DictType] {
		return errors.New("内置字典类型不可删除")
	}
	if err := s.typeRepo.DeleteByID(ctx, id); err != nil {
		return err
	}
	if err := s.dataRepo.DeleteByType(ctx, t.DictType); err != nil {
		return err
	}
	DictCacheInvalidate(t.DictType)
	return nil
}

// ---- 字典数据项 ----

// DataList 某类型下的全部数据项
func (s *DictManageService) DataList(ctx context.Context, dictType string) ([]entity.DictData, error) {
	return s.dataRepo.ListByType(ctx, dictType)
}

// DataCreate 新增数据项，类型必须存在；同类型下 value 查重
func (s *DictManageService) DataCreate(ctx context.Context, req *dto.DictDataSaveDTO) error {
	if _, err := s.typeRepo.FirstByType(ctx, req.DictType); err != nil {
		return errors.New("字典类型不存在")
	}
	if err := s.checkDataValueUnused(ctx, req.DictType, req.DictValue, 0); err != nil {
		return err
	}
	d := common.Convert[dto.DictDataSaveDTO, entity.DictData](req)
	if err := s.dataRepo.Create(ctx, d); err != nil {
		return err
	}
	DictCacheInvalidate(req.DictType)
	return nil
}

// DataUpdate 编辑数据项
func (s *DictManageService) DataUpdate(ctx context.Context, req *dto.DictDataSaveDTO) error {
	if req.ID == 0 {
		return errors.New("缺少数据项ID")
	}
	d, err := s.dataRepo.FirstByID(ctx, req.ID)
	if err != nil {
		return err
	}
	if d.DictValue != req.DictValue || d.DictType != req.DictType {
		if err := s.checkDataValueUnused(ctx, req.DictType, req.DictValue, req.ID); err != nil {
			return err
		}
	}
	if _, err := s.typeRepo.FirstByType(ctx, req.DictType); err != nil {
		return errors.New("字典类型不存在")
	}
	m := map[string]interface{}{
		"dict_type": req.DictType, "dict_label": req.DictLabel, "dict_value": req.DictValue,
		"dict_sort": req.Sort, "list_class": req.ListClass, "is_default": req.IsDefault,
		"enabled": req.Enabled, "remark": req.Remark,
	}
	if err := s.dataRepo.UpdateByID(ctx, req.ID, m); err != nil {
		return err
	}
	// 数据项可能被挪到新类型，新旧类型的缓存都失效
	DictCacheInvalidate(req.DictType, d.DictType)
	return nil
}

// DataDelete 删除数据项，失效所属类型缓存
func (s *DictManageService) DataDelete(ctx context.Context, id uint64) error {
	d, err := s.dataRepo.FirstByID(ctx, id)
	if err != nil {
		return err
	}
	if err := s.dataRepo.DeleteByID(ctx, id); err != nil {
		return err
	}
	DictCacheInvalidate(d.DictType)
	return nil
}

// ValuesByType 按类型取字典项，Redis 缓存，未命中回源 DB，登录即可调用
func (s *DictManageService) ValuesByType(dictType string) ([]vo.DictItemVO, error) {
	return DictCacheGet(dictType)
}

// checkTypeUnused dict_type 查重，软删模型下 service 层判重
func (s *DictManageService) checkTypeUnused(ctx context.Context, dictType string, excludeID uint64) error {
	t, err := s.typeRepo.FirstByType(ctx, dictType)
	if err == nil {
		if t.ID != excludeID {
			return errors.New("字典类型标识已存在")
		}
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return nil
}

// checkDataValueUnused 同类型下 dict_value 查重
func (s *DictManageService) checkDataValueUnused(ctx context.Context, dictType, value string, excludeID uint64) error {
	var cnt int64
	err := global.Db.Model(&entity.DictData{}).
		Where("dict_type = ? AND dict_value = ? AND is_deleted = 0 AND id <> ?", dictType, value, excludeID).
		Count(&cnt).Error
	if err != nil {
		return err
	}
	if cnt > 0 {
		return errors.New("该类型下已存在相同的字典值")
	}
	return nil
}
