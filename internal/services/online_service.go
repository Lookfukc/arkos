package services

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"arkos/pkg/utils"

	"github.com/go-redis/redis/v8"
)

// =========================================================
// 在线统计累加器，WS 连接事件写入 Redis，峰值由采样协程刷新
// 活跃信号主源：连接集合 online:{date}:users
// 当前在线：ZSET online:current，member 为连接 ID，score 为连接时间戳
// 当日峰值：每分钟采样当前在线数比大小后写入
// =========================================================

const (
	onlineActivePrefix = "arkos:online:" // 拼接日期与用途
	onlineKeyTTL       = 48 * time.Hour  // 当日数据保留两天，凌晨固化后即失效
)

// onlineKey 拼接当日在线 key，parts 依次拼接
func onlineKey(parts ...string) string {
	date := time.Now().Format("2006-01-02")
	key := onlineActivePrefix + date
	for _, p := range parts {
		key += ":" + p
	}
	return key
}

// OnlineTracker 在线追踪器，WS 连接与断开时调用
// 在线峰值由采样协程每分钟刷新
type OnlineTracker struct {
	mu sync.Mutex
	// peak 当日峰值内存缓存，进程重启后从 Redis 回读
	peak int64
}

var onlineTracker = &OnlineTracker{}

// GetOnlineTracker 全局在线追踪器
func GetOnlineTracker() *OnlineTracker { return onlineTracker }

// OnConnect WS 连接建立
// connID 形如 sys:uid:随机串，uid 从 connID 解析
func (t *OnlineTracker) OnConnect(connID string) {
	// 活跃集合，在线用户信号源，connID 前两段是 sys:uid
	parts := strings.SplitN(connID, ":", 3)
	if len(parts) < 2 {
		return
	}
	_ = utils.SAdd(onlineKey("users"), parts[1])
	_ = utils.Expire(onlineKey("users"), onlineKeyTTL)

	// 连接开始时刻，断开时算时长
	_ = utils.Set(onlineConnKey(connID), strconv.FormatInt(time.Now().Unix(), 10), onlineKeyTTL)

	// 当前在线 ZSET，member 加时间戳分数
	utils.ZAdd(onlineKeyCurrent(), &redis.Z{Score: float64(time.Now().Unix()), Member: connID})
	utils.Expire(onlineKeyCurrent(), onlineKeyTTL)

	t.SamplePeak()
}

// OnDisconnect WS 连接断开，时长累加到该用户当日分钟数
func (t *OnlineTracker) OnDisconnect(connID string) {
	startRaw, err := utils.Get(onlineConnKey(connID))
	if err == nil && startRaw != "" {
		if start, pErr := strconv.ParseInt(startRaw, 10, 64); pErr == nil {
			minutes := (time.Now().Unix() - start) / 60
			if minutes > 0 {
				uid := connUID(connID)
				if uid != "" {
					utils.HIncrBy(onlineKey("mins"), uid, minutes)
					utils.Expire(onlineKey("mins"), onlineKeyTTL)
				}
			}
		}
	}
	_ = utils.Del(onlineConnKey(connID))
	utils.ZRem(onlineKeyCurrent(), connID)
}

// CurrentOnline 当前在线连接数
func (t *OnlineTracker) CurrentOnline() int64 {
	return utils.ZCard(onlineKeyCurrent())
}

// PeakOnline 当日在线峰值
func (t *OnlineTracker) PeakOnline() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.peak
}

// DailyOnlineStats 当日在线汇总，统计任务固化时调用
type DailyOnlineStats struct {
	ActiveUsers  int64 // 当日连接过的用户数
	AvgOnlineMin int64 // 人均在线分钟，四舍五入
}

// DailyStats 读当日在线聚合值供落库
func (t *OnlineTracker) DailyStats() *DailyOnlineStats {
	users := utils.SCard(onlineKey("users"))
	mins := utils.HLen(onlineKey("mins"))
	avg := int64(0)
	if users > 0 && mins > 0 {
		total, _ := utils.HSumInt(onlineKey("mins"))
		avg = total / users
	}
	return &DailyOnlineStats{ActiveUsers: users, AvgOnlineMin: avg}
}

// SamplePeak 采样当前在线数，超过当日峰值则更新内存与 Redis
// OnConnect 与每分钟的采样任务都会调用
func (t *OnlineTracker) SamplePeak() {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := utils.ZCard(onlineKeyCurrent())
	if cur > t.peak {
		t.peak = cur
		_ = utils.Set(onlineKey("peak"), strconv.FormatInt(cur, 10), onlineKeyTTL)
	}
}

// RestorePeak 进程重启后从 Redis 恢复当日峰值，采样任务启动时调用一次
func (t *OnlineTracker) RestorePeak() {
	if raw, err := utils.Get(onlineKey("peak")); err == nil && raw != "" {
		if v, pErr := strconv.ParseInt(raw, 10, 64); pErr == nil {
			t.mu.Lock()
			t.peak = v
			t.mu.Unlock()
		}
	}
}

// SCardForDate 按日期读活跃用户数，历史天 key 已过期返回 0
func SCardForDate(date string) int64 {
	return utils.SCard(onlineActivePrefix + date + ":users")
}

// OnlineDateStats 按日期读在线汇总
type OnlineDateStats struct {
	AvgOnlineMin int64
	OnlinePeak   int64
}

// StatsForDate 按日期读人均在线分钟与峰值，历史天返回 0
func StatsForDate(date string) *OnlineDateStats {
	total, _ := utils.HSumInt(onlineActivePrefix + date + ":mins")
	users := utils.SCard(onlineActivePrefix + date + ":users")
	avg := int64(0)
	if users > 0 {
		avg = total / users
	}
	peak := int64(0)
	if raw, err := utils.Get(onlineActivePrefix + date + ":peak"); err == nil && raw != "" {
		if v, pErr := strconv.ParseInt(raw, 10, 64); pErr == nil {
			peak = v
		}
	}
	return &OnlineDateStats{AvgOnlineMin: avg, OnlinePeak: peak}
}

// onlineConnKey 单连接开始时刻 key
func onlineConnKey(connID string) string {
	return onlineActivePrefix + "conn:" + connID
}

// onlineKeyCurrent 当前在线 ZSET，跨天沿用由 TTL 控制
func onlineKeyCurrent() string {
	return onlineActivePrefix + "current"
}

// connID 形如 uid:xxx，取 uid 段
func connUID(connID string) string {
	for i, r := range connID {
		if r == ':' {
			return connID[:i]
		}
	}
	return ""
}
