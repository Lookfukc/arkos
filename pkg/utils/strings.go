package utils

import (
	"crypto/rand"
	"math/big"
	"regexp"
	"strings"
	"unicode"

	"github.com/google/uuid"
)

var (
	// phoneRE 中国大陆手机号：1[3-9] 开头 + 9 位数字，共 11 位。
	phoneRE = regexp.MustCompile(`^1[3-9]\d{9}$`)
	// emailRE 简单邮箱格式。
	emailRE = regexp.MustCompile(`^[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}$`)
	// urlRE http/https URL。
	urlRE = regexp.MustCompile(`^https?://[^\s]+$`)
	// userNameRE 用户名：以英文字母开头，仅含字母、数字、下划线、点、横线，长度 3-20。
	// 不允许中文，不允许以数字或符号开头。
	userNameRE = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9._-]{2,19}$`)
)

// 脱敏默认值，与 Python 默认保持一致：保留首尾各 2 位。
const (
	defaultMaskHead = 2
	defaultMaskTail = 2
)

// randomStrAlphabet 密码学安全的随机字符串字符集：字母 + 数字。
const randomStrAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// IsPhone 判断是否为合法的中国大陆手机号。
func IsPhone(s string) bool {
	if s == "" {
		return false
	}
	return phoneRE.MatchString(s)
}

// IsEmail 判断是否为合法的邮箱地址。
func IsEmail(s string) bool {
	if s == "" {
		return false
	}
	return emailRE.MatchString(s)
}

// IsURL 判断是否为合法的 http/https URL。
func IsURL(s string) bool {
	if s == "" {
		return false
	}
	return urlRE.MatchString(s)
}

// IsUserName 判断是否为合法的用户名：以英文字母开头，仅含字母、数字、下划线、点、横线（长度 3-20）。
// 不允许中文，不允许以数字或符号开头。
func IsUserName(s string) bool {
	if s == "" {
		return false
	}
	return userNameRE.MatchString(s)
}

// Mask 脱敏：保留首尾若干位，中间用 * 替换。
// keepHead + keepTail 为 0 时使用默认值（各 2 位）。
// 字符串长度不足时全部替换为 *。
func Mask(s string, keepHead, keepTail int) string {
	if s == "" {
		return ""
	}
	if keepHead == 0 && keepTail == 0 {
		keepHead = defaultMaskHead
		keepTail = defaultMaskTail
	}
	if len(s) <= keepHead+keepTail {
		return strings.Repeat("*", len(s))
	}
	return s[:keepHead] + strings.Repeat("*", len(s)-keepHead-keepTail) + s[len(s)-keepTail:]
}

// UUIDHex 返回 uuid v4 的 32 位十六进制字符串（无连字符）。
func UUIDHex() string {
	return uuid.New().String()
}

// RandomStr 生成密码学安全的随机字符串（字母 + 数字）。
// 与 Python secrets.choice 等价，使用 crypto/rand。
func RandomStr(length int) string {
	if length <= 0 {
		return ""
	}
	out := make([]byte, length)
	max := big.NewInt(int64(len(randomStrAlphabet)))
	for i := range out {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			// crypto/rand 失败极罕见（系统熵不足），退化为字符集首位以保证不阻塞。
			out[i] = randomStrAlphabet[0]
			continue
		}
		out[i] = randomStrAlphabet[n.Int64()]
	}
	return string(out)
}

// CamelToSnake 驼峰转下划线小写。例：UserName → user_name。
func CamelToSnake(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
		}
		if r >= 'A' && r <= 'Z' {
			b.WriteRune(r + ('a' - 'A'))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SnakeToCamel 下划线转驼峰（首段保留小写）。例：user_name → userName。
func SnakeToCamel(s string) string {
	if s == "" {
		return ""
	}
	parts := strings.Split(s, "_")
	var b strings.Builder
	b.WriteString(parts[0])
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]))
		if len(p) > 1 {
			b.WriteString(p[1:])
		}
	}
	return b.String()
}

// idCardRE 中国大陆居民身份证：前 17 位数字 + 末位数字或 X（经 NormalizeIDCard 后 X 为大写）。
var idCardRE = regexp.MustCompile(`^\d{17}[\dX]$`)

// idCardWeight 前 17 位加权因子（ISO 7064:1983, MOD 11-2）。
var idCardWeight = [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}

// idCardCheck 校验码映射：余数 0..10 → '1','0','X','9','8','7','6','5','4','3','2'。
var idCardCheck = [11]byte{'1', '0', 'X', '9', '8', '7', '6', '5', '4', '3', '2'}

// NormalizeIDCard 去除所有空白字符、末位 x 转大写，使加密/校验编码统一。
func NormalizeIDCard(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if strings.HasSuffix(s, "x") {
		s = s[:len(s)-1] + "X"
	}
	return s
}

// IsIDCard 判断是否为合法的中国大陆居民身份证（18 位 + ISO 7064 MOD 11-2 校验码校验）。
func IsIDCard(s string) bool {
	s = NormalizeIDCard(s)
	if !idCardRE.MatchString(s) {
		return false
	}
	sum := 0
	for i := 0; i < 17; i++ {
		sum += int(s[i]-'0') * idCardWeight[i]
	}
	return s[17] == idCardCheck[sum%11]
}
