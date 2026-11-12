package utils

import "strconv"

// ConvertToUint64 通用类型转换
func ConvertToUint64(value interface{}) uint64 {
	switch v := value.(type) {
	case uint64:
		return v
	case uint:
		return uint64(v)
	case uint32:
		return uint64(v)
	case int64:
		if v >= 0 {
			return uint64(v)
		}
	case int:
		if v >= 0 {
			return uint64(v)
		}
	case float64:
		if v >= 0 {
			return uint64(v)
		}
	case string:
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// ParseUint64Slice 字符串 ID 列表转 uint64 列表，跳过无法解析的项
// 雪花 ID 超出 JS 安全整数，前端全链用字符串提交，服务层入口统一转换
func ParseUint64Slice(ids []string) []uint64 {
	out := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if n, err := strconv.ParseUint(id, 10, 64); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

// Uint64sToStrings 数字 ID 列表转字符串列表，VO 返回与前端全链字符串对齐
func Uint64sToStrings(ids []uint64) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, strconv.FormatUint(id, 10))
	}
	return out
}
