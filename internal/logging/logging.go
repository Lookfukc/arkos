// Package logging 提供进程级日志：标准库 slog，文本或 JSON 两种输出，不引第三方日志库。
package logging

import (
	"log/slog"
	"os"
	"strings"
)

// New 按级别与格式创建日志器，输出到标准输出（容器里由 docker logs 收集）。
func New(level, format string) *slog.Logger {
	var lv slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{Level: lv}
	if strings.EqualFold(format, "json") {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}
