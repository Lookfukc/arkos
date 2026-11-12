package common

import (
	"context"
	"fmt"
	"time"
)

// ==================== 使用示例 ====================

// ExampleService 示例服务
type ExampleService struct{}

// Example1_SimpleConversion 简单转换示例
func Example1_SimpleConversion() {
	// 模拟entity数据
	type UserEntity struct {
		ID       uint64
		UserName string
		NickName string
		Email    string
	}

	users := []UserEntity{
		{ID: 1, UserName: "user1", NickName: "User One", Email: "user1@example.com"},
		{ID: 2, UserName: "user2", NickName: "User Two", Email: "user2@example.com"},
	}

	// 自动批量转换（自动选择最优策略）
	userVOs := BatchConvert[UserEntity, UserVO](users)
	fmt.Printf("转换了 %d 个用户\n", len(userVOs))

	// 查看统计信息
	PrintStats()
}

// Example2_AdvancedConversion 高级转换示例
func Example2_AdvancedConversion() {
	type UserEntity struct {
		ID       uint64
		UserName string
		NickName string
		Email    string
	}

	users := []UserEntity{
		{ID: 1, UserName: "user1", NickName: "User One", Email: "user1@example.com"},
		{ID: 2, UserName: "user2", NickName: "User Two", Email: "user2@example.com"},
	}

	// 使用高级转换器
	converter := NewConverter[UserEntity, UserVO]().
		WithMode(MODE_PARALLEL).
		WithWorkers(5).
		WithBatchSize(10).
		WithMapper(func(user *UserEntity) *UserVO {
			// 自定义映射逻辑
			return &UserVO{
				ID:       user.ID,
				UserName: user.UserName,
				NickName: user.NickName,
			}
		})

	userVOs := converter.BatchConvert(users)
	fmt.Printf("高级转换了 %d 个用户\n", len(userVOs))
}

// Example3_PageConversion 分页转换示例
func Example3_PageConversion() {
	type UserEntity struct {
		ID       uint64
		UserName string
		NickName string
		Email    string
	}

	// 模拟查询结果
	users := []UserEntity{
		{ID: 1, UserName: "user1", NickName: "User One", Email: "user1@example.com"},
		{ID: 2, UserName: "user2", NickName: "User Two", Email: "user2@example.com"},
	}
	total := int64(100)
	page := 1
	pageSize := 10

	// 条件组装（根据needVO决定是否转换）
	needVO := true
	pageResult := PageResult[UserEntity, UserVO](users, total, page, pageSize, needVO)
	fmt.Printf("分页结果: Total=%d, Pages=%d, Rows=%d\n",
		pageResult.Total, pageResult.Pages, len(pageResult.Rows.([]UserVO)))
}

// Example4_AdvancedPageConversion 高级分页转换示例
func Example4_AdvancedPageConversion() {
	type UserEntity struct {
		ID       uint64
		UserName string
		NickName string
		Email    string
	}

	users := []UserEntity{
		{ID: 1, UserName: "user1", NickName: "User One", Email: "user1@example.com"},
		{ID: 2, UserName: "user2", NickName: "User Two", Email: "user2@example.com"},
	}
	total := int64(100)
	page := 1
	pageSize := 10

	// 使用高级分页转换器
	pageResult := NewPageConverter[UserEntity, UserVO]().
		WithData(users).
		WithTotal(total).
		WithPage(page).
		WithPageSize(pageSize).
		WithConverter(
			NewConverter[UserEntity, UserVO]().
				WithMode(MODE_PARALLEL).
				WithWorkers(GetCPUCount()).
				WithBatchSize(50),
		).
		WithCondition(true).
		Build()

	fmt.Printf("高级分页结果: Total=%d, Pages=%d\n", pageResult.Total, pageResult.Pages)
}

// Example5_StreamConversion 流式转换示例
func Example5_StreamConversion() {
	type UserEntity struct {
		ID       uint64
		UserName string
		NickName string
		Email    string
	}

	// 创建entity channel
	entityStream := make(chan *UserEntity, 10)

	// 启动生产者
	go func() {
		defer close(entityStream)
		for i := 1; i <= 100; i++ {
			entityStream <- &UserEntity{
				ID:       uint64(i),
				UserName: fmt.Sprintf("user%d", i),
				NickName: fmt.Sprintf("User %d", i),
			}
		}
	}()

	// 流式转换
	ctx := context.Background()
	voStream := StreamConvert(ctx, entityStream, func(user *UserEntity) *UserVO {
		return &UserVO{
			ID:       user.ID,
			UserName: user.UserName,
			NickName: user.NickName,
		}
	})

	// 消费结果
	count := 0
	for vo := range voStream {
		count++
		_ = vo // 处理VO
	}

	fmt.Printf("流式转换了 %d 个用户\n", count)
}

// Example6_SafeConversion 安全转换示例
func Example6_SafeConversion() {
	type UserEntity struct {
		ID       uint64
		UserName string
		NickName string
		Email    string
	}

	users := []UserEntity{
		{ID: 1, UserName: "user1", NickName: "User One", Email: "user1@example.com"},
		{ID: 2, UserName: "user2", NickName: "User Two", Email: "user2@example.com"},
	}

	// 安全转换（处理错误）
	results := SafeBatchConvert(users, func(user *UserEntity) (*UserVO, error) {
		if user.ID == 0 {
			return nil, fmt.Errorf("invalid user ID")
		}
		return &UserVO{
			ID:       user.ID,
			UserName: user.UserName,
			NickName: user.NickName,
		}, nil
	}, 5)

	// 处理结果
	successCount := 0
	errorCount := 0
	for _, result := range results {
		if result.Error != nil {
			errorCount++
			fmt.Printf("转换失败 (index=%d): %v\n", result.Index, result.Error)
		} else {
			successCount++
		}
	}

	fmt.Printf("安全转换: 成功=%d, 失败=%d\n", successCount, errorCount)
}

// Example7_OptimizedConversion 优化转换示例
func Example7_OptimizedConversion() {
	type UserEntity struct {
		ID       uint64
		UserName string
		NickName string
		Email    string
	}

	// 大数据量测试
	users := make([]UserEntity, 5000)
	for i := 0; i < 5000; i++ {
		users[i] = UserEntity{
			ID:       uint64(i + 1),
			UserName: fmt.Sprintf("user%d", i+1),
			NickName: fmt.Sprintf("User %d", i+1),
		}
	}

	// 使用优化转换（自动选择最优策略）
	start := time.Now()
	userVOs := OptimizedConvert[UserEntity, UserVO](users,
		WithMode(MODE_PARALLEL),
		WithWorkers(GetCPUCount()),
		WithBatchSize(200),
		WithTimeout(10*time.Second),
	)
	duration := time.Since(start)

	fmt.Printf("优化转换 %d 个用户，耗时: %v\n", len(userVOs), duration)
}

// Example8_PerformanceMonitoring 性能监控示例
func Example8_PerformanceMonitoring() {
	// 重置统计信息
	ResetStats()

	type UserEntity struct {
		ID       uint64
		UserName string
	}

	users := make([]UserEntity, 1000)
	for i := 0; i < 1000; i++ {
		users[i] = UserEntity{ID: uint64(i + 1), UserName: fmt.Sprintf("user%d", i+1)}
	}

	// 执行转换
	_ = BatchConvert[UserEntity, UserVO](users)

	// 查看统计信息
	stats := GetConversionStats()
	for op, stat := range stats {
		fmt.Printf("%s: 总次数=%d, 成功=%d, 失败=%d, 平均耗时=%v\n",
			op, stat.TotalCount, stat.SuccessCount, stat.FailureCount, stat.AvgDuration)
	}

	// 查看缓存统计
	cacheStats := GetCacheStats()
	fmt.Printf("缓存统计: %+v\n", cacheStats)
}

// Example9_DirectEntityReturn 直接返回Entity示例
func Example9_DirectEntityReturn() {
	type UserEntity struct {
		ID       uint64
		UserName string
		NickName string
		Email    string
	}

	users := []UserEntity{
		{ID: 1, UserName: "user1", NickName: "User One", Email: "user1@example.com"},
		{ID: 2, UserName: "user2", NickName: "User Two", Email: "user2@example.com"},
	}

	// 直接返回Entity，不进行转换（性能最优）
	pageResult := NewPageConverter[UserEntity, UserVO]().
		WithData(users).
		WithTotal(int64(len(users))).
		WithPage(1).
		WithPageSize(10).
		WithCondition(false). // 不转换
		Build()

	// 结果是原始Entity数据
	fmt.Printf("直接返回Entity，类型: %T\n", pageResult.Rows)
}

// Example10_RealWorldScenario 真实场景示例
func Example10_RealWorldScenario() {
	type UserEntity struct {
		ID       uint64
		UserName string
		NickName string
		Email    string
		Role     string
	}

	// 模拟从数据库查询
	users := []UserEntity{
		{ID: 1, UserName: "admin", NickName: "管理员", Email: "admin@example.com", Role: "admin"},
		{ID: 2, UserName: "user1", NickName: "用户1", Email: "user1@example.com", Role: "user"},
	}
	total := int64(len(users))

	// 根据请求类型决定是否转换VO
	requestType := "frontend" // "frontend" 或 "internal"
	needVO := requestType == "frontend"

	pageResult := PageResult[UserEntity, UserVO](users, total, 1, 10, needVO)

	if needVO {
		fmt.Printf("前端请求 - 返回VO: %d 条数据\n", len(pageResult.Rows.([]UserVO)))
	} else {
		fmt.Printf("内部调用 - 返回Entity: %d 条数据\n", len(pageResult.Rows.([]UserEntity)))
	}
}

// UserVO 示例VO结构
type UserVO struct {
	ID       uint64 `json:"id"`
	UserName string `json:"userName"`
	NickName string `json:"nickName"`
}

// ExampleMain 主示例函数
func ExampleMain() {
	fmt.Println("=== 高性能VO组装器使用示例 ===")
	fmt.Println()

	fmt.Println("1. 简单转换示例:")
	Example1_SimpleConversion()
	fmt.Println()

	fmt.Println("2. 高级转换示例:")
	Example2_AdvancedConversion()
	fmt.Println()

	fmt.Println("3. 分页转换示例:")
	Example3_PageConversion()
	fmt.Println()

	fmt.Println("4. 高级分页转换示例:")
	Example4_AdvancedPageConversion()
	fmt.Println()

	fmt.Println("5. 流式转换示例:")
	Example5_StreamConversion()
	fmt.Println()

	fmt.Println("6. 安全转换示例:")
	Example6_SafeConversion()
	fmt.Println()

	fmt.Println("7. 优化转换示例:")
	Example7_OptimizedConversion()
	fmt.Println()

	fmt.Println("8. 性能监控示例:")
	Example8_PerformanceMonitoring()
	fmt.Println()

	fmt.Println("9. 直接返回Entity示例:")
	Example9_DirectEntityReturn()
	fmt.Println()

	fmt.Println("10. 真实场景示例:")
	Example10_RealWorldScenario()
	fmt.Println()
}

// 运行所有示例: ExampleMain()
