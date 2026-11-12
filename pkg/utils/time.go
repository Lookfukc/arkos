package utils

import "time"

// DefaultTimeLayout 默认时间格式化布局（YYYY-MM-DD HH:MM:SS）
const DefaultTimeLayout = "2006-01-02 15:04:05"

// FormatTime 格式化时间为字符串。
// 零值（time.Time{}）返回空字符串，便于 JSON 序列化时不展示无意义时间。
func FormatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(DefaultTimeLayout)
}

// FormatTimePtr 格式化 *time.Time。
// nil 指针或零值都返回空字符串。
func FormatTimePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.Format(DefaultTimeLayout)
}

// FormatTimeWithLayout 使用自定义布局格式化时间；零值返回空字符串。
func FormatTimeWithLayout(t time.Time, layout string) string {
	if t.IsZero() {
		return ""
	}
	if layout == "" {
		layout = DefaultTimeLayout
	}
	return t.Format(layout)
}
