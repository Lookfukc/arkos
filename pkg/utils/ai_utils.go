package utils

import (
	"fmt"
	"unicode/utf8"
)

// GenerateTitle 生成AI会话标题
func GenerateTitle(content string) string {
	// 移除换行符和多余空格
	content = RemoveExtraSpaces(content)

	// 获取前30个字符作为标题
	runes := []rune(content)
	if len(runes) > 30 {
		return string(runes[:30]) + "..."
	}
	return content
}

// TruncateString 截断字符串
func TruncateString(content string, maxLen int) string {
	runes := []rune(content)
	if len(runes) > maxLen {
		return string(runes[:maxLen]) + "..."
	}
	return content
}

// Uint64ToString uint64转字符串
func Uint64ToString(id uint64) string {
	return fmt.Sprintf("%d", id)
}

// RemoveExtraSpaces 移除多余的空格和换行
func RemoveExtraSpaces(s string) string {
	runes := []rune(s)
	result := make([]rune, 0, len(runes))
	prevSpace := false

	for _, r := range runes {
		if r == ' ' || r == '\n' || r == '\t' {
			if !prevSpace {
				result = append(result, ' ')
				prevSpace = true
			}
		} else {
			result = append(result, r)
			prevSpace = false
		}
	}

	return string(result)
}

// GetRunesLength 获取字符串的字符长度（而不是字节长度）
func GetRunesLength(s string) int {
	return utf8.RuneCountInString(s)
}
