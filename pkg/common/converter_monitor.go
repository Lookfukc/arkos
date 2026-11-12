package common

import (
	"fmt"
	"sync"
	"time"
)

// Monitor 性能监控器
//
// Monitor 用于收集和统计VO转换操作的性能数据，帮助开发者了解转换器的性能表现。
//
// 主要功能:
//   - 记录转换操作的次数、耗时、成功率
//   - 计算平均、最小、最大耗时
//   - 支持按操作类型分别统计
//   - 提供统计数据查询和重置功能
//
// 线程安全:
//   - 使用读写锁保护统计数据
//   - 支持并发记录和查询操作
//
// 使用示例:
//
//	monitor := NewMonitor()
//	monitor.Record("user_conversion", 10*time.Millisecond, true, MODE_PARALLEL, 10, 100)
//	stats := monitor.GetStats("user_conversion")
//	fmt.Printf("平均耗时: %v\n", stats.AvgDuration)
type Monitor struct {
	mu    sync.RWMutex
	stats map[string]*ConversionStats
}

// ConversionStats 转换统计信息
//
// 记录某个特定类型转换操作的详细统计信息。
type ConversionStats struct {
	// TotalCount 总操作次数
	// 记录该类型转换操作的总执行次数
	TotalCount int64

	// TotalDuration 总耗时
	// 所有操作累计耗时，用于计算平均耗时
	TotalDuration time.Duration

	// AvgDuration 平均耗时
	// TotalDuration / TotalCount，反映操作的平均性能
	AvgDuration time.Duration

	// MinDuration 最小耗时
	// 所有操作中的最快一次耗时
	MinDuration time.Duration

	// MaxDuration 最大耗时
	// 所有操作中的最慢一次耗时
	MaxDuration time.Duration

	// SuccessCount 成功次数
	// 成功完成的操作次数
	SuccessCount int64

	// FailureCount 失败次数
	// 失败的操作次数
	FailureCount int64

	// LastUpdate 最后更新时间
	// 最后一次记录统计数据的时间
	LastUpdate time.Time

	// Mode 使用的处理模式
	// 记录该操作使用的处理模式(AUTO/SERIAL/PARALLEL/STREAM)
	Mode ProcessMode

	// WorkerCount 使用的worker数量
	// 记录该操作使用的并发worker数量
	WorkerCount int

	// BatchSize 使用的批次大小
	// 记录该操作使用的数据批次大小
	BatchSize int
}

// NewMonitor 创建新的监控器
//
// 返回:
//
//	*Monitor - 新创建的监控器实例
//
// 示例:
//
//	monitor := NewMonitor()
//	defer monitor.PrintStats() // 程序结束时打印统计信息
func NewMonitor() *Monitor {
	return &Monitor{
		stats: make(map[string]*ConversionStats),
	}
}

// Record 记录一次转换操作
//
// 参数:
//
//	operation - 操作名称，如"user_convert"、"batch_convert"等
//	duration - 操作耗时，从操作开始到结束的时间
//	success - 操作是否成功，true表示成功，false表示失败
//	mode - 使用的处理模式 (MODE_AUTO/MODE_SERIAL/MODE_PARALLEL/MODE_STREAM)
//	workers - 使用的并发worker数量
//	batchSize - 使用的数据批次大小
//
// 功能:
//   - 更新指定操作类型的统计信息
//   - 自动计算平均、最小、最大耗时
//   - 更新成功/失败计数
//   - 首次记录时创建新的统计项
//
// 线程安全:
//   - 使用写锁保护，支持并发调用
//
// 示例:
//
//	start := time.Now()
//	result := Convert[Entity, VO](&entity)
//	monitor.Record("single_convert", time.Since(start), result != nil, MODE_SERIAL, 1, 1)
func (m *Monitor) Record(operation string, duration time.Duration, success bool, mode ProcessMode, workers, batchSize int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.stats[operation]; !exists {
		m.stats[operation] = &ConversionStats{
			MinDuration: duration,
			MaxDuration: duration,
			Mode:        mode,
			WorkerCount: workers,
			BatchSize:   batchSize,
		}
	}

	stat := m.stats[operation]
	stat.TotalCount++
	stat.TotalDuration += duration

	if duration < stat.MinDuration {
		stat.MinDuration = duration
	}
	if duration > stat.MaxDuration {
		stat.MaxDuration = duration
	}

	if success {
		stat.SuccessCount++
	} else {
		stat.FailureCount++
	}

	stat.AvgDuration = stat.TotalDuration / time.Duration(stat.TotalCount)
	stat.LastUpdate = time.Now()
}

// GetStats 获取统计信息
//
// 参数:
//
//	operation - 操作名称
//
// 返回:
//
//	*ConversionStats - 该操作的统计信息副本，如果操作不存在则返回nil
//
// 注意:
//   - 返回的是统计信息的副本，修改不会影响原数据
//   - 如果操作不存在，返回nil
//
// 示例:
//
//	stats := monitor.GetStats("user_convert")
//	if stats != nil {
//	    fmt.Printf("平均耗时: %v\n", stats.AvgDuration)
//	}
func (m *Monitor) GetStats(operation string) *ConversionStats {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if stat, exists := m.stats[operation]; exists {
		// 返回副本
		statCopy := *stat
		return &statCopy
	}
	return nil
}

// GetAllStats 获取所有统计信息
//
// 返回:
//
//	map[string]*ConversionStats - 所有操作统计信息的副本映射
//
// 注意:
//   - 返回的是统计信息的副本，修改不会影响原数据
//   - 返回的map包含所有已记录的操作类型
//
// 示例:
//
//	allStats := monitor.GetAllStats()
//	for op, stat := range allStats {
//	    fmt.Printf("%s: 平均耗时=%v, 成功率=%.1f%%\n",
//	        op, stat.AvgDuration, monitor.GetSuccessRate(op))
//	}
func (m *Monitor) GetAllStats() map[string]*ConversionStats {
	m.mu.RLock()
	defer m.mu.RUnlock()

	result := make(map[string]*ConversionStats, len(m.stats))
	for k, v := range m.stats {
		statCopy := *v
		result[k] = &statCopy
	}
	return result
}

// Reset 重置所有统计信息
//
// 功能:
//   - 清空所有已记录的统计信息
//   - 释放内存
//
// 使用场景:
//   - 定期清理统计数据
//   - 重新开始统计周期
//
// 示例:
//
//	// 每天重置一次统计
//	if time.Now().Day() == 1 {
//	    monitor.Reset()
//	}
func (m *Monitor) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.stats = make(map[string]*ConversionStats)
}

// ResetOperation 重置特定操作的统计信息
//
// 参数:
//
//	operation - 要重置的操作名称
//
// 功能:
//   - 删除指定操作的统计信息
//   - 其他操作不受影响
//
// 使用场景:
//   - 清理不再需要的操作统计
//   - 重新统计特定操作
//
// 示例:
//
//	// 重置特定操作的统计
//	monitor.ResetOperation("old_operation")
func (m *Monitor) ResetOperation(operation string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.stats, operation)
}

// GetTotalCount 获取总操作次数
//
// 返回:
//
//	int64 - 所有操作类型的总操作次数
//
// 功能:
//   - 统计所有已记录操作的总次数
//   - 用于了解系统整体负载
//
// 示例:
//
//	totalOps := monitor.GetTotalCount()
//	fmt.Printf("系统已处理 %d 次转换操作\n", totalOps)
func (m *Monitor) GetTotalCount() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var total int64
	for _, stat := range m.stats {
		total += stat.TotalCount
	}
	return total
}

// GetSuccessRate 获取成功率
//
// 参数:
//
//	operation - 操作名称
//
// 返回:
//
//	float64 - 成功率百分比(0-100)，如果操作不存在或无数据则返回0.0
//
// 计算:
//
//	成功率 = (成功次数 / 总次数) * 100
//
// 示例:
//
//	rate := monitor.GetSuccessRate("user_convert")
//	fmt.Printf("成功率: %.1f%%\n", rate)
func (m *Monitor) GetSuccessRate(operation string) float64 {
	stat := m.GetStats(operation)
	if stat == nil || stat.TotalCount == 0 {
		return 0.0
	}
	return float64(stat.SuccessCount) / float64(stat.TotalCount) * 100.0
}

// String 格式化输出统计信息
//
// 返回:
//
//	string - 格式化的统计信息字符串
//
// 输出格式:
//
//	Conversion Statistics:
//	  operation_name: Total=100, Success=95, Failure=5, Avg=10ms, Min=1ms, Max=100ms, Mode=1, Workers=10, BatchSize=100
//
// 使用场景:
//   - 日志输出
//   - 调试信息
//   - 性能报告
//
// 示例:
//
//	fmt.Println(monitor.String())
func (m *Monitor) String() string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if len(m.stats) == 0 {
		return "No statistics available"
	}

	result := "Conversion Statistics:\n"
	for op, stat := range m.stats {
		result += fmt.Sprintf(
			"  %s: Total=%d, Success=%d, Failure=%d, Avg=%v, Min=%v, Max=%v, Mode=%d, Workers=%d, BatchSize=%d\n",
			op, stat.TotalCount, stat.SuccessCount, stat.FailureCount,
			stat.AvgDuration, stat.MinDuration, stat.MaxDuration,
			stat.Mode, stat.WorkerCount, stat.BatchSize,
		)
	}
	return result
}

// globalMonitor 全局监控器实例
//
// 提供全局共享的监控器实例，用于在整个应用中统一收集性能统计数据。
var globalMonitor = NewMonitor()

// GetGlobalMonitor 获取全局监控器
//
// 返回:
//
//	*Monitor - 全局监控器实例
//
// 使用场景:
//   - 在应用的任何地方访问统一的全局监控器
//   - 收集整个应用的转换性能数据
//
// 示例:
//
//	monitor := common.GetGlobalMonitor()
//	stats := monitor.GetStats("user_convert")
func GetGlobalMonitor() *Monitor {
	return globalMonitor
}
