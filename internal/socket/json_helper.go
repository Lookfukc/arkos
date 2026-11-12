package socket

import "encoding/json"

// encodeJSON 内部小工具：序列化为字节数组
// 单独抽出便于 hub 测试时替换
func encodeJSON(v any) ([]byte, error) {
	return json.Marshal(v)
}
