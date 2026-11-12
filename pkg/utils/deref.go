package utils

// DerefString 安全解引用字符串指针，nil 返回空串
// 可空列读出 *string 后进 VO 前统一走这里，防 NULL 行 panic
func DerefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
