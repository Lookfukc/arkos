package utils

import (
	"encoding/hex"
	"fmt"
	"math/rand"
	"time"
)

// GenerateRandomNickname 生成随机昵称（英文+数字，10位）
func GenerateRandomNickname() string {
	const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	const length = 10

	rand.Seed(time.Now().UnixNano())

	result := make([]byte, length)
	for i := range result {
		result[i] = charset[rand.Intn(len(charset))]
	}
	return string(result)
}

// GenerateRandomCode 生成随机验证码
func GenerateRandomCode(length int) string {
	m := int32(1)
	for i := 0; i < length; i++ {
		m *= 10
	}
	code := rand.New(rand.NewSource(time.Now().UnixNano())).Int31n(m)
	return fmt.Sprintf("%0*d", length, code)
}

// RandomSuffix 生成 8 字节随机十六进制后缀，避免并发上传同名文件冲突
func RandomSuffix() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// GenerateRandomToken 生成 n 字节的随机 hex 字符串（用于一次性凭证，如找回密码 ticket）
func GenerateRandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// GenerateShortCode 用 crypto/rand 生成 base62 随机短码
func GenerateShortCode(shortCodeLen int, shortCodeAlph string) (string, error) {
	b := make([]byte, shortCodeLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = shortCodeAlph[b[i]%byte(len(shortCodeAlph))]
	}
	return string(b), nil
}
