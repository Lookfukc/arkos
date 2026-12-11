// Package config 读取运行配置。全部来自环境变量（与 MinIO 的做法一致，不依赖配置文件），
// 容器里一个镜像加几个 ARKOS_* 变量即可运行。
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config 是 arkos 的全部运行配置。
type Config struct {
	DataDir        string        // 数据目录：元数据库与对象内容都在这里
	Address        string        // S3 数据口监听地址
	ConsoleAddress string        // 管理口监听地址（控制台静态页 + 管理接口）
	PublicURL      string        // S3 数据口对外地址，生成预签名链接用；为空则按请求的 Host 推断
	Region         string        // S3 区域；验签时以请求里带的区域为准，这里只用于对外展示
	AdminUser      string        // 首次启动时创建管理员用的用户名
	AdminPassword  string        // 首次启动时创建管理员用的密码；为空则随机生成并在启动日志里打印一次
	SecretKey      string        // 管理口令牌的签名密钥；为空则随机生成并落库
	AccessTTL      time.Duration // 管理口 access token 有效期
	RefreshTTL     time.Duration // 管理口 refresh token 有效期
	LogLevel       string        // debug | info | warn | error
	LogFormat      string        // text | json
	CORSOrigins    []string      // S3 数据口允许的跨域来源
	TrustProxy     bool          // 是否信任反向代理传来的 X-Forwarded-For / X-Forwarded-Proto
}

// Load 从环境变量读取配置并校验。
func Load() (*Config, error) {
	c := &Config{
		DataDir: env("ARKOS_DATA_DIR", "./data"),
		Address: env("ARKOS_ADDRESS", ":9000"),
		// 管理口默认只监听本机回环地址：直接运行二进制时，别的机器连不上控制台。
		// 要远程管理就显式改成 ":9001"，或者走 SSH 隧道 / 反向代理。
		ConsoleAddress: env("ARKOS_CONSOLE_ADDRESS", "127.0.0.1:9001"),
		PublicURL:      strings.TrimRight(env("ARKOS_PUBLIC_URL", ""), "/"),
		Region:         env("ARKOS_REGION", "us-east-1"),
		AdminUser:      env("ARKOS_ADMIN_USER", "admin"),
		AdminPassword:  os.Getenv("ARKOS_ADMIN_PASSWORD"),
		SecretKey:      os.Getenv("ARKOS_SECRET_KEY"),
		AccessTTL:      2 * time.Hour,
		RefreshTTL:     7 * 24 * time.Hour,
		LogLevel:       env("ARKOS_LOG_LEVEL", "info"),
		LogFormat:      env("ARKOS_LOG_FORMAT", "text"),
		CORSOrigins:    splitList(env("ARKOS_CORS_ORIGINS", "*")),
		TrustProxy:     envBool("ARKOS_TRUST_PROXY", false),
	}

	var err error
	if c.AccessTTL, err = envDuration("ARKOS_ACCESS_TOKEN_TTL", c.AccessTTL); err != nil {
		return nil, err
	}
	if c.RefreshTTL, err = envDuration("ARKOS_REFRESH_TOKEN_TTL", c.RefreshTTL); err != nil {
		return nil, err
	}

	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		return nil, fmt.Errorf("ARKOS_LOG_LEVEL 取值非法: %q（可选 debug/info/warn/error）", c.LogLevel)
	}
	switch strings.ToLower(c.LogFormat) {
	case "text", "json":
	default:
		return nil, fmt.Errorf("ARKOS_LOG_FORMAT 取值非法: %q（可选 text/json）", c.LogFormat)
	}
	if c.AccessTTL < time.Minute || c.RefreshTTL < c.AccessTTL {
		return nil, errors.New("ARKOS_ACCESS_TOKEN_TTL 至少 1m，且 ARKOS_REFRESH_TOKEN_TTL 不能短于它")
	}
	if len(c.AdminPassword) > 0 && len(c.AdminPassword) < 8 {
		return nil, errors.New("ARKOS_ADMIN_PASSWORD 至少 8 位；不设则随机生成")
	}
	return c, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envBool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return def
		}
		return b
	}
	return def
}

func envDuration(key string, def time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s 取值非法: %q（写成 30m、2h、168h 这类时长）", key, v)
	}
	return d, nil
}

func splitList(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
