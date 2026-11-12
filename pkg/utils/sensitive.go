package utils

import (
	"arkos/internal/config"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"unicode"
)

var (
	ErrSensitiveKeyNotConfigured = errors.New("敏感数据加密密钥未配置")
	ErrInvalidCiphertext         = errors.New("密文格式不合法")
)

// aesBlock 解析主密钥并返回 AES block cipher
// aes_key 可写 base64(32字节)，也可直接写 32 字节原文
func aesBlock() (cipher.Block, error) {
	raw := config.Config.Security.AesKey
	if raw == "" {
		return nil, ErrSensitiveKeyNotConfigured
	}
	if key, err := base64.StdEncoding.DecodeString(raw); err == nil && len(key) == 32 {
		return aes.NewCipher(key)
	}
	if len(raw) != 32 {
		return nil, errors.New("aes_key 必须为 32 字节（base64 解码后或原文）")
	}
	return aes.NewCipher([]byte(raw))
}

func EncryptAESGCM(plain string) ([]byte, error) {
	block, err := aesBlock()
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}

	return gcm.Seal(nonce, nonce, []byte(plain), nil), nil
}

// DecryptAESGCM 解密 EncryptAESGCM 产出的密文
func DecryptAESGCM(ct []byte) (string, error) {
	if len(ct) == 0 {
		return "", nil
	}
	block, err := aesBlock()
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(ct) < ns+gcm.Overhead() {
		return "", ErrInvalidCiphertext
	}
	plain, err := gcm.Open(nil, ct[:ns], ct[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// hmacSHA256 用 hmac_key 计算 hex 摘要
func hmacSHA256(text string) string {
	mac := hmac.New(sha256.New, []byte(config.Config.Security.HmacKey))
	mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

// NormalizePhone 只保留数字，去掉 +86/86 前缀
func NormalizePhone(phone string) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, strings.TrimSpace(phone))
	s = strings.TrimPrefix(s, "86") // 去掉国内长途前缀
	return s
}

// NormalizeEmail trim + 小写
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// ============== 手机号三件套 ==============
func EncryptPhone(plain string) ([]byte, error) {
	if plain == "" {
		return nil, nil
	}
	return EncryptAESGCM(NormalizePhone(plain))
}

// HmacText 通用文本 HMAC 查重值，用于第三方 openid 与 unionid 等标识
func HmacText(plain string) string {
	if plain == "" {
		return ""
	}
	return hmacSHA256(plain)
}

func HmacPhone(plain string) string {
	if plain == "" {
		return ""
	}
	return hmacSHA256(NormalizePhone(plain))
}

// MaskPhone 138****8000
func MaskPhone(plain string) string {
	s := NormalizePhone(plain)
	if len(s) < 7 {
		return strings.Repeat("*", len(s))
	}
	return s[:3] + "****" + s[len(s)-4:]
}

// ============== 邮箱三件套 ==============

func EncryptEmail(plain string) ([]byte, error) {
	if plain == "" {
		return nil, nil
	}
	return EncryptAESGCM(NormalizeEmail(plain))
}

func HmacEmail(plain string) string {
	if plain == "" {
		return ""
	}
	return hmacSHA256(NormalizeEmail(plain))
}

// MaskEmail 首字符 + *** + @domain，如 t***@example.com
func MaskEmail(plain string) string {
	s := NormalizeEmail(plain)
	at := strings.IndexByte(s, '@')
	if at <= 0 || at == len(s)-1 {
		// 不像邮箱，整体掩一半
		return maskGeneric(s)
	}
	return string(s[0]) + "***" + s[at:]
}

func maskGeneric(s string) string {
	if len(s) <= 2 {
		return strings.Repeat("*", len(s))
	}
	return string(s[0]) + strings.Repeat("*", len(s)-2) + string(s[len(s)-1])
}

// ============== 身份证三件套 ==============

// EncryptIDCard 身份证加密：先 NormalizeIDCard 再 AES-256-GCM。
func EncryptIDCard(plain string) ([]byte, error) {
	if plain == "" {
		return nil, nil
	}
	return EncryptAESGCM(NormalizeIDCard(plain))
}

// HmacIDCard 身份证 HMAC，用于按身份证查重/检索（实名认证场景）。
func HmacIDCard(plain string) string {
	if plain == "" {
		return ""
	}
	return hmacSHA256(NormalizeIDCard(plain))
}

// MaskIDCard 身份证脱敏：保留前 6 位地区码 + 后 4 位，中间 8 位（出生日期）掩码。
// 例：110101199001011234 → 110101********1234。
func MaskIDCard(plain string) string {
	s := NormalizeIDCard(plain)
	if len(s) != 18 {
		return maskGeneric(s)
	}
	return s[:6] + "********" + s[14:]
}

// ============== 家庭住址 ==============
// 住址无查重业务，故仅 enc + mask，不设 hash 字段。

// EncryptAddress 家庭住址加密：AES-256-GCM，原文仅 trim。
func EncryptAddress(plain string) ([]byte, error) {
	if plain == "" {
		return nil, nil
	}
	return EncryptAESGCM(strings.TrimSpace(plain))
}

// MaskAddress 家庭住址脱敏：保留前 6 个字符（通常省+市+区），其后用 *** 占位。
// 以 rune 计数，避免中文按字节截断。
func MaskAddress(plain string) string {
	rs := []rune(strings.TrimSpace(plain))
	if len(rs) <= 6 {
		return maskGeneric(string(rs))
	}
	return string(rs[:6]) + "***"
}

// DecryptIDCard / DecryptAddress 还原真实值（仅后台/申诉/合规审计等必要场景调用）
func DecryptIDCard(ct []byte) (string, error)  { return DecryptAESGCM(ct) }
func DecryptAddress(ct []byte) (string, error) { return DecryptAESGCM(ct) }

// DecryptPhone / DecryptEmail 还原真实值（仅后台/申诉等必要场景调用）
func DecryptPhone(ct []byte) (string, error) { return DecryptAESGCM(ct) }
func DecryptEmail(ct []byte) (string, error) { return DecryptAESGCM(ct) }

// EmailKey 拼接邮箱相关 Redis key，内部 HMAC 避免明文落入 Redis
func EmailKey(prefix, email string) string {
	return prefix + HmacEmail(email)
}

// PhoneKey 拼接手机号相关 Redis key
func PhoneKey(prefix, phone string) string {
	return prefix + HmacPhone(phone)
}
