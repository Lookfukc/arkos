package utils

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

type RecordingInfo struct {
	OSName        string // "windows" / "darwin" / "linux"
	RecordingPath string // e.g. C:\Users\xx\meetingMIS or /Users/xx/meetingMIS
}

// GetOrCreateRecordingPath 会返回一个跨平台的用户home目录下的 meetingMIS 路径；若不存在则创建
func GetOrCreateRecordingPath() (RecordingInfo, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return RecordingInfo{}, fmt.Errorf("无法获取用户家目录: %w", err)
	}
	target := filepath.Join(home, "meetingMIS")
	// 0755：目录可读可执行，只有所有者可写；Windows 会忽略 POSIX 权限位
	if err := os.MkdirAll(target, 0755); err != nil {
		return RecordingInfo{}, fmt.Errorf("创建录制目录失败: %w", err)
	}

	name := prettyOSName(runtime.GOOS)

	return RecordingInfo{
		OSName:        name, // windows / darwin / linux
		RecordingPath: target,
	}, nil
}

func prettyOSName(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	default:
		return goos
	}
}
