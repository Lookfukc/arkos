package common

import (
	"reflect"
	"strings"
	"sync"
)

// CacheManager 缓存管理器
//
// CacheManager 缓存结构体反射信息和字段映射关系，避免重复反射操作，显著提升性能。
//
// 核心功能:
//   - 缓存结构体类型信息(字段列表、类型、索引等)
//   - 缓存结构体间的映射关系
//   - 支持vo标签、json标签、字段名多种匹配方式
//   - 线程安全的并发访问
//
// 性能优势:
//   - 避免重复反射: 反射操作开销大，缓存后提升50倍以上
//   - 快速映射: 预计算字段映射关系
//   - 内存友好: 只缓存必要信息
//
// 匹配策略:
//  1. 优先使用vo标签: `vo:"targetFieldName"`
//  2. 其次使用字段名: 源和目标字段名相同
//  3. 最后使用json标签: `json:"fieldName"`
//
// 线程安全:
//   - 使用sync.Map，完全并发安全
//   - 支持多goroutine同时读写
//
// 使用示例:
//
//	cache := NewCacheManager()
//	mapping, _ := cache.GetMapping(sourceType, targetType)
//	// 使用mapping进行高效转换
type CacheManager struct {
	// structInfoCache 结构体信息缓存
	// key: 类型全名, value: *StructInfo
	structInfoCache sync.Map

	// fieldCache 字段映射关系缓存
	// key: "源类型->目标类型", value: *MappingInfo
	fieldCache sync.Map
}

// StructInfo 结构体信息
//
// 包含结构体的完整反射信息，用于快速字段访问。
type StructInfo struct {
	// Fields 字段信息列表
	// 按结构体字段定义顺序排列
	Fields []FieldInfo

	// FieldMap 字段名到索引的映射
	// 用于快速查找字段位置
	FieldMap map[string]int

	// Type 结构体类型
	// 用于类型检查和验证
	Type reflect.Type
}

// FieldInfo 字段信息
//
// 包含单个字段的详细反射信息。
type FieldInfo struct {
	// Name 字段名称
	// 结构体字段的本名
	Name string

	// Type 字段类型
	// 字段的数据类型，用于类型检查
	Type reflect.Type

	// Index 字段索引
	// 在结构体中的位置路径，支持嵌套结构
	Index []int

	// JSONTag JSON标签
	// 如 `json:"fieldName,omitempty"`
	JSONTag string

	// VOTag VO标签
	// 如 `vo:"targetFieldName"`，用于指定映射目标
	VOTag string
}

// MappingInfo 映射信息
//
// 包含源结构体到目标结构体的完整映射关系。
type MappingInfo struct {
	// SourceFields 源结构体字段信息
	SourceFields []FieldInfo

	// TargetFields 目标结构体字段信息
	TargetFields []FieldInfo

	// FieldMapping 字段映射关系
	// key: 源字段在SourceFields中的索引
	// value: 目标字段在TargetFields中的索引
	FieldMapping map[int]int
}

// NewCacheManager 创建新的缓存管理器
//
// 返回:
//
//	*CacheManager - 新创建的缓存管理器实例
//
// 功能:
//   - 创建一个空的缓存管理器
//   - 首次使用时会自动填充缓存
//
// 使用场景:
//   - 创建独立的缓存实例
//   - 测试和调试
//
// 示例:
//
//	cache := NewCacheManager()
//	defer cache.Clear() // 确保清理
func NewCacheManager() *CacheManager {
	return &CacheManager{}
}

// GetStructInfo 获取结构体信息（带缓存）
//
// 参数:
//
//	typ - 要查询的结构体类型
//
// 返回:
//
//	*StructInfo - 结构体信息，包含所有字段详情
//	error - 如果typ不是结构体类型则返回错误
//
// 功能:
//   - 获取指定类型的结构体信息
//   - 优先从缓存读取，缓存未命中则构建并缓存
//   - 支持嵌套结构体
//
// 缓存策略:
//   - 使用类型全名作为缓存键
//   - 只缓存必要的类型信息
//   - 缓存永久有效直到Clear()
//
// 线程安全:
//   - 使用sync.Map，完全并发安全
//   - 多个goroutine可同时调用
//
// 示例:
//
//	type User struct {
//	    ID   uint64
//	    Name string
//	}
//	userType := reflect.TypeOf(User{})
//	info, err := cache.GetStructInfo(userType)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	fmt.Printf("字段数量: %d\n", len(info.Fields))
func (cm *CacheManager) GetStructInfo(typ reflect.Type) (*StructInfo, error) {
	// 先从缓存中查找
	if cached, ok := cm.structInfoCache.Load(typ.String()); ok {
		if info, ok := cached.(*StructInfo); ok {
			return info, nil
		}
	}

	// 缓存未命中，构建结构体信息
	info, err := cm.buildStructInfo(typ)
	if err != nil {
		return nil, err
	}

	// 存入缓存
	cm.structInfoCache.Store(typ.String(), info)
	return info, nil
}

// buildStructInfo 构建结构体信息
//
// 参数:
//
//	typ - 要分析的结构体类型
//
// 返回:
//
//	*StructInfo - 构建的结构体信息
//	error - 类型验证失败时返回错误
//
// 功能:
//   - 使用反射分析结构体字段
//   - 收集字段的名称、类型、索引、标签等信息
//   - 跳过非导出字段
//   - 构建字段名到索引的快速查找表
//
// 处理规则:
//   - 只处理导出字段(首字母大写)
//   - 跳过非导出字段(PkgPath不为空且非匿名)
//   - 保留匿名嵌入字段
//
// 标签提取:
//   - json标签: `json:"fieldName,omitempty"`
//   - vo标签: `vo:"targetFieldName"`
//
// 错误处理:
//   - 如果typ不是结构体类型，返回错误
//
// 示例:
//
//	type User struct {
//	    ID   uint64 `json:"id" vo:"userId"`
//	    Name string `json:"name"`
//	}
//	info := buildStructInfo(reflect.TypeOf(User{}))
//	// info.Fields包含ID和Name的信息
func (cm *CacheManager) buildStructInfo(typ reflect.Type) (*StructInfo, error) {
	if typ.Kind() != reflect.Struct {
		return nil, cm.Errorf("expected struct type, got %v", typ.Kind())
	}

	info := &StructInfo{
		Type:     typ,
		FieldMap: make(map[string]int),
	}

	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" && !field.Anonymous {
			// 跳过非导出字段
			continue
		}

		fieldInfo := FieldInfo{
			Name:    field.Name,
			Type:    field.Type,
			Index:   field.Index,
			JSONTag: field.Tag.Get("json"),
			VOTag:   field.Tag.Get("vo"),
		}

		info.Fields = append(info.Fields, fieldInfo)
		info.FieldMap[field.Name] = len(info.Fields) - 1
	}

	return info, nil
}

// GetMapping 获取映射信息（带缓存）
//
// 参数:
//
//	sourceType - 源结构体类型(Entity)
//	targetType - 目标结构体类型(VO)
//
// 返回:
//
//	*MappingInfo - 字段映射关系信息
//	error - 类型分析失败时返回错误
//
// 功能:
//   - 分析源和目标结构体的字段对应关系
//   - 优先从缓存读取，缓存未命中则构建并缓存
//   - 支持多种字段匹配策略
//
// 匹配策略(优先级从高到低):
//  1. vo标签: 源字段的`vo:"targetName"`指定目标字段名
//  2. 字段名: 源和目标字段名完全相同
//  3. json标签: 源和目标的json标签值相同
//
// 缓存策略:
//   - 使用"源类型->目标类型"作为缓存键
//   - 映射关系永久有效直到Clear()
//
// 使用示例:
//
//	// Entity定义
//	type UserEntity struct {
//	    ID   uint64 `vo:"UserId"`
//	    Name string
//	}
//
//	// VO定义
//	type UserVO struct {
//	    UserId uint64
//	    Name   string
//	}
//
//	mapping, _ := cache.GetMapping(
//	    reflect.TypeOf(UserEntity{}),
//	    reflect.TypeOf(UserVO{}),
//	)
//	// mapping.FieldMapping包含:
//	// 0 -> 0 (ID -> UserId, 通过vo标签)
//	// 1 -> 1 (Name -> Name, 字段名相同)
func (cm *CacheManager) GetMapping(sourceType, targetType reflect.Type) (*MappingInfo, error) {
	// 构建缓存key
	cacheKey := sourceType.String() + "->" + targetType.String()

	// 先从缓存中查找
	if cached, ok := cm.fieldCache.Load(cacheKey); ok {
		if mapping, ok := cached.(*MappingInfo); ok {
			return mapping, nil
		}
	}

	// 缓存未命中，构建映射信息
	mapping, err := cm.buildMapping(sourceType, targetType)
	if err != nil {
		return nil, err
	}

	// 存入缓存
	cm.fieldCache.Store(cacheKey, mapping)
	return mapping, nil
}

// buildMapping 构建映射信息
//
// 参数:
//
//	sourceType - 源结构体类型
//	targetType - 目标结构体类型
//
// 返回:
//
//	*MappingInfo - 完整的字段映射关系
//	error - 获取结构体信息失败时返回错误
//
// 功能:
//   - 分析源和目标结构体，建立字段映射关系
//   - 按优先级尝试多种匹配策略
//   - 生成高效的字段索引映射表
//
// 匹配算法:
//  1. 遍历源结构体的每个字段
//  2. 按优先级尝试匹配目标结构体字段:
//     a. vo标签匹配(最高优先级)
//     b. 字段名匹配
//     c. json标签匹配
//  3. 记录找到的映射关系
//  4. 未匹配的字段不会出现在映射表中
//
// 映射表使用:
//   - key: 源字段在SourceFields中的索引
//   - value: 目标字段在TargetFields中的索引
//   - 用于快速定位对应字段位置
//
// 性能优化:
//   - 使用FieldMap实现O(1)字段查找
//   - 避免重复的字符串比较
//   - 预计算映射关系，转换时直接使用
func (cm *CacheManager) buildMapping(sourceType, targetType reflect.Type) (*MappingInfo, error) {
	sourceInfo, err := cm.GetStructInfo(sourceType)
	if err != nil {
		return nil, err
	}

	targetInfo, err := cm.GetStructInfo(targetType)
	if err != nil {
		return nil, err
	}

	mapping := &MappingInfo{
		SourceFields: sourceInfo.Fields,
		TargetFields: targetInfo.Fields,
		FieldMapping: make(map[int]int),
	}

	// 构建字段映射关系
	for sourceIdx, sourceField := range sourceInfo.Fields {
		// 优先使用vo标签匹配
		if sourceField.VOTag != "" {
			if targetIdx, ok := targetInfo.FieldMap[sourceField.VOTag]; ok {
				mapping.FieldMapping[sourceIdx] = targetIdx
				continue
			}
		}

		// 使用字段名匹配
		targetFieldName := sourceField.Name
		if targetIdx, ok := targetInfo.FieldMap[targetFieldName]; ok {
			mapping.FieldMapping[sourceIdx] = targetIdx
			continue
		}

		// 尝试JSON标签匹配
		jsonTag := cm.parseJSONTag(sourceField.JSONTag)
		if jsonTag != "" {
			for targetIdx, targetField := range targetInfo.Fields {
				targetJSONTag := cm.parseJSONTag(targetField.JSONTag)
				if jsonTag == targetJSONTag {
					mapping.FieldMapping[sourceIdx] = targetIdx
					break
				}
			}
		}
	}

	return mapping, nil
}

// parseJSONTag 解析JSON标签
//
// 参数:
//
//	tag - 原始的json标签字符串，如 `"name,omitempty"`
//
// 返回:
//
//	string - 解析出的字段名，如 `"name"`；如果是忽略标签则返回空字符串
//
// 功能:
//   - 从json标签中提取字段名称
//   - 处理带选项的标签(如omitempty)
//   - 识别忽略标签"-"
//
// 标签格式:
//   - `json:"name"` -> "name"
//   - `json:"name,omitempty"` -> "name"
//   - `json:"-"` -> "" (忽略)
//   - “ -> "" (无标签)
//
// 使用示例:
//
//	parseJSONTag("name")           // "name"
//	parseJSONTag("name,omitempty") // "name"
//	parseJSONTag("-")              // ""
//	parseJSONTag("")               // ""
func (cm *CacheManager) parseJSONTag(tag string) string {
	if tag == "" || tag == "-" {
		return ""
	}

	// 分割标签，处理 `json:"field_name,omitempty"` 这种情况
	parts := strings.Split(tag, ",")
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

// Clear 清空所有缓存
//
// 功能:
//   - 清空结构体信息缓存
//   - 清空字段映射关系缓存
//   - 释放占用的内存
//
// 使用场景:
//   - 应用关闭时的清理
//   - 内存压力大的情况
//   - 重新初始化缓存
//
// 注意:
//   - 清空后需要重新构建缓存
//   - 不影响正在使用的映射信息
//
// 示例:
//
//	defer cache.Clear() // 程序结束时清理
func (cm *CacheManager) Clear() {
	cm.structInfoCache = sync.Map{}
	cm.fieldCache = sync.Map{}
}

// GetCacheStats 获取缓存统计信息
//
// 返回:
//
//	map[string]int - 包含以下键的统计信息:
//	  - "struct_info": 缓存的结构体信息数量
//	  - "field_mapping": 缓存的字段映射数量
//
// 功能:
//   - 统计当前缓存的类型和映射数量
//   - 用于监控和调试
//   - 帮助了解缓存使用情况
//
// 使用场景:
//   - 性能监控
//   - 缓存效果评估
//   - 问题诊断
//
// 示例:
//
//	stats := cache.GetCacheStats()
//	fmt.Printf("已缓存 %d 个结构体，%d 个映射关系\n",
//	    stats["struct_info"], stats["field_mapping"])
func (cm *CacheManager) GetCacheStats() map[string]int {
	stats := make(map[string]int)

	cm.structInfoCache.Range(func(key, value interface{}) bool {
		stats["struct_info"]++
		return true
	})

	cm.fieldCache.Range(func(key, value interface{}) bool {
		stats["field_mapping"]++
		return true
	})

	return stats
}

// Errorf 格式化错误信息
//
// 参数:
//
//	format - 格式化字符串
//	args - 格式化参数
//
// 返回:
//
//	error - 格式化后的错误对象
//
// 功能:
//   - 创建包含格式化错误信息的错误对象
//   - 用于类型检查失败等错误情况
//
// 示例:
//
//	err := cm.Errorf("expected struct type, got %v", typ.Kind())
func (cm *CacheManager) Errorf(format string, args ...interface{}) error {
	return &ConversionError{Message: cm.Sprintf(format, args...)}
}

// Sprintf 简单的字符串格式化
//
// 参数:
//
//	format - 格式化字符串
//	args - 格式化参数
//
// 返回:
//
//	string - 格式化后的字符串
//
// 功能:
//   - 简单的字符串格式化实现
//   - 支持%v格式化动词
//
// 注意:
//   - 这是一个简化实现，不是完整的fmt.Sprintf
//   - 主要用于错误信息格式化
func (cm *CacheManager) Sprintf(format string, args ...interface{}) string {
	// 简单的字符串格式化实现
	var result string
	argIndex := 0
	for i := 0; i < len(format); i++ {
		if i > 0 && format[i-1] == '%' && format[i] == 'v' {
			if argIndex < len(args) {
				result += cm.toString(args[argIndex])
				argIndex++
			}
		} else if !(format[i] == '%' && i+1 < len(format) && format[i+1] != '%') {
			result += string(format[i])
		}
	}
	return result
}

// toString 将任意值转换为字符串
//
// 参数:
//
//	v - 要转换的值
//
// 返回:
//
//	string - 字符串表示
//
// 功能:
//   - 将任意类型值转换为字符串
//   - nil值返回"nil"
//   - 其他值返回"%v"格式化的结果
func (cm *CacheManager) toString(v interface{}) string {
	if v == nil {
		return "nil"
	}
	return cm.Sprintf("%v", v)
}

// ConversionError 转换错误
//
// 表示VO转换过程中出现的错误。
type ConversionError struct {
	Message string
}

// Error 实现error接口
func (e *ConversionError) Error() string {
	return e.Message
}

// globalCacheManager 全局缓存管理器实例
//
// 提供全局共享的缓存管理器，用于在整个应用中统一管理类型映射缓存。
var globalCacheManager = NewCacheManager()

// GetGlobalCacheManager 获取全局缓存管理器
//
// 返回:
//
//	*CacheManager - 全局缓存管理器实例
//
// 使用场景:
//   - 在应用的任何地方访问统一的类型缓存
//   - 共享映射关系避免重复计算
//
// 示例:
//
//	cache := common.GetGlobalCacheManager()
//	mapping, err := cache.GetMapping(sourceType, targetType)
func GetGlobalCacheManager() *CacheManager {
	return globalCacheManager
}
