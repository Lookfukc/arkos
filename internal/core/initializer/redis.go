package initializer

import (
	"arkos/internal/config"
	"arkos/internal/global"
	"context"
	"fmt"

	"github.com/go-redis/redis/v8"
)

var (
	RedisDb *redis.Client
)

func InitRedis() error {
	RedisDb = redis.NewClient(&redis.Options{
		Addr:     config.Config.Redis.Address,
		Password: config.Config.Redis.Password,
		DB:       config.Config.Redis.Db,
	})

	ctx := context.Background()

	_, err := RedisDb.Ping(context.Background()).Result()
	if err != nil {
		return err
	}
	global.Log.Debug("连接redis成功...")
	global.Redis = RedisDb
	if err := enableKeyspaceNotifications(ctx); err != nil {
		global.Log.Warnf("启用 Redis keyspace notifications 失败: %v", err)
		global.Log.Warn("Token 过期实时监听功能将不可用，将使用定时清理任务作为兜底")
	}

	return nil
}

// enableKeyspaceNotifications 启用 Redis 过期事件通知
func enableKeyspaceNotifications(ctx context.Context) error {
	// 获取当前配置
	currentConfig, err := RedisDb.ConfigGet(ctx, "notify-keyspace-events").Result()
	if err != nil {
		return fmt.Errorf("获取当前配置失败: %w", err)
	}
	// 如果已经包含 Ex，就不需要重新设置
	if len(currentConfig) >= 2 {
		value, ok := currentConfig[1].(string)
		if ok && containsEx(value) {
			global.Log.Debugf("Redis keyspace notifications 已配置: %s", value)
			return nil
		}
	}

	// 设置配置 E=keyevent, x=expired)
	err = RedisDb.ConfigSet(ctx, "notify-keyspace-events", "Ex").Err()
	if err != nil {
		return fmt.Errorf("设置配置失败：%w", err)
	}

	// 验证配置
	newConfig, err := RedisDb.ConfigGet(ctx, "notify-keyspace-events").Result()
	if err != nil {
		return fmt.Errorf("验证配置失败: %w", err)
	}
	global.Log.Debugf("Redis keyspace notifications 配置成功: %v", newConfig)
	return nil
}

func containsEx(value string) bool {
	hasE := false
	hasX := false
	for _, ch := range value {
		if ch == 'E' || ch == 'A' {
			hasE = true
		}
		if ch == 'x' || ch == 'A' {
			hasX = true
		}
	}
	return hasE && hasX
}
