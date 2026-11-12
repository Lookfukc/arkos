package utils

// GetDeviceNameFromSource 辅助函数
func GetDeviceNameFromSource(source string) string {
	deviceMap := map[string]string{
		"pc":          "web浏览器",
		"ios":         "iPhone/iPad",
		"android":     "Android手机",
		"windows":     "Windows客户端",
		"mac":         "Mac客户端",
		"linux":       "Linux客户端",
		"h5":          "H5页面",
		"miniprogram": "小程序",
	}

	if device, ok := deviceMap[source]; ok {
		return device
	}
	return source
}
