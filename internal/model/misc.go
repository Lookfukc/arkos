package model

import (
	"errors"
	"strconv"
)

// BootstrapPasswordKey 是「自动生成的初始密码」这项设置的名字。
// 没设 ARKOS_ADMIN_PASSWORD 时首次启动会生成一个密码，改掉之前每次启动都照样打印。
const BootstrapPasswordKey = "bootstrap_password"

// ErrSettingNotFound：要取的那项设置不存在。
var ErrSettingNotFound = errors.New("setting not found")

// ShardID 是分区编号在记录和接口里的写法（十进制）。
func ShardID(id uint64) string { return strconv.FormatUint(id, 10) }

// ValidNodeID 判断节点名合不合法：字母、数字、点、下划线、连字符，1–63 位。
func ValidNodeID(id string) bool {
	if len(id) == 0 || len(id) > 63 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}
