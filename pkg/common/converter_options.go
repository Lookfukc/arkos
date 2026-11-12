package common

import (
	"reflect"
	"time"
)

// Config 转换器配置
//
// Config 定义了VO转换器的行为和性能参数，通过合理的配置可以优化转换性能和内存使用。
//
// 示例:
//
//	config := &Config{
//	    DefaultMode:         MODE_AUTO,    // 自动选择最优策略
//	    SerialThreshold:     100,          // 小于100条数据使用串行
//	    SmallBatchThreshold: 1000,         // 100-1000条使用小批量并行
//	    DefaultWorkers:      10,           // 默认10个并发worker
//	    EnablePool:          true,         // 启用对象池优化
//	    EnableCache:         true,         // 启用反射缓存
//	}
type Config struct {
	// 模式选择
	//
	// DefaultMode 指定转换器的默认处理模式
	// - MODE_AUTO: 根据数据量自动选择最优策略（推荐）
	// - MODE_SERIAL: 强制使用串行处理
	// - MODE_PARALLEL: 强制使用并行处理
	// - MODE_STREAM: 使用流式处理模式
	DefaultMode ProcessMode

	// 性能参数
	//
	// SerialThreshold 串行处理阈值
	// 当数据量小于此值时，使用串行处理以避免并发开销
	// 默认值: 100
	// 推荐值: 小型应用50，中型应用100，大型应用200
	SerialThreshold int

	// SmallBatchThreshold 小批量处理阈值
	// 当数据量在SerialThreshold和此值之间时，使用小批量并行处理
	// 默认值: 1000
	// 推荐值: 根据实际数据分布调整
	SmallBatchThreshold int

	// DefaultWorkers 默认并发worker数量
	// 在并行模式下使用的goroutine数量
	// 默认值: 10
	// 推荐值: CPU核心数或CPU核心数*2
	DefaultWorkers int

	// DefaultBatchSize 默认批次大小
	// 并行处理时，每个worker处理的数据批次大小
	// 默认值: 100
	// 推荐值: 50-200之间，根据数据复杂度调整
	DefaultBatchSize int

	// MaxWorkers 最大并发worker数量
	// 防止创建过多goroutine导致资源耗尽
	// 默认值: 50
	// 推荐值: 根据服务器内存和CPU资源调整
	MaxWorkers int

	// Timeout 操作超时时间
	// 单次转换操作的最大允许时间
	// 默认值: 30秒
	Timeout time.Duration

	// 内存优化
	//
	// EnablePool 是否启用对象池
	// 启用后会复用对象减少GC压力，建议保持启用
	// 默认值: true
	EnablePool bool

	// EnableCache 是否启用反射缓存
	// 缓存结构体映射信息避免重复反射，建议保持启用
	// 默认值: true
	EnableCache bool

	// EnableMonitor 是否启用性能监控
	// 收集转换操作的统计信息用于性能分析
	// 默认值: true
	EnableMonitor bool

	// MaxPoolSize 对象池最大大小
	// 单个对象池中缓存对象的最大数量
	// 默认值: 1000
	MaxPoolSize int

	// 并发控制
	//
	// EnableSemaphore 是否启用信号量控制并发
	// 启用后会限制最大并发数防止资源耗尽
	// 默认值: true
	EnableSemaphore bool

	// SemaphoreCount 信号量数量
	// 同时允许的最大并发操作数
	// 默认值: 20
	SemaphoreCount int

	// 空值处理
	//
	// SkipEmpty 是否跳过空值字段
	// 为true时，零值字段不会被包含在VO中
	// 默认值: false
	SkipEmpty bool

	// EmptyChecker 自定义空值判断函数
	// 用于自定义什么是"空值"
	// 默认: nil、零值、空字符串、空切片
	EmptyChecker interface{}

	// SkipEmptyFields 指定跳过的字段列表
	// 这些字段为空时会被跳过
	SkipEmptyFields []string

	// KeepEmptyFields 指定强制保留的字段列表
	// 这些字段即使为空也会保留
	KeepEmptyFields []string
}

// ProcessMode 处理模式枚举
//
// 定义了转换器支持的四种处理模式，每种模式适用于不同的场景：
type ProcessMode int

const (
	// MODE_AUTO 自动模式（推荐）
	//
	// 根据数据量自动选择最优处理策略：
	// - 数据量 < SerialThreshold: 使用串行处理
	// - SerialThreshold <= 数据量 < SmallBatchThreshold: 使用小批量并行处理
	// - 数据量 >= SmallBatchThreshold: 使用大批量并行处理
	//
	// 优点: 无需手动选择，性能最优
	// 适用场景: 大多数应用场景
	MODE_AUTO ProcessMode = iota

	// MODE_SERIAL 串行模式
	//
	// 使用单个goroutine顺序处理所有数据，简单直接。
	//
	// 优点: 实现简单，无并发开销，内存占用少
	// 缺点: 大数据量时性能较差
	// 适用场景: 小数据量(<100条)、简单转换逻辑
	MODE_SERIAL

	// MODE_PARALLEL 并行模式
	//
	// 使用多个goroutine并发处理数据，充分利用多核CPU。
	//
	// 优点: 大数据量时性能显著提升(3-5倍)
	// 缺点: 小数据量时并发开销可能大于收益
	// 适用场景: 大数据量(>1000条)、复杂转换逻辑
	MODE_PARALLEL

	// MODE_STREAM 流式模式
	//
	// 使用channel进行流式处理，适合超大数据量或数据源是流式的情况。
	//
	// 优点: 内存占用恒定，可以处理无限数据流
	// 缺点: 实现相对复杂
	// 适用场景: 超大数据量、实时数据处理
	MODE_STREAM
)

// DefaultConfig 默认配置
//
// 提供了一套经过优化的默认配置，适合大多数应用场景。
// 可以直接使用，也可以作为基础进行自定义调整。
var DefaultConfig = &Config{
	DefaultMode:         MODE_AUTO,
	SerialThreshold:     100,
	SmallBatchThreshold: 1000,
	DefaultWorkers:      10,
	DefaultBatchSize:    100,
	MaxWorkers:          50,
	Timeout:             30 * time.Second,
	EnablePool:          true,
	EnableCache:         true,
	EnableMonitor:       true,
	MaxPoolSize:         1000,
	EnableSemaphore:     true,
	SemaphoreCount:      20,
	SkipEmpty:           false, // 默认不跳过空值
	SkipEmptyFields:     nil,
	KeepEmptyFields:     nil,
	EmptyChecker:        nil,
}

// ConverterOption 转换器配置函数类型
//
// 用于函数式配置模式，可以链式调用多个配置函数来定制转换器行为。
//
// 示例:
//
//	converter := NewConverter[Entity, VO]().
//	    WithMode(MODE_PARALLEL).
//	    WithWorkers(20).
//	    WithBatchSize(200)
type ConverterOption func(*Config)

// WithMode 设置处理模式
func WithMode(mode ProcessMode) ConverterOption {
	return func(c *Config) {
		c.DefaultMode = mode
	}
}

// WithWorkers 设置并发worker数
func WithWorkers(workers int) ConverterOption {
	return func(c *Config) {
		c.DefaultWorkers = workers
	}
}

// WithBatchSize 设置批次大小
func WithBatchSize(batchSize int) ConverterOption {
	return func(c *Config) {
		c.DefaultBatchSize = batchSize
	}
}

// WithTimeout 设置超时时间
func WithTimeout(timeout time.Duration) ConverterOption {
	return func(c *Config) {
		c.Timeout = timeout
	}
}

// WithEnablePool 设置是否启用对象池
func WithEnablePool(enable bool) ConverterOption {
	return func(c *Config) {
		c.EnablePool = enable
	}
}

// WithEnableCache 设置是否启用缓存
func WithEnableCache(enable bool) ConverterOption {
	return func(c *Config) {
		c.EnableCache = enable
	}
}

// WithEnableMonitor 设置是否启用监控
func WithEnableMonitor(enable bool) ConverterOption {
	return func(c *Config) {
		c.EnableMonitor = enable
	}
}

// WithSkipEmpty 设置是否跳过空值字段
func WithSkipEmpty(skip bool) ConverterOption {
	return func(c *Config) {
		c.SkipEmpty = skip
	}
}

// WithEmptyChecker 设置自定义空值判断函数
func WithEmptyChecker(checker interface{}) ConverterOption {
	return func(c *Config) {
		c.EmptyChecker = checker
	}
}

// WithSkipEmptyFields 设置指定跳过的字段
func WithSkipEmptyFields(fields ...string) ConverterOption {
	return func(c *Config) {
		c.SkipEmptyFields = fields
	}
}

// WithKeepEmptyFields 设置强制保留的字段
func WithKeepEmptyFields(fields ...string) ConverterOption {
	return func(c *Config) {
		c.KeepEmptyFields = fields
	}
}

// getEmptyChecker 获取空值检查函数
func (c *Config) getEmptyChecker() func(reflect.Value) bool {
	if c.EmptyChecker == nil {
		return nil
	}

	if checker, ok := c.EmptyChecker.(func(reflect.Value) bool); ok {
		return checker
	}

	return nil
}
