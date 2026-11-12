package common

import "strconv"

// FilterZeroIDs 过滤掉 JSON null 反序列化成的 0 值
func FilterZeroIDs(ids []uint64) []uint64 {
	n := 0
	for _, id := range ids {
		if id > 0 {
			ids[n] = id
			n++
		}
	}
	return ids[:n]
}

// ParseUint64Slice 把字符串 ID 列表（前端传 Snowflake id 时为避免 JS Number
// 精度丢失，统一用字符串）转换回 []uint64。
// 解析失败的项会被跳过（不会阻塞写入），结果保持原顺序。
func ParseUint64Slice(ss []string) []uint64 {
	if len(ss) == 0 {
		return nil
	}
	out := make([]uint64, 0, len(ss))
	for _, s := range ss {
		if s == "" {
			continue
		}
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	return out
}

// FormatUint64Slice 把 []uint64 转成 []string（用于响应 JSON 时保留精度）。
func FormatUint64Slice(ids []uint64) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, strconv.FormatUint(id, 10))
	}
	return out
}
