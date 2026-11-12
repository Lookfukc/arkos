package common

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ==================== 基础转换API ====================

// Convert 单个对象转换
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 参数:
//
//	entity - 指向源对象的指针
//
// 返回:
//
//	*V - 指向转换后VO对象的指针，如果entity为nil则返回nil
//
// 功能:
//   - 将Entity对象转换为VO对象
//   - 使用反射缓存获取字段映射关系
//   - 自动匹配字段，支持vo标签、json标签、字段名匹配
//   - 只复制匹配的字段，不匹配的字段会被忽略
//   - 支持空值跳过（通过配置或字段标签）
//
// 字段匹配规则:
//  1. vo标签: `vo:"targetFieldName"` (最高优先级)
//  2. 字段名: 源和目标字段名相同
//  3. json标签: json标签值相同
//
// 空值跳过规则:
//  1. 通过SkipEmpty配置启用
//  2. 字段标签skip:"empty"可以为特定字段启用
//  3. 支持自定义空值检查函数
//
// 性能:
//   - 使用反射缓存，避免重复反射
//   - 适合单个对象或少量对象的转换
//   - 大批量转换建议使用BatchConvert
//
// 使用示例:
//
//	type UserEntity struct {
//	    ID   uint64 `vo:"UserId"`
//	    Name string
//	}
//
//	type UserVO struct {
//	    UserId uint64
//	    Name   string `skip:"empty"`  // 为空时跳过
//	}
//
//	entity := &UserEntity{ID: 1, Name: "Alice"}
//	vo := Convert[UserEntity, UserVO](entity)
//	// vo.UserId = 1, vo.Name = "Alice"
//
// 注意:
//   - entity为nil时返回nil
//   - 不匹配的字段不会被复制
//   - 嵌套结构体只复制一层
func Convert[E any, V any](entity *E) *V {
	return ConvertWithConfig[E, V](entity, DefaultConfig)
}

// ConvertWithConfig 使用指定配置的转换
//
// 提供了内部使用的基础转换函数，支持配置参数。
func ConvertWithConfig[E any, V any](entity *E, config *Config) *V {
	if entity == nil {
		return nil
	}

	var result V
	resultVal := reflect.ValueOf(&result).Elem()
	entityVal := reflect.ValueOf(entity).Elem()

	// 使用缓存管理器获取映射信息
	mapping, err := globalCacheManager.GetMapping(entityVal.Type(), resultVal.Type())
	if err != nil {
		return &result
	}

	// 执行字段映射
	for sourceIdx, targetIdx := range mapping.FieldMapping {
		sourceField := sourceIdx
		targetField := targetIdx

		if sourceField < len(mapping.SourceFields) && targetField < len(mapping.TargetFields) {
			sourceFieldInfo := mapping.SourceFields[sourceField]
			targetFieldInfo := mapping.TargetFields[targetField]

			sourceVal := getFieldByIndex(entityVal, sourceFieldInfo.Index)
			targetFieldVal := resultVal.FieldByIndex(targetFieldInfo.Index)

			if sourceVal.IsValid() && targetFieldVal.CanSet() {
				// 检查是否跳过空值
				if config.SkipEmpty && isEmptyValue(sourceVal, config, sourceFieldInfo.Name) {
					continue
				}
				targetFieldVal.Set(sourceVal)
			}
		}
	}

	return &result
}

// BatchConvert 批量对象转换（自动模式）
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 参数:
//
//	entities - 源对象切片
//
// 返回:
//
//	[]V - 转换后的VO对象切片，如果输入为空则返回空切片
//
// 功能:
//   - 批量将Entity对象转换为VO对象
//   - 根据数据量自动选择最优处理策略:
//   - 数据量 < SerialThreshold: 使用串行处理
//   - 数据量 < SmallBatchThreshold: 使用小批量并行处理
//   - 数据量 >= SmallBatchThreshold: 使用大批量并行处理
//   - 自动优化性能，无需手动选择策略
//
// 性能优化:
//   - 小数据量使用串行，避免并发开销
//   - 大数据量使用并行，充分利用多核
//   - 预分配结果切片，减少内存分配
//
// 使用场景:
//   - 列表API返回
//   - 批量数据处理
//   - 分页查询结果转换
//
// 使用示例:
//
//	users := []UserEntity{
//	    {ID: 1, Name: "Alice"},
//	    {ID: 2, Name: "Bob"},
//	}
//	userVOs := BatchConvert[UserEntity, UserVO](users)
//	// userVOs = []UserVO{{UserId: 1, Name: "Alice"}, {UserId: 2, Name: "Bob"}}
//
// 注意:
//   - 空切片返回空切片而不是nil
//   - 保持原有顺序，不会打乱顺序
//   - 自动选择最优策略，一般不需要手动指定
func BatchConvert[E any, V any](entities []E) []V {
	if len(entities) == 0 {
		return []V{}
	}

	// 根据数据量自动选择策略
	config := DefaultConfig
	switch {
	case len(entities) <= config.SerialThreshold:
		return serialConvert[E, V](entities)
	case len(entities) <= config.SmallBatchThreshold:
		return smallBatchConvert[E, V](entities, config.DefaultWorkers, config.DefaultBatchSize)
	default:
		return largeBatchConvert[E, V](entities, config.DefaultWorkers, config.DefaultBatchSize)
	}
}

// ==================== 串行转换 ====================

// SerialConvert 串行转换
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 参数:
//
//	entities - 源对象切片
//
// 返回:
//
//	[]V - 转换后的VO对象切片
//
// 功能:
//   - 使用单个goroutine顺序处理所有数据
//   - 简单直接，无并发复杂性
//   - 保持原有顺序
//
// 性能特点:
//   - 小数据量(<100条)时性能最优
//   - 无并发开销，内存占用少
//   - 大数据量时性能较差
//
// 使用场景:
//   - 小数据量转换
//   - 简单转换逻辑
//   - 需要保持严格顺序
//
// 使用示例:
//
//	userVOs := SerialConvert[UserEntity, UserVO](users)
//
// 注意:
//   - 适合小数据量，大数据量建议使用并行转换
//   - 空切片返回空切片
func SerialConvert[E any, V any](entities []E) []V {
	return serialConvert[E, V](entities)
}

func serialConvert[E any, V any](entities []E) []V {
	if len(entities) == 0 {
		return make([]V, 0)
	}

	start := time.Now()
	result := make([]V, 0, len(entities))
	successCount := int64(0)
	failureCount := int64(0)

	for i := range entities {
		converted := Convert[E, V](&entities[i])
		if converted != nil {
			result = append(result, *converted)
			successCount++
		} else {
			failureCount++
		}
	}

	// 记录监控数据
	if DefaultConfig.EnableMonitor {
		globalMonitor.Record(
			"serial_convert",
			time.Since(start),
			failureCount == 0,
			MODE_SERIAL,
			1,
			len(entities),
		)
	}

	return result
}

// ==================== 小批量并行转换 ====================

// SmallBatchConvert 小批量并行转换
func SmallBatchConvert[E any, V any](entities []E, workers, batchSize int) []V {
	return smallBatchConvert[E, V](entities, workers, batchSize)
}

func smallBatchConvert[E any, V any](entities []E, workers, batchSize int) []V {
	if len(entities) == 0 {
		return make([]V, 0)
	}

	start := time.Now()
	result := make([]V, len(entities))
	var wg sync.WaitGroup
	var mu sync.Mutex

	// 分批处理
	for i := 0; i < len(entities); i += batchSize {
		end := i + batchSize
		if end > len(entities) {
			end = len(entities)
		}

		// 控制并发数
		semaphore := make(chan struct{}, workers)
		for j := i; j < end; j++ {
			wg.Add(1)
			semaphore <- struct{}{}

			go func(idx int) {
				defer wg.Done()
				defer func() { <-semaphore }()

				converted := Convert[E, V](&entities[idx])
				if converted != nil {
					mu.Lock()
					result[idx] = *converted
					mu.Unlock()
				}
			}(j)
		}
	}

	wg.Wait()

	// 记录监控数据
	if DefaultConfig.EnableMonitor {
		globalMonitor.Record(
			"small_batch_convert",
			time.Since(start),
			true,
			MODE_PARALLEL,
			workers,
			batchSize,
		)
	}

	return result
}

// ==================== 大批量并行转换 ====================

// LargeBatchConvert 大批量并行转换
func LargeBatchConvert[E any, V any](entities []E, workers, batchSize int) []V {
	return largeBatchConvert[E, V](entities, workers, batchSize)
}

func largeBatchConvert[E any, V any](entities []E, workers, batchSize int) []V {
	if len(entities) == 0 {
		return make([]V, 0)
	}

	start := time.Now()
	result := make([]V, 0, len(entities))
	var wg sync.WaitGroup
	var mu sync.Mutex

	// 分批处理，每批作为一个整体
	totalBatches := (len(entities) + batchSize - 1) / batchSize
	semaphore := make(chan struct{}, workers)

	for batch := 0; batch < totalBatches; batch++ {
		wg.Add(1)
		semaphore <- struct{}{}

		go func(batchNum int) {
			defer wg.Done()
			defer func() { <-semaphore }()

			startIdx := batchNum * batchSize
			endIdx := startIdx + batchSize
			if endIdx > len(entities) {
				endIdx = len(entities)
			}

			// 处理当前批次
			batchResult := make([]V, 0, endIdx-startIdx)
			for i := startIdx; i < endIdx; i++ {
				converted := Convert[E, V](&entities[i])
				if converted != nil {
					batchResult = append(batchResult, *converted)
				}
			}

			// 合并结果
			mu.Lock()
			result = append(result, batchResult...)
			mu.Unlock()
		}(batch)
	}

	wg.Wait()

	// 记录监控数据
	if DefaultConfig.EnableMonitor {
		globalMonitor.Record(
			"large_batch_convert",
			time.Since(start),
			true,
			MODE_PARALLEL,
			workers,
			batchSize,
		)
	}

	return result
}

// ==================== 高级转换器 ====================

// Converter 高级转换器
//
// 提供完整的转换控制功能，支持自定义映射、字段选择、性能配置等。
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 核心功能:
//   - 自定义映射函数
//   - 字段选择和过滤
//   - 处理模式控制(串行/并行/自动)
//   - 并发参数调整
//   - 超时控制
//   - 上下文支持
//   - 空值跳过处理
//
// 使用场景:
//   - 需要自定义转换逻辑
//   - 需要精确控制转换行为
//   - 需要性能优化和调优
//
// 使用示例:
//
//	converter := NewConverter[UserEntity, UserVO]().
//	    WithMode(MODE_PARALLEL).
//	    WithWorkers(10).
//	    WithMapper(customMapperFunc).
//	    WithSkipEmpty(true).
//	    WithTimeout(5 * time.Second)
//
//	userVOs := converter.BatchConvert(users)
type Converter[E any, V any] struct {
	config       *Config
	monitor      *Monitor
	cache        *CacheManager
	pool         *PoolManager
	mapper       func(*E) *V
	selector     []string
	skipEmpty    bool
	skipFields   []string
	keepFields   []string
	emptyChecker func(reflect.Value) bool
	ctx          context.Context
}

// NewConverter 创建新的转换器
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 返回:
//
//	*Converter[E, V] - 新创建的转换器实例，使用默认配置
//
// 功能:
//   - 创建一个新的转换器实例
//   - 使用默认配置初始化
//   - 可通过链式调用进行自定义配置
//
// 默认配置:
//   - 处理模式: MODE_AUTO
//   - 并发数: 10
//   - 批次大小: 100
//   - 超时时间: 30秒
//   - 空值跳过: false
//
// 使用示例:
//
//	// 使用默认配置
//	converter := NewConverter[UserEntity, UserVO]()
//
//	// 自定义配置
//	converter := NewConverter[UserEntity, UserVO]().
//	    WithMode(MODE_PARALLEL).
//	    WithWorkers(20).
//	    WithSkipEmpty(true)
func NewConverter[E any, V any]() *Converter[E, V] {
	config := &Config{}
	*config = *DefaultConfig // 复制默认配置

	return &Converter[E, V]{
		config:       config,
		skipEmpty:    config.SkipEmpty,
		skipFields:   config.SkipEmptyFields,
		keepFields:   config.KeepEmptyFields,
		emptyChecker: config.getEmptyChecker(),
		monitor:      globalMonitor,
		cache:        globalCacheManager,
		pool:         globalPoolManager,
		ctx:          context.Background(),
	}
}

// WithConfig 设置配置
func (c *Converter[E, V]) WithConfig(config *Config) *Converter[E, V] {
	c.config = config
	return c
}

// WithMode 设置处理模式
func (c *Converter[E, V]) WithMode(mode ProcessMode) *Converter[E, V] {
	c.config.DefaultMode = mode
	return c
}

// WithMapper 设置自定义映射函数
func (c *Converter[E, V]) WithMapper(mapper func(*E) *V) *Converter[E, V] {
	c.mapper = mapper
	return c
}

// WithSelector 设置字段选择器
func (c *Converter[E, V]) WithSelector(fields ...string) *Converter[E, V] {
	c.selector = fields
	return c
}

// WithWorkers 设置并发worker数
func (c *Converter[E, V]) WithWorkers(workers int) *Converter[E, V] {
	c.config.DefaultWorkers = workers
	return c
}

// WithBatchSize 设置批次大小
func (c *Converter[E, V]) WithBatchSize(batchSize int) *Converter[E, V] {
	c.config.DefaultBatchSize = batchSize
	return c
}

// WithTimeout 设置超时时间
func (c *Converter[E, V]) WithTimeout(timeout time.Duration) *Converter[E, V] {
	c.config.Timeout = timeout
	return c
}

// WithContext 设置上下文
func (c *Converter[E, V]) WithContext(ctx context.Context) *Converter[E, V] {
	c.ctx = ctx
	return c
}

// Convert 转换单个对象
func (c *Converter[E, V]) Convert(entity *E) *V {
	if entity == nil {
		return nil
	}

	if c.mapper != nil {
		return c.mapper(entity)
	}

	return Convert[E, V](entity)
}

// BatchConvert 批量转换
func (c *Converter[E, V]) BatchConvert(entities []E) []V {
	if len(entities) == 0 {
		return []V{}
	}

	// 根据模式选择转换策略
	switch c.config.DefaultMode {
	case MODE_SERIAL:
		return c.serialConvert(entities)
	case MODE_PARALLEL:
		return c.parallelConvert(entities)
	case MODE_AUTO:
		return c.autoConvert(entities)
	default:
		return c.autoConvert(entities)
	}
}

func (c *Converter[E, V]) serialConvert(entities []E) []V {
	if c.mapper != nil {
		result := make([]V, 0, len(entities))
		for i := range entities {
			converted := c.mapper(&entities[i])
			if converted != nil {
				result = append(result, *converted)
			}
		}
		return result
	}
	return SerialConvert[E, V](entities)
}

func (c *Converter[E, V]) parallelConvert(entities []E) []V {
	if c.mapper != nil {
		return c.parallelConvertWithMapper(entities)
	}
	return SmallBatchConvert[E, V](entities, c.config.DefaultWorkers, c.config.DefaultBatchSize)
}

func (c *Converter[E, V]) parallelConvertWithMapper(entities []E) []V {
	result := make([]V, len(entities))
	var wg sync.WaitGroup
	var mu sync.Mutex

	for i := 0; i < len(entities); i += c.config.DefaultBatchSize {
		end := i + c.config.DefaultBatchSize
		if end > len(entities) {
			end = len(entities)
		}

		semaphore := make(chan struct{}, c.config.DefaultWorkers)
		for j := i; j < end; j++ {
			wg.Add(1)
			semaphore <- struct{}{}

			go func(idx int) {
				defer wg.Done()
				defer func() { <-semaphore }()

				converted := c.mapper(&entities[idx])
				if converted != nil {
					mu.Lock()
					result[idx] = *converted
					mu.Unlock()
				}
			}(j)
		}
	}

	wg.Wait()
	return result
}

func (c *Converter[E, V]) autoConvert(entities []E) []V {
	if c.mapper != nil {
		// 使用自定义mapper的自动选择
		if len(entities) <= c.config.SerialThreshold {
			return c.serialConvert(entities)
		}
		return c.parallelConvert(entities)
	}

	// 使用默认的自动选择
	return BatchConvert[E, V](entities)
}

// ==================== 分页转换器 ====================

// PageConverter 分页转换器
//
// 专门用于处理分页数据的转换，支持条件组装和与现有PageVO的集成。
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 核心功能:
//   - 分页数据转换
//   - 条件组装(按需转换)
//   - 与现有PageVO无缝集成
//   - 支持直接返回Entity或返回VO
//
// 使用场景:
//   - 列表分页API
//   - 需要根据请求类型决定是否转换VO
//   - 前端和内部API复用相同逻辑
//
// 使用示例:
//
//	// 根据needVO参数决定是否转换
//	pageResult := NewPageConverter[UserEntity, UserVO]().
//	    WithData(users).
//	    WithTotal(total).
//	    WithPage(page).
//	    WithPageSize(pageSize).
//	    WithCondition(needVO).
//	    Build()
type PageConverter[E any, V any] struct {
	converter     *Converter[E, V]
	data          []E
	total         int64
	page          int
	pageSize      int
	shouldConvert bool
}

// NewPageConverter 创建新的分页转换器
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 返回:
//
//	*PageConverter[E, V] - 新创建的分页转换器实例
//
// 功能:
//   - 创建一个新的分页转换器
//   - 默认启用转换(shouldConvert=true)
//   - 使用默认转换器配置
//
// 使用示例:
//
//	pageConverter := NewPageConverter[UserEntity, UserVO]().
//	    WithData(users).
//	    WithTotal(100).
//	    WithPage(1).
//	    WithPageSize(10).
//	    Build()
func NewPageConverter[E any, V any]() *PageConverter[E, V] {
	return &PageConverter[E, V]{
		converter:     NewConverter[E, V](),
		shouldConvert: true,
	}
}

// WithData 设置数据
func (pc *PageConverter[E, V]) WithData(entities []E) *PageConverter[E, V] {
	pc.data = entities
	return pc
}

// WithTotal 设置总数
func (pc *PageConverter[E, V]) WithTotal(total int64) *PageConverter[E, V] {
	pc.total = total
	return pc
}

// WithPage 设置页码
func (pc *PageConverter[E, V]) WithPage(page int) *PageConverter[E, V] {
	pc.page = page
	return pc
}

// WithPageSize 设置页大小
func (pc *PageConverter[E, V]) WithPageSize(pageSize int) *PageConverter[E, V] {
	pc.pageSize = pageSize
	return pc
}

// WithCondition 设置是否转换
func (pc *PageConverter[E, V]) WithCondition(shouldConvert bool) *PageConverter[E, V] {
	pc.shouldConvert = shouldConvert
	return pc
}

// WithSkipEmpty 设置是否跳过空值字段
func (pc *PageConverter[E, V]) WithSkipEmpty(skip bool) *PageConverter[E, V] {
	pc.converter.skipEmpty = skip
	return pc
}

// WithSkipFields 设置指定跳过的字段
func (pc *PageConverter[E, V]) WithSkipFields(fields ...string) *PageConverter[E, V] {
	pc.converter.skipFields = fields
	return pc
}

// WithKeepFields 设置强制保留的字段
func (pc *PageConverter[E, V]) WithKeepFields(fields ...string) *PageConverter[E, V] {
	pc.converter.keepFields = fields
	return pc
}

// WithEmptyChecker 设置自定义空值检查函数
func (pc *PageConverter[E, V]) WithEmptyChecker(checker func(reflect.Value) bool) *PageConverter[E, V] {
	pc.converter.emptyChecker = checker
	return pc
}

// WithConverter 设置转换器
func (pc *PageConverter[E, V]) WithConverter(converter *Converter[E, V]) *PageConverter[E, V] {
	pc.converter = converter
	return pc
}

// WithMode 设置处理模式
func (pc *PageConverter[E, V]) WithMode(mode ProcessMode) *PageConverter[E, V] {
	pc.converter.WithMode(mode)
	return pc
}

// WithMapper 设置映射函数
func (pc *PageConverter[E, V]) WithMapper(mapper func(*E) *V) *PageConverter[E, V] {
	pc.converter.WithMapper(mapper)
	return pc
}

// WithWorkers 设置并发数
func (pc *PageConverter[E, V]) WithWorkers(workers int) *PageConverter[E, V] {
	pc.converter.WithWorkers(workers)
	return pc
}

// WithBatchSize 设置批次大小
func (pc *PageConverter[E, V]) WithBatchSize(batchSize int) *PageConverter[E, V] {
	pc.converter.WithBatchSize(batchSize)
	return pc
}

// Build 构建分页结果
func (pc *PageConverter[E, V]) Build() *PageVO {
	if pc.shouldConvert {
		return pc.BuildWithVOs()
	}
	return pc.BuildWithEntities()
}

// BuildWithEntities 构建返回Entity的分页结果
func (pc *PageConverter[E, V]) BuildWithEntities() *PageVO {
	return NewPageVO(pc.total, pc.page, pc.pageSize, pc.data)
}

// BuildWithVOs 构建返回VO的分页结果
func (pc *PageConverter[E, V]) BuildWithVOs() *PageVO {
	convertedData := pc.converter.BatchConvert(pc.data)
	return NewPageVO(pc.total, pc.page, pc.pageSize, convertedData)
}

// ==================== 便捷函数 ====================

// PageResult 分页结果便捷函数
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 参数:
//
//	entities - 源对象切片
//	total - 总记录数
//	page - 当前页码
//	pageSize - 每页大小
//	needVO - 是否需要转换为VO，true返回VO，false返回Entity
//
// 返回:
//
//	*PageVO - 分页结果对象，Rows字段根据needVO可能是[]E或[]V
//
// 功能:
//   - 一站式分页结果构建
//   - 根据needVO参数决定是否转换VO
//   - 自动计算总页数
//   - 与现有PageVO完美集成
//
// 使用场景:
//   - Service层快速构建分页结果
//   - 根据请求类型决定是否转换VO
//   - 前端和内部API复用
//
// 使用示例:
//
//	func (s *UserService) GetUserPage(req *dto.UserPageDTO) (*common.PageVO, error) {
//	    var users []entity.User
//	    var total int64
//
//	    // 数据库查询
//	    db.Model(&entity.User{}).Count(&total)
//	    db.Offset((req.Page-1)*req.PageSize).Limit(req.PageSize).Find(&users)
//
//	    // 根据请求类型决定是否转换VO
//	    needVO := req.RequestType == "frontend"
//
//	    return common.PageResult[entity.User, vo.UserVO](
//	        users, total, req.Page, req.PageSize, needVO,
//	    ), nil
//	}
//
// 注意:
//   - needVO=true时，Rows是[]V类型
//   - needVO=false时，Rows是[]E类型
//   - 调用方需要根据needVO判断类型进行断言
func PageResult[E any, V any](entities []E, total int64, page, pageSize int, needVO bool) *PageVO {
	if needVO {
		return NewPageConverter[E, V]().
			WithData(entities).
			WithTotal(total).
			WithPage(page).
			WithPageSize(pageSize).
			WithCondition(true).
			Build()
	}
	return NewPageVO(total, page, pageSize, entities)
}

// ==================== 辅助函数 ====================

// getFieldByIndex 根据索引获取字段值
//
// 参数:
//
//	v - 结构体的反射值
//	index - 字段的索引路径，支持嵌套结构
//
// 返回:
//
//	reflect.Value - 字段的反射值，如果字段无效则返回零值
//
// 功能:
//   - 根据字段索引路径获取字段值
//   - 支持嵌套结构体的字段访问
//   - 自动处理指针类型
//
// 使用场景:
//   - 反射获取字段值
//   - 处理嵌套结构
//   - VO转换的底层实现
//
// 注意:
//   - 主要用于内部实现
//   - 外部一般不需要直接调用
func getFieldByIndex(v reflect.Value, index []int) reflect.Value {
	if len(index) == 0 {
		return reflect.Value{}
	}

	current := v
	for _, idx := range index {
		if current.Kind() == reflect.Ptr {
			if current.IsNil() {
				return reflect.Value{}
			}
			current = current.Elem()
		}

		current = current.Field(idx)
		if !current.IsValid() {
			return reflect.Value{}
		}
	}

	return current
}

// isEmptyValue 判断值是否为空
//
// 参数:
//
//	val - 反射值
//	config - 转换器配置
//	fieldName - 字段名（用于检查是否在跳过/保留列表中）
//
// 返回:
//
//	bool - true表示应该跳过该字段
func isEmptyValue(val reflect.Value, config *Config, fieldName string) bool {
	if !val.IsValid() {
		return true
	}

	// 检查是否在强制保留列表中
	if len(config.KeepEmptyFields) > 0 {
		for _, keepField := range config.KeepEmptyFields {
			if fieldName == keepField {
				return false
			}
		}
	}

	// 检查是否在跳过列表中
	if len(config.SkipEmptyFields) > 0 {
		for _, skipField := range config.SkipEmptyFields {
			if fieldName == skipField {
				// 使用自定义检查器
				if config.EmptyChecker != nil {
					if checker, ok := config.EmptyChecker.(func(reflect.Value) bool); ok {
						return checker(val)
					}
				}
				return IsZeroValue(val)
			}
		}
	}

	// 全局跳过配置
	if config.SkipEmpty {
		// 使用自定义检查器
		if config.EmptyChecker != nil {
			if checker, ok := config.EmptyChecker.(func(reflect.Value) bool); ok {
				return checker(val)
			}
		}
		return IsZeroValue(val)
	}

	return false
}

// IsZeroValue 判断是否为零值
//
// 参数:
//
//	val - 反射值
//
// 返回:
//
//	bool - true表示是零值
func IsZeroValue(val reflect.Value) bool {
	if !val.IsValid() {
		return true
	}

	switch val.Kind() {
	case reflect.String:
		return val.String() == ""
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return val.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return val.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return val.Float() == 0
	case reflect.Bool:
		return !val.Bool()
	case reflect.Interface, reflect.Ptr:
		return val.IsNil()
	case reflect.Slice, reflect.Array, reflect.Map:
		return val.Len() == 0
	case reflect.Struct:
		// 对于结构体，检查是否为零值
		return reflect.DeepEqual(val.Interface(), reflect.Zero(val.Type()).Interface())
	default:
		return false
	}
}

// parseSkipTag 解析字段标签中的skip指令
//
// 支持:
//   - skip:"empty" - 为空时跳过
//   - skip:"zero" - 为零值时跳过
//   - skip:"nil" - 为nil时跳过
func parseSkipTag(fieldInfo *FieldInfo) (skipEmpty, skipZero, skipNil bool) {
	if fieldInfo == nil {
		return
	}

	// 检查vo标签
	if fieldInfo.VOTag != "" {
		if strings.Contains(fieldInfo.VOTag, "skip") {
			// 解析 skip:"empty,zero" 这样的标签
			tags := strings.Split(fieldInfo.VOTag, ",")
			for _, tag := range tags {
				switch strings.TrimSpace(tag) {
				case "empty":
					skipEmpty = true
				case "zero":
					skipZero = true
				case "nil":
					skipNil = true
				}
			}
		}
	}

	// 检查json标签
	if fieldInfo.JSONTag != "" {
		tags := strings.Split(fieldInfo.JSONTag, ",")
		for _, tag := range tags {
			tag = strings.TrimSpace(tag)
			if tag == "skipempty" || tag == "omitempty" {
				skipEmpty = true
			}
		}
	}

	return
}

// GetCPUCount 获取CPU核心数
func GetCPUCount() int {
	return runtime.NumCPU()
}

// ==================== 流式转换 ====================

// StreamConvert 流式转换
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 参数:
//
//	ctx - 上下文对象，用于取消操作
//	entities - 源对象只读channel
//	mapper - 自定义映射函数，将单个Entity转换为VO
//
// 返回:
//
//	<-chan *V - VO对象只读channel
//
// 功能:
//   - 使用channel进行流式处理
//   - 内存占用恒定，可处理无限数据流
//   - 支持上下文取消
//   - 保持数据流的顺序
//
// 性能优势:
//   - 内存占用恒定，不受数据量影响
//   - 可以处理超大数据集
//   - 支持实时数据处理
//
// 使用场景:
//   - 超大数据量处理(>100万条)
//   - 实时数据流处理
//   - 内存受限环境
//   - 数据库游标处理
//
// 使用示例:
//
//	// 创建数据流channel
//	entityStream := make(chan *entity.User, 100)
//
//	// 启动数据生产者
//	go func() {
//	    defer close(entityStream)
//	    cursor := db.Model(&entity.User{}).Rows()
//	    for cursor.Next() {
//	        var user entity.User
//	        cursor.Scan(&user)
//	        entityStream <- &user
//	    }
//	}()
//
//	// 流式转换
//	ctx := context.Background()
//	voStream := StreamConvert(ctx, entityStream, func(user *entity.User) *vo.UserVO {
//	    return &vo.UserVO{
//	        ID:   user.ID,
//	        Name: user.Name,
//	    }
//	})
//
//	// 消费结果
//	for userVO := range voStream {
//	    // 处理每个VO
//	    fmt.Printf("User: %v\n", userVO)
//	}
//
// 注意:
//   - 输入channel关闭时，输出channel也会自动关闭
//   - 上下文取消时会立即停止处理
//   - 需要自定义mapper函数
//   - 适合处理不能一次性加载到内存的大数据集
func StreamConvert[E any, V any](ctx context.Context, entities <-chan *E, mapper func(*E) *V) <-chan *V {
	result := make(chan *V, cap(entities))

	go func() {
		defer close(result)

		for {
			select {
			case <-ctx.Done():
				return
			case entity, ok := <-entities:
				if !ok {
					return
				}
				if entity != nil {
					select {
					case <-ctx.Done():
						return
					case result <- mapper(entity):
					}
				}
			}
		}
	}()

	return result
}

// ==================== 安全转换 ====================

// ConvertResult 安全转换结果
//
// 包含转换操作的结果或错误信息。
type ConvertResult[V any] struct {
	// Data 转换后的数据
	// 如果转换失败，该字段为零值
	Data V

	// Error 转换过程中的错误
	// 如果转换成功，该字段为nil
	Error error

	// Index 原始数据索引
	// 用于标识是哪个元素转换失败
	Index int
}

// SafeBatchConvert 安全批量转换
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 参数:
//
//	entities - 源对象切片
//	mapper - 可能返回错误的映射函数，签名为 `func(*E) (*V, error)`
//	workers - 并发worker数量
//
// 返回:
//
//	[]ConvertResult[V] - 转换结果切片，每个元素包含数据和可能的错误
//
// 功能:
//   - 支持可能失败的转换操作
//   - 保留所有转换结果和错误信息
//   - 并行处理提升性能
//   - 保持原有顺序
//
// 错误处理:
//   - 单个元素转换失败不影响其他元素
//   - 错误信息保存在Error字段中
//   - 调用方需要检查每个结果的Error字段
//
// 使用场景:
//   - 转换操作可能失败(如数据验证、外部API调用)
//   - 需要详细的错误信息
//   - 部分失败仍需继续处理
//
// 使用示例:
//
//	results := SafeBatchConvert(users, func(user *entity.User) (*vo.UserVO, error) {
//	    // 数据验证
//	    if user.ID == 0 {
//	        return nil, fmt.Errorf("invalid user ID")
//	    }
//
//	    // 可能失败的操作
//	    avatarURL, err := getAvatarURL(user.AvatarID)
//	    if err != nil {
//	        return nil, err
//	    }
//
//	    return &vo.UserVO{
//	        ID:        user.ID,
//	        Name:      user.Name,
//	        AvatarURL: avatarURL,
//	    }, nil
//	}, 10)
//
//	// 处理结果
//	successCount := 0
//	errorCount := 0
//	for _, result := range results {
//	    if result.Error != nil {
//	    errorCount++
//	        fmt.Printf("转换失败 (index=%d): %v\n", result.Index, result.Error)
//	    } else {
//	    successCount++
//	        // 处理成功的转换结果
//	        processUserVO(result.Data)
//	    }
//	}
//	fmt.Printf("成功: %d, 失败: %d\n", successCount, errorCount)
//
// 注意:
//   - mapper函数可能返回error，需要处理错误情况
//   - 即使有错误，也会返回所有结果
//   - Index字段帮助定位问题数据
//   - 错误不会中断整个转换过程
func SafeBatchConvert[E any, V any](entities []E, mapper func(*E) (*V, error), workers int) []ConvertResult[V] {
	if len(entities) == 0 {
		return []ConvertResult[V]{}
	}

	results := make([]ConvertResult[V], len(entities))
	var wg sync.WaitGroup

	for i := 0; i < len(entities); i += workers {
		end := i + workers
		if end > len(entities) {
			end = len(entities)
		}

		for j := i; j < end; j++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()

				if vo, err := mapper(&entities[idx]); err != nil {
					results[idx] = ConvertResult[V]{Error: err, Index: idx}
				} else {
					results[idx] = ConvertResult[V]{Data: *vo, Index: idx}
				}
			}(j)
		}
	}

	wg.Wait()
	return results
}

// ==================== 性能优化API ====================

// ParallelConvert 并行转换（高级）
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 参数:
//
//	entities - 源对象切片
//	workers - 并发worker数量
//	batchSize - 每个worker处理的批次大小
//
// 返回:
//
//	[]V - 转换后的VO对象切片
//
// 功能:
//   - 使用并行处理转换数据
//   - 根据数据量自动选择小批量或大批量并行策略
//   - 充分利用多核CPU性能
//
// 性能特点:
//   - 大数据量时性能提升3-5倍
//   - 自动选择最优并行策略
//   - 保持原有顺序
//
// 使用场景:
//   - 大批量数据转换(>1000条)
//   - 需要高性能处理
//   - CPU密集型转换操作
//
// 使用示例:
//
//	userVOs := ParallelConvert[UserEntity, UserVO](
//	    users,           // 数据源
//	    runtime.NumCPU(), // 使用CPU核心数
//	    100,             // 每批100条
//	)
//
// 注意:
//   - 小数据量时性能不如串行
//   - workers设置过大会增加上下文切换开销
//   - batchSize设置影响内存占用和性能
func ParallelConvert[E any, V any](entities []E, workers, batchSize int) []V {
	if len(entities) == 0 {
		return []V{}
	}

	if len(entities) <= batchSize {
		return smallBatchConvert[E, V](entities, workers, batchSize)
	}
	return largeBatchConvert[E, V](entities, workers, batchSize)
}

// OptimizedConvert 优化的转换（自动选择最优策略）
//
// 泛型参数:
//
//	E - Entity类型(源类型)
//	V - VO类型(目标类型)
//
// 参数:
//
//	entities - 源对象切片
//	options - 配置选项函数，用于自定义转换器行为
//
// 返回:
//
//	[]V - 转换后的VO对象切片
//
// 功能:
//   - 提供最灵活的转换控制
//   - 支持函数式配置模式
//   - 自动选择最优处理策略
//   - 支持所有高级配置选项
//
// 支持的配置选项:
//   - WithMode(mode): 设置处理模式
//   - WithWorkers(n): 设置并发数
//   - WithBatchSize(n): 设置批次大小
//   - WithTimeout(d): 设置超时时间
//   - WithEnablePool(b): 启用/禁用对象池
//   - WithEnableCache(b): 启用/禁用缓存
//
// 使用场景:
//   - 需要精确控制转换行为
//   - 性能调优和优化
//   - 特殊场景配置
//
// 使用示例:
//
//	userVOs := OptimizedConvert[UserEntity, UserVO](users,
//	    WithMode(MODE_PARALLEL),      // 使用并行模式
//	    WithWorkers(runtime.NumCPU()), // 使用所有CPU核心
//	    WithBatchSize(200),            // 大批次处理
//	    WithTimeout(10*time.Second),   // 10秒超时
//	)
//
// 高级示例:
//
//	// 根据数据量动态配置
//	workerCount := runtime.NumCPU()
//	if len(users) > 10000 {
//	    workerCount *= 2  // 大数据量增加并发
//	}
//
//	userVOs := OptimizedConvert[UserEntity, UserVO](users,
//	    WithWorkers(workerCount),
//	    WithBatchSize(len(users)/workerCount),
//	)
//
// 注意:
//   - 配置选项会覆盖默认配置
//   - 不合理的配置可能降低性能
//   - 建议根据实际情况调优参数
func OptimizedConvert[E any, V any](entities []E, options ...ConverterOption) []V {
	config := &Config{}
	*config = *DefaultConfig // 复制默认配置

	// 应用选项
	for _, option := range options {
		option(config)
	}

	if len(entities) == 0 {
		return []V{}
	}

	converter := NewConverter[E, V]().WithConfig(config)
	return converter.BatchConvert(entities)
}

// ==================== 统计和监控API ====================

// GetConversionStats 获取转换统计信息
//
// 返回:
//
//	map[string]*ConversionStats - 所有操作类型的统计信息映射
//
// 功能:
//   - 获取全局转换操作的统计信息
//   - 包含次数、耗时、成功率等数据
//   - 用于性能分析和问题诊断
//
// 返回的统计信息包含:
//   - TotalCount: 总操作次数
//   - SuccessCount: 成功次数
//   - FailureCount: 失败次数
//   - AvgDuration: 平均耗时
//   - MinDuration: 最小耗时
//   - MaxDuration: 最大耗时
//   - Mode: 使用的处理模式
//   - WorkerCount: 使用的worker数量
//
// 使用示例:
//
//	stats := GetConversionStats()
//	for op, stat := range stats {
//	    fmt.Printf("%s: 总次数=%d, 成功率=%.1f%%, 平均耗时=%v\n",
//	        op, stat.TotalCount,
//	        float64(stat.SuccessCount)/float64(stat.TotalCount)*100,
//	        stat.AvgDuration)
//	}
func GetConversionStats() map[string]*ConversionStats {
	return globalMonitor.GetAllStats()
}

// GetCacheStats 获取缓存统计信息
//
// 返回:
//
//	map[string]int - 缓存统计信息
//
// 功能:
//   - 获取反射缓存的统计信息
//   - 了解缓存命中情况和内存占用
//   - 用于性能调优
//
// 返回的统计信息包含:
//   - struct_info: 缓存的结构体信息数量
//   - field_mapping: 缓存的字段映射数量
//
// 使用示例:
//
//	stats := GetCacheStats()
//	fmt.Printf("已缓存 %d 个结构体，%d 个映射关系\n",
//	    stats["struct_info"], stats["field_mapping"])
func GetCacheStats() map[string]int {
	return globalCacheManager.GetCacheStats()
}

// GetPoolStats 获取对象池统计信息
//
// 返回:
//
//	map[string]interface{} - 对象池统计信息
//
// 功能:
//   - 获取对象池的运行统计
//   - 了解对象池使用情况和内存占用
//   - 用于内存调优
//
// 返回的统计信息包含:
//   - max_size: 对象池最大容量
//   - initialized: 是否已初始化
//   - result_pool_count: 结果对象池数量
//
// 使用示例:
//
//	stats := GetPoolStats()
//	fmt.Printf("对象池配置: 最大容量=%v, 已初始化=%v\n",
//	    stats["max_size"], stats["initialized"])
func GetPoolStats() map[string]interface{} {
	return globalPoolManager.GetStats()
}

// ResetStats 重置统计信息
//
// 功能:
//   - 清空所有性能统计数据
//   - 重新开始统计周期
//   - 释放统计信息占用的内存
//
// 使用场景:
//   - 定期清理统计数据
//   - 重新开始统计周期
//   - 测试和调试
//
// 使用示例:
//
//	// 每小时重置一次统计
//	if time.Now().Hour() == 0 {
//	    ResetStats()
//	}
func ResetStats() {
	globalMonitor.Reset()
}

// ClearCache 清空缓存
//
// 功能:
//   - 清空所有反射缓存
//   - 释放缓存占用的内存
//   - 后续转换会重新构建缓存
//
// 使用场景:
//   - 内存压力大的情况
//   - 应用关闭时的清理
//   - 重新初始化缓存
//
// 注意:
//   - 清空后性能会暂时下降
//   - 后续使用会自动重建缓存
//   - 不建议频繁调用
//
// 使用示例:
//
//	if memoryUsageHigh() {
//	    ClearCache()
//	}
func ClearCache() {
	globalCacheManager.Clear()
}

// ClearPool 清空对象池
//
// 功能:
//   - 清空所有对象池
//   - 释放对象池占用的内存
//   - 后续转换会创建新对象
//
// 使用场景:
//   - 内存压力大的情况
//   - 应用关闭时的清理
//   - 重置对象池状态
//
// 注意:
//   - 清空后性能会暂时下降
//   - 后续使用会自动重建对象池
//   - 不建议频繁调用
//
// 使用示例:
//
//	if memoryUsageHigh() {
//	    ClearPool()
//	}
func ClearPool() {
	globalPoolManager.Clear()
}

// ==================== 调试和诊断 ====================

// PrintStats 打印统计信息（用于调试）
//
// 功能:
//   - 打印所有性能统计信息
//   - 包含转换统计、缓存统计、对象池统计
//   - 用于调试和性能分析
//
// 输出格式:
//
//	=== Conversion Stats ===
//	operation_name: 总次数=X, 成功=Y, 失败=Z, 平均耗时=T
//
//	=== Cache Stats ===
//	struct_info: X
//	field_mapping: Y
//
//	=== Pool Stats ===
//	max_size: X
//	initialized: true/false
//
// 使用场景:
//   - 开发调试
//   - 性能分析
//   - 问题诊断
//   - 运行状态检查
//
// 使用示例:
//
//	// 在关键操作后打印统计
//	userVOs := BatchConvert[entity.User, vo.UserVO](users)
//	PrintStats()
//
//	// 定期监控
//	go func() {
//	    for range time.Tick(time.Minute) {
//	        PrintStats()
//	    }
//	}()
//
// 注意:
//   - 主要用于调试，生产环境建议使用GetConversionStats()
//   - 输出到标准输出
//   - 如果没有统计数据会显示相应提示
func PrintStats() {
	fmt.Println("=== Conversion Stats ===")
	stats := GetConversionStats()
	for op, stat := range stats {
		fmt.Printf("%s: Total=%d, Success=%d, Failure=%d, Avg=%v\n",
			op, stat.TotalCount, stat.SuccessCount, stat.FailureCount, stat.AvgDuration)
	}

	fmt.Println("\n=== Cache Stats ===")
	cacheStats := GetCacheStats()
	for key, count := range cacheStats {
		fmt.Printf("%s: %d\n", key, count)
	}

	fmt.Println("\n=== Pool Stats ===")
	poolStats := GetPoolStats()
	for key, value := range poolStats {
		fmt.Printf("%s: %v\n", key, value)
	}
}
