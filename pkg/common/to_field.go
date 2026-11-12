package common

import (
	"reflect"
	"strings"
	"unicode"
)

// IsZero 判断是否为零值
func IsZero(v reflect.Value) bool {
	return v.IsZero()
}

// ToSnakeCase 将驼峰命名转为蛇形命名

func ToSnakeCase(str string) string {
	// 如果字段名已经包含下划线，直接返回
	if strings.Contains(str, "_") {
		return str
	}

	var result string
	for i, r := range str {
		// 如果是大写字母并且不是第一个字符，则添加下划线
		if i > 0 && unicode.IsUpper(r) {
			result += "_"
		}
		result += string(unicode.ToLower(r))
	}
	return result
}
