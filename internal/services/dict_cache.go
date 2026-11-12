package services

import (
	"encoding/json"
	"time"

	"arkos/internal/global"
	"arkos/internal/models/entity"
	"arkos/internal/models/vo"
	"arkos/pkg/utils"
)

// 字典缓存
const (
	dictCacheKeyPrefix = "arkos:dict:" // 缓存键前缀：arkos:dict:{dictType}
	dictCacheTTL       = time.Hour     // 缓存过期时间：1 小时
)

// DictCacheGet 按类型取字典项，Redis 缓存，未命中回源 DB 并回填；
// Redis 不可用时降级直查 DB，接口可用性不受影响
func DictCacheGet(dictType string) ([]vo.DictItemVO, error) {
	key := dictCacheKeyPrefix + dictType
	if raw, err := utils.Get(key); err == nil && raw != "" {
		var items []vo.DictItemVO
		if jErr := json.Unmarshal([]byte(raw), &items); jErr == nil {
			return items, nil
		}
		// 反序列化失败，缓存脏数据视同未命中，走回源覆盖缓存
	}

	// 回源：只取启用中的数据项，按排序值有序
	var rows []entity.DictData
	if err := global.Db.
		Where("dict_type = ? AND is_deleted = 0 AND enabled = 0", dictType).
		Order("dict_sort ASC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]vo.DictItemVO, 0, len(rows))
	for _, r := range rows {
		items = append(items, vo.DictItemVO{
			Label: r.DictLabel, Value: r.DictValue,
			Sort: r.Sort, ListClass: r.ListClass, IsDefault: r.IsDefault == 1,
		})
	}

	// 回填缓存
	if data, mErr := json.Marshal(items); mErr == nil {
		_ = utils.Set(key, string(data), dictCacheTTL)
	}
	return items, nil
}

// DictCacheInvalidate 失效指定类型的缓存，字典增删改后调用；类型标识变更时新旧两个 key 都要失效
func DictCacheInvalidate(dictTypes ...string) {
	keys := make([]string, 0, len(dictTypes))
	for _, t := range dictTypes {
		if t != "" {
			keys = append(keys, dictCacheKeyPrefix+t)
		}
	}
	if len(keys) > 0 {
		_ = utils.PatchDel(keys...)
	}
}

// DictCacheWarmup 启动时预热，把所有启用类型的字典写入 Redis 缓存
func DictCacheWarmup() error {
	var rows []entity.DictData
	if err := global.Db.
		Where("is_deleted = 0 AND enabled = 0").
		Order("dict_sort ASC, id ASC").
		Find(&rows).Error; err != nil {
		return err
	}

	grouped := make(map[string][]vo.DictItemVO)
	for _, r := range rows {
		grouped[r.DictType] = append(grouped[r.DictType], vo.DictItemVO{
			Label: r.DictLabel, Value: r.DictValue,
			Sort: r.Sort, ListClass: r.ListClass, IsDefault: r.IsDefault == 1,
		})
	}
	for dictType, items := range grouped {
		if data, err := json.Marshal(items); err == nil {
			_ = utils.Set(dictCacheKeyPrefix+dictType, string(data), dictCacheTTL)
		}
	}
	global.Log.Infof("[dict] 字典缓存预热完成，共 %d 个类型", len(grouped))
	return nil
}
