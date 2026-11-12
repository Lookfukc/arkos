package utils

import "time"

// 登录防爆破，按账号维度 Redis 计数，时间窗内失败达到上限即锁定
// App 端与管理端共用，scope 参数区分命名空间
const loginFailPrefix = "arkos:loginfail:"

// LoginFailKey 生成登录失败计数 key
// scope 取 app 或 admin，account 为登录账号
func LoginFailKey(scope, account string) string {
	return loginFailPrefix + scope + ":" + account
}

// IsLoginLocked 是否已被锁定，失败次数达到 maxFails 即锁
// Redis 异常时不拦截登录，避免缓存故障导致全员无法登录
func IsLoginLocked(key string, maxFails int64) bool {
	n, err := GetInt(key)
	if err != nil {
		return false
	}
	return n >= maxFails
}

// RecordLoginFail 记一次失败并只在首次设置过期，形成固定时间窗
func RecordLoginFail(key string, window time.Duration) {
	n, err := Incr(key)
	if err != nil {
		return
	}
	if n == 1 {
		_ = Expire(key, window)
	}
}

// ClearLoginFail 登录成功后清空失败计数
func ClearLoginFail(key string) {
	_ = Del(key)
}
