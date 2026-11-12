package utils

import (
	"arkos/internal/core/initializer"
	"arkos/internal/global"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/go-redis/redis/v8"
)

// Set 设置键值对，带过期时间
func Set(key string, value interface{}, expiration time.Duration) error {
	var data []byte
	switch v := value.(type) {
	case string:
		data = []byte(v)
	case []byte:
		data = v
	default:
		var err error
		data, err = json.Marshal(v)
		if err != nil {
			return err
		}
	}

	return initializer.RedisDb.Set(global.Ctx, key, data, expiration).Err()
}

func SetWithCtx(ctx context.Context, key string, value interface{}, expiration time.Duration) error {
	var data []byte
	switch v := value.(type) {
	case string:
		data = []byte(v)
	case []byte:
		data = v
	default:
		var err error
		data, err = json.Marshal(v)
		if err != nil {
			return err
		}
	}
	return initializer.RedisDb.Set(ctx, key, data, expiration).Err()
}

// SetNX 原子设置键值对，键已存在时不覆盖并返回 false，分布式锁语义
func SetNX(key string, value interface{}, expiration time.Duration) (bool, error) {
	var data []byte
	switch v := value.(type) {
	case string:
		data = []byte(v)
	case []byte:
		data = v
	default:
		var err error
		data, err = json.Marshal(v)
		if err != nil {
			return false, err
		}
	}
	return initializer.RedisDb.SetNX(global.Ctx, key, data, expiration).Result()
}

// Get 获取键值对
func Get(key string) (string, error) {
	val, err := initializer.RedisDb.Get(global.Ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil // 键不存在
	}
	return val, err
}

func GetInt(key string) (int64, error) {
	v, err := initializer.RedisDb.Get(global.Ctx, key).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return v, err
}

func GetWithCtx(ctx context.Context, key string) (string, error) {
	val, err := initializer.RedisDb.Get(ctx, key).Result()
	return val, err
}

// Del 删除键
func Del(key string) error {
	_, err := initializer.RedisDb.Del(global.Ctx, key).Result()
	return err
}

func PatchDel(keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	_, err := initializer.RedisDb.Del(global.Ctx, keys...).Result()
	return err
}

// DelPatterns 删除匹配模式的所有 key（支持通配符）
func DelPatterns(pattern string) error {
	ctx := global.Ctx
	var allKeys []string
	var cursor uint64

	// 使用 SCAN 遍历所有匹配的 key
	for {
		scanKeys, newCursor, err := initializer.RedisDb.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			global.Log.Errorf("SCAN Redis keys 失败 (pattern: %s): %v", pattern, err)
			return err
		}

		allKeys = append(allKeys, scanKeys...)
		cursor = newCursor

		// cursor 为 0 表示扫描完成
		if cursor == 0 {
			break
		}
	}

	// 批量删除找到的 key
	if len(allKeys) > 0 {
		// 分批删除，避免一次性删除太多key导致阻塞
		batchSize := 100
		for i := 0; i < len(allKeys); i += batchSize {
			end := i + batchSize
			if end > len(allKeys) {
				end = len(allKeys)
			}

			batch := allKeys[i:end]
			if err := PatchDel(batch...); err != nil {
				global.Log.Errorf("批量删除 Redis keys 失败: %v", err)
				return err
			}
		}

		global.Log.Debugf("成功删除 %d 个缓存 key (pattern: %s)", len(allKeys), pattern)
	} else {
		global.Log.Debugf("没有找到匹配的缓存 key (pattern: %s)", pattern)
	}

	return nil
}

// DelPattern 删除匹配模式的所有 key
func DelPattern(pattern string) error {
	// 先查找匹配的 key
	keys, err := GetKeysByPattern(pattern)
	if err != nil {
		return err
	}

	// 批量删除
	if len(keys) > 0 {
		if err := PatchDel(keys...); err != nil {
			return err
		}
		global.Log.Debugf("成功删除 %d 个缓存 key (pattern: %s)", len(keys), pattern)
	} else {
		global.Log.Debugf("没有找到匹配的缓存 key (pattern: %s)", pattern)
	}

	return nil
}

// Exists 检查键是否存在
func Exists(key string) (bool, error) {
	count, err := initializer.RedisDb.Exists(global.Ctx, key).Result()
	return count > 0, err
}

// Expire 设置键的过期时间
func Expire(key string, expiration time.Duration) error {
	return initializer.RedisDb.Expire(global.Ctx, key, expiration).Err()
}

// TTL 获取键的剩余过期时间
func TTL(key string) (time.Duration, error) {
	return initializer.RedisDb.TTL(global.Ctx, key).Result()
}

// HSet 设置哈希表字段
func HSet(key, field string, value interface{}) error {
	return initializer.RedisDb.HSet(global.Ctx, key, field, value).Err()
}

// HGet 获取哈希表字段
func HGet(key, field string) (string, error) {
	val, err := initializer.RedisDb.HGet(global.Ctx, key, field).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil // 字段不存在
	}
	return val, err
}

// HDel 删除哈希表字段
func HDel(key, field string) error {
	_, err := initializer.RedisDb.HDel(global.Ctx, key, field).Result()
	return err
}

// HExists 检查哈希表字段是否存在
func HExists(key, field string) (bool, error) {
	count, err := initializer.RedisDb.HExists(global.Ctx, key, field).Result()
	return count, err
}

// HMSet 设置多个哈希表字段
func HMSet(key string, fields map[string]interface{}) error {
	return initializer.RedisDb.HMSet(global.Ctx, key, fields).Err()
}

// HMSetWithExpire 设置多个哈希表字段，并设置过期时间
func HMSetWithExpire(key string, fields map[string]interface{}, expiration time.Duration) error {
	// 设置哈希表字段
	err := initializer.RedisDb.HMSet(global.Ctx, key, fields).Err()
	if err != nil {
		return err
	}

	// 设置该哈希表键的过期时间
	return initializer.RedisDb.Expire(global.Ctx, key, expiration).Err()
}

// HMGet 获取多个哈希表字段
func HMGet(key string, fields ...string) ([]interface{}, error) {
	vals, err := initializer.RedisDb.HMGet(global.Ctx, key, fields...).Result()
	return vals, err
}

// LPush 向列表头部插入元素
func LPush(key string, values ...interface{}) error {
	_, err := initializer.RedisDb.LPush(global.Ctx, key, values...).Result()
	return err
}

// RPush 向列表尾部插入元素
func RPush(key string, values ...interface{}) error {
	_, err := initializer.RedisDb.RPush(global.Ctx, key, values...).Result()
	return err
}

// LPop 从列表头部弹出元素
func LPop(key string) (string, error) {
	val, err := initializer.RedisDb.LPop(global.Ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil // 列表为空
	}
	return val, err
}

// RPop 从列表尾部弹出元素
func RPop(key string) (string, error) {
	val, err := initializer.RedisDb.RPop(global.Ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil // 列表为空
	}
	return val, err
}

// LRange 获取列表的指定范围的元素
func LRange(key string, start, stop int64) ([]string, error) {
	vals, err := initializer.RedisDb.LRange(global.Ctx, key, start, stop).Result()
	return vals, err
}

// SAdd 向集合中添加元素
func SAdd(key string, members ...interface{}) error {
	_, err := initializer.RedisDb.SAdd(global.Ctx, key, members...).Result()
	return err
}

// SIsMember 检查元素是否在集合中
func SIsMember(key string, member interface{}) (bool, error) {
	count, err := initializer.RedisDb.SIsMember(global.Ctx, key, member).Result()
	return count, err
}

// SRem 从集合中删除元素
func SRem(key string, members ...interface{}) error {
	_, err := initializer.RedisDb.SRem(global.Ctx, key, members...).Result()
	return err
}

// SMembers 获取集合中的所有元素
func SMembers(key string) ([]string, error) {
	vals, err := initializer.RedisDb.SMembers(global.Ctx, key).Result()
	return vals, err
}

// ZAdd 向有序集合中添加元素
func ZAdd(key string, members ...*redis.Z) error {
	_, err := initializer.RedisDb.ZAdd(global.Ctx, key, members...).Result()
	return err
}

// ZScore 获取有序集合中元素的分数
func ZScore(key, member string) (float64, error) {
	score, err := initializer.RedisDb.ZScore(global.Ctx, key, member).Result()
	return score, err
}

// ZRem 从有序集合中删除元素
func ZRem(key string, members ...interface{}) error {
	_, err := initializer.RedisDb.ZRem(global.Ctx, key, members...).Result()
	return err
}

// ZRange 获取有序集合的指定范围的元素
func ZRange(key string, start, stop int64) ([]string, error) {
	vals, err := initializer.RedisDb.ZRange(global.Ctx, key, start, stop).Result()
	return vals, err
}

// ZRevRange 获取有序集合的指定范围的元素（逆序）
func ZRevRange(key string, start, stop int64) ([]string, error) {
	vals, err := initializer.RedisDb.ZRevRange(global.Ctx, key, start, stop).Result()
	return vals, err
}

// Incr 对指定 key 进行自增（+1），并返回最新值
func Incr(key string) (int64, error) {
	return initializer.RedisDb.Incr(global.Ctx, key).Result()
}

// Decr 对指定 key 进行自减（-1），并返回最新值
func Decr(key string) (int64, error) {
	return initializer.RedisDb.Decr(global.Ctx, key).Result()
}

// GetKeysByPattern 根据模式查找 Redis key
func GetKeysByPattern(pattern string) ([]string, error) {
	ctx := context.Background()
	var keys []string
	var cursor uint64

	for {
		var scanKeys []string
		var err error

		// SCAN 命令，每次返回10个key
		scanKeys, cursor, err = initializer.RedisDb.Scan(ctx, cursor, pattern, 10).Result()
		if err != nil {
			return nil, err
		}

		keys = append(keys, scanKeys...)

		// cursor 为 0 表示扫描完成
		if cursor == 0 {
			break
		}
	}

	return keys, nil
}

// ZCard 返回 ZSET 成员数，key 不存在返回 0
func ZCard(key string) int64 {
	if initializer.RedisDb == nil {
		return 0
	}
	n, err := initializer.RedisDb.ZCard(global.Ctx, key).Result()
	if err != nil && err != redis.Nil {
		return 0
	}
	return n
}

// SCard 返回集合成员数，key 不存在返回 0
func SCard(key string) int64 {
	if initializer.RedisDb == nil {
		return 0
	}
	n, err := initializer.RedisDb.SCard(global.Ctx, key).Result()
	if err != nil && err != redis.Nil {
		return 0
	}
	return n
}

// HIncrBy 哈希字段整数累加
func HIncrBy(key, field string, incr int64) int64 {
	if initializer.RedisDb == nil {
		return 0
	}
	n, err := initializer.RedisDb.HIncrBy(global.Ctx, key, field, incr).Result()
	if err != nil {
		return 0
	}
	return n
}

// HLen 返回哈希字段数
func HLen(key string) int64 {
	if initializer.RedisDb == nil {
		return 0
	}
	n, err := initializer.RedisDb.HLen(global.Ctx, key).Result()
	if err != nil && err != redis.Nil {
		return 0
	}
	return n
}

// HSumInt 哈希全部字段整数求和，逐字段累加，非数字字段跳过
func HSumInt(key string) (int64, error) {
	if initializer.RedisDb == nil {
		return 0, nil
	}
	vals, err := initializer.RedisDb.HGetAll(global.Ctx, key).Result()
	if err != nil {
		return 0, err
	}
	var sum int64
	for _, v := range vals {
		if n, pErr := strconv.ParseInt(v, 10, 64); pErr == nil {
			sum += n
		}
	}
	return sum, nil
}
