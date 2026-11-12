package utils

import (
	"arkos/internal/config"
	"arkos/internal/core/initializer"
	"arkos/internal/global"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/golang-jwt/jwt/v5"
)

// TokenType token 类型
type TokenType string

const (
	// TokenTypeAccess 访问令牌（短期，业务接口鉴权用）
	TokenTypeAccess TokenType = "access"
	// TokenTypeRefresh 刷新令牌（长期，用于换取新 access）
	TokenTypeRefresh TokenType = "refresh"
)

// 黑名单 / 类型校验相关错误。
var (
	ErrTokenRevoked   = errors.New("token 已被吊销")
	ErrTokenTypeError = errors.New("token 类型错误")
	ErrTokenExpired   = errors.New("token 已过期")
	ErrTokenInvalid   = errors.New("token 无效")
)

// stripBearer 去掉 Bearer 前缀，大小写不敏感
func stripBearer(token string) string {
	token = strings.TrimSpace(token)
	if strings.HasPrefix(strings.ToLower(token), "bearer ") {
		return strings.TrimSpace(token[7:])
	}
	return token
}

// jwtParams 签发与校验参数（密钥 + issuer + audience）
type jwtParams struct {
	secret   string
	issuer   string
	audience string
}

// params 取 jwt 配置；issuer/audience 未配置时以 arkos 兜底
func params() jwtParams {
	j := config.Config.JWT
	issuer, audience := j.Issuer, j.Audience
	if issuer == "" {
		issuer = "arkos"
	}
	if audience == "" {
		audience = "arkos"
	}
	return jwtParams{secret: j.Secret, issuer: issuer, audience: audience}
}

// sysSubjectPrefix token subject 前缀，subject 形如 sys:<id>，
// 带前缀的命名空间让 Redis 黑名单与版本号 key 天然隔离
const sysSubjectPrefix = "sys:"

// SysSubject 用户 ID → token subject
func SysSubject(userID uint64) string {
	return sysSubjectPrefix + strconv.FormatUint(userID, 10)
}

// ParseSysSubject token subject → 用户 ID
func ParseSysSubject(subject string) (uint64, error) {
	if !strings.HasPrefix(subject, sysSubjectPrefix) {
		return 0, errors.New("非法的令牌主体")
	}
	id, err := strconv.ParseUint(strings.TrimPrefix(subject, sysSubjectPrefix), 10, 64)
	if err != nil || id == 0 {
		return 0, errors.New("非法的令牌主体")
	}
	return id, nil
}

// ProClaims 双 token 的声明结构
type ProClaims struct {
	Type                 string `json:"typ"`                // access / refresh
	Version              int64  `json:"ver,omitempty"`      // 用户 token 版本号（整体失效用）
	Platform             string `json:"platform,omitempty"` // 业务扩展：终端平台等
	MustChangePwd        bool   `json:"mcp,omitempty"`      // 首次登录强制改密标志（改密成功后重新签发即为 false）
	SessionState         string `json:"sid,omitempty"`      // 登录会话标识，一次登录到整轮刷新轮换期内不变，刷新时透传继承
	jwt.RegisteredClaims        // sub / iss / aud / iat / exp / jti(id)
}

// TokenOption 签发时的可选配置
type TokenOption func(*ProClaims)

// WithPlatform 设置终端平台
func WithPlatform(platform string) TokenOption {
	return func(c *ProClaims) { c.Platform = platform }
}

// WithMustChangePwd 设置强制改密标志（登录时从 sys_user.must_change_pwd 带入）
func WithMustChangePwd(val bool) TokenOption {
	return func(c *ProClaims) { c.MustChangePwd = val }
}

// WithSessionState 设置登录会话标识，刷新 token 时从旧 claims 继承
func WithSessionState(sid string) TokenOption {
	return func(c *ProClaims) { c.SessionState = sid }
}

// TokenPair 登录成功后返回的令牌对
type TokenPair struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`         // access token 有效期，秒
	RefreshExpiresIn int64  `json:"refresh_expires_in"` // refresh token 有效期，秒
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`        // Authorization 头前缀，固定 Bearer，前端用 token_type 加空格加 token 拼头
	NotBeforePolicy  int    `json:"not-before-policy"` // OAuth2 标准响应占位字段，固定 0
	SessionState     string `json:"session_state"`     // 登录会话标识，同一会话内刷新 token 后不变
	Scope            string `json:"scope"`             // 授权范围，固定 profile
}

// 签发
func createToken(p jwtParams, subject string, typ TokenType, ttl time.Duration, opts ...TokenOption) (string, error) {
	// ver 闭环：签发时把当前用户版本号写进 token
	ver, err := GetUserTokenVersion(subject)
	if err != nil {
		return "", err
	}
	now := time.Now()
	claims := &ProClaims{
		Type:    string(typ),
		Version: ver,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   subject,
			Issuer:    p.issuer,
			Audience:  jwt.ClaimStrings{p.audience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			ID:        genJti(subject),
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(claims)
		}
	}
	token := jwt.NewWithClaims(signingMethod(), claims)
	return token.SignedString([]byte(p.secret))
}

// CreateTokenPair 一次性签发 access + refresh（登录常用），有效期取 jwt 配置
func CreateTokenPair(subject string, opts ...TokenOption) (*TokenPair, error) {
	p := params()
	mins := config.Config.JWT.AccessExpireMinutes
	if mins <= 0 {
		mins = 120
	}
	days := config.Config.JWT.RefreshExpireDays
	if days <= 0 {
		days = 30
	}
	// 一次登录生成一个会话标识，access 与 refresh 共用，刷新轮换时继承
	sid := randHex(16)
	opts = append(opts, WithSessionState(sid))
	access, err := createToken(p, subject, TokenTypeAccess, time.Duration(mins)*time.Minute, opts...)
	if err != nil {
		return nil, err
	}
	refresh, err := createToken(p, subject, TokenTypeRefresh, time.Duration(days)*24*time.Hour, opts...)
	if err != nil {
		return nil, err
	}
	return &TokenPair{
		AccessToken:      access,
		ExpiresIn:        int64(mins) * 60,
		RefreshExpiresIn: int64(days) * 24 * 3600,
		RefreshToken:     refresh,
		TokenType:        "Bearer",
		NotBeforePolicy:  0,
		SessionState:     sid,
		Scope:            "profile",
	}, nil
}

// =========================================================
// 解码 / 校验
// =========================================================

// DecodeToken 解码并校验 token
//   - expectedType 非空时校验 typ 是否匹配（例如业务接口只接受 access）；
//   - verifyBlacklist=true 时再查 Redis：黑名单（按 jti）+ 用户版本号（整体失效）+ 白名单（会话必须存在）
//
// 可能返回的错误：ErrTokenInvalid / ErrTokenExpired / ErrTokenTypeError / ErrTokenRevoked
func DecodeToken(tokenStr string, expectedType TokenType, verifyBlacklist bool) (*ProClaims, error) {
	p := params()
	tokenStr = stripBearer(tokenStr)
	claims := &ProClaims{}
	token, err := jwt.ParseWithClaims(tokenStr, claims, hmacKeyFunc(p),
		jwt.WithIssuer(p.issuer),
		jwt.WithAudience(p.audience),
	)
	if err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return nil, ErrTokenExpired
		}
		return nil, fmt.Errorf("%w: %v", ErrTokenInvalid, err)
	}
	if token == nil || !token.Valid {
		return nil, ErrTokenInvalid
	}
	if expectedType != "" && claims.Type != string(expectedType) {
		return nil, fmt.Errorf("%w: 期望 %s，实际 %s", ErrTokenTypeError, expectedType, claims.Type)
	}
	if verifyBlacklist {
		if initializer.RedisDb == nil {
			// Redis 不可用：降级为仅签名/过期/类型校验，跳过黑名单与版本校验
			return claims, nil
		}
		// 单 token 黑名单（按 jti）
		if claims.ID != "" {
			exists, err := redisExists(blacklistKey(claims.ID))
			if err != nil {
				return nil, err
			}
			if exists {
				return nil, ErrTokenRevoked
			}
		}
		// ver 闭环：token 内版本号必须等于 Redis 当前版本号
		curVer, err := GetUserTokenVersion(claims.Subject)
		if err != nil {
			return nil, err
		}
		if claims.Version != curVer {
			return nil, ErrTokenRevoked
		}
		// 白名单：会话必须存在（登录时写入，登出/刷新时删除）
		// 没有 session 记录 = 未登录或会话已被踢出
		if claims.ID != "" {
			active, err := redisExists(sessionWhilelistKey(claims.ID))
			if err != nil {
				return nil, err
			}
			if !active {
				return nil, ErrTokenRevoked
			}
		}
	}
	return claims, nil
}

// =========================================================
// 黑名单（登出 / 改密 / 踢人下线）
// =========================================================

// RevokeToken 将单个 token 加入黑名单，TTL 与其剩余有效期一致
func RevokeToken(tokenStr string) error {
	p := params()
	tokenStr = stripBearer(tokenStr)
	claims := &ProClaims{}
	token, err := jwt.ParseWithClaims(tokenStr, claims, hmacKeyFunc(p),
		jwt.WithIssuer(p.issuer),
		jwt.WithAudience(p.audience),
	)
	if err != nil && !errors.Is(err, jwt.ErrTokenExpired) {
		return fmt.Errorf("%w: %v", ErrTokenInvalid, err)
	}
	if token == nil {
		return ErrTokenInvalid
	}
	jti := claims.ID
	if jti == "" {
		return errors.New("token 缺少 jti，无法吊销")
	}
	ttl := time.Second
	if claims.ExpiresAt != nil {
		if remaining := time.Until(claims.ExpiresAt.Time); remaining > time.Second {
			ttl = remaining
		}
	}
	if initializer.RedisDb == nil {
		return errors.New("Redis 不可用，无法吊销 token")
	}
	return initializer.RedisDb.Set(global.Ctx, blacklistKey(jti), "1", ttl).Err()
}

// =========================================================
// 白名单 / 会话（登录写入，刷新/登出删除）
// =========================================================

// SessionInfo 白名单会话信息
type SessionInfo struct {
	UserID   string `json:"user_id"`
	UserName string `json:"user_name,omitempty"`
	LoginAt  string `json:"login_at"`
	Platform string `json:"platform,omitempty"`
}

// StoreSession 将 token 写入白名单，TTL 跟随 token 的 exp
func StoreSession(tokenStr string, info *SessionInfo) error {
	p := params()
	tokenStr = stripBearer(tokenStr)
	claims := &ProClaims{}
	token, err := jwt.ParseWithClaims(tokenStr, claims, hmacKeyFunc(p),
		jwt.WithIssuer(p.issuer),
		jwt.WithAudience(p.audience),
	)
	if err != nil && !errors.Is(err, jwt.ErrTokenExpired) {
		return fmt.Errorf("%w: %v", ErrTokenInvalid, err)
	}
	if token == nil {
		return ErrTokenInvalid
	}
	jti := claims.ID
	if jti == "" {
		return errors.New("token 缺少 jti，无法写入会话")
	}
	ttl := time.Second
	if claims.ExpiresAt != nil {
		if remaining := time.Until(claims.ExpiresAt.Time); remaining > time.Second {
			ttl = remaining
		}
	}
	data, err := json.Marshal(info)
	if err != nil {
		return fmt.Errorf("序列化会话信息失败: %w", err)
	}
	if initializer.RedisDb == nil {
		return errors.New("Redis 不可用，无法记录会话")
	}
	return initializer.RedisDb.Set(global.Ctx, sessionWhilelistKey(jti), string(data), ttl).Err()
}

// DeleteSession 从白名单移除会话
func DeleteSession(tokenStr string) error {
	p := params()
	tokenStr = stripBearer(tokenStr)
	claims := &ProClaims{}
	token, err := jwt.ParseWithClaims(tokenStr, claims, hmacKeyFunc(p),
		jwt.WithIssuer(p.issuer),
		jwt.WithAudience(p.audience),
	)
	if err != nil && !errors.Is(err, jwt.ErrTokenExpired) {
		// 已损坏的 token 没法定位 jti，跳过即可
		return nil
	}
	if token == nil {
		return nil
	}
	jti := claims.ID
	if jti == "" {
		return nil
	}
	if initializer.RedisDb == nil {
		return nil // Redis 不可用，会话本就未持久化，静默跳过
	}
	return initializer.RedisDb.Del(global.Ctx, sessionWhilelistKey(jti)).Err()
}

// RevokeUserTokens 使该 subject 所有已签发 token 立即失效，版本号 +1
// 适用于改密码、踢人下线、封号等场景，subject 传 sys:<id>
func RevokeUserTokens(subject string) (int64, error) {
	if initializer.RedisDb == nil {
		return 0, errors.New("Redis 不可用，无法使 token 整体失效")
	}
	return initializer.RedisDb.Incr(global.Ctx, userVerKey(subject)).Result()
}

// GetUserTokenVersion 读取用户当前 token 版本号，不存在则返回 0
func GetUserTokenVersion(subject string) (int64, error) {
	if initializer.RedisDb == nil {
		return 0, nil
	}
	v, err := initializer.RedisDb.Get(global.Ctx, userVerKey(subject)).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return v, err
}

// =========================================================
// 内部辅助方法
// =========================================================

func blacklistKey(jti string) string {
	return config.Config.JWT.BlacklistPrefix + jti
}

// sessionWhilelistKey 白名单 key：复用 WhilelistPrefix
func sessionWhilelistKey(jti string) string {
	return config.Config.JWT.WhilelistPrefix + jti
}

func userVerKey(subject string) string {
	return config.Config.JWT.UserVerPrefix + subject
}

func redisExists(key string) (bool, error) {
	if initializer.RedisDb == nil {
		return false, nil
	}
	n, err := initializer.RedisDb.Exists(global.Ctx, key).Result()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// hmacKeyFunc 只允许 HMAC 系列算法，防止 alg 混淆攻击
func hmacKeyFunc(p jwtParams) jwt.Keyfunc {
	return func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("非预期签名算法: %v", t.Header["alg"])
		}
		return []byte(p.secret), nil
	}
}

func signingMethod() jwt.SigningMethod {
	if m := jwt.GetSigningMethod(config.Config.JWT.Algorithm); m != nil {
		return m
	}
	return jwt.SigningMethodHS256
}

// randHex 生成 n 字节随机数的 hex 串，随机源不可用时回退到当前时间戳
func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

// genJti 生成 jti（subject + 随机 hex），用于黑名单定位
func genJti(subject string) string {
	return subject + ":" + randHex(16)
}
