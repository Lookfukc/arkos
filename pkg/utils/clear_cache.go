package utils

import (
	"fmt"
	"strings"
)

// ClearCachesByTemplate 通用模版清理方法
// id: 业务ID
// patterns: 包含 %d 的 Key 模版列表
func ClearCachesByTemplate(id uint64, patterns ...string) error {
	if len(patterns) == 0 {
		return nil
	}

	var exactKeys []string
	var patternKeys []string

	for _, p := range patterns {
		key := fmt.Sprintf(p, id)
		if strings.Contains(key, "*") {
			patternKeys = append(patternKeys, key)
		} else {
			exactKeys = append(exactKeys, key)
		}
	}

	// 精确 key 直接批量删
	if len(exactKeys) > 0 {
		if err := PatchDel(exactKeys...); err != nil {
			return err
		}
	}

	// pattern key 先 SCAN 再删
	for _, pattern := range patternKeys {
		if err := DelPatterns(pattern); err != nil {
			return err
		}
	}

	return nil
}
