// Package logging 提供进程级日志：标准库 slog，文本或 JSON 两种输出，不引第三方日志库。
// 用带请求号的 ctx 记的日志会多一个 req 字段，同一个请求的日志靠它对上。
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
)

// New 按级别与格式创建日志器，输出到标准输出（容器里由 docker logs 收集）。
func New(level, format string) *slog.Logger { return NewWriter(os.Stdout, level, format) }

// NewWriter 按级别与格式创建日志器，日志写到 w。
func NewWriter(w io.Writer, level, format string) *slog.Logger {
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
	var base slog.Handler
	if strings.EqualFold(format, "json") {
		base = slog.NewJSONHandler(w, opts)
	} else {
		base = slog.NewTextHandler(w, opts)
	}
	return slog.New(requestHandler{base})
}

type requestKey struct{}

// WithRequestID 把请求号记进 ctx：之后用这个 ctx 记的日志都带上 req=请求号。
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestKey{}, id)
}

// RequestID 取 ctx 里的请求号；没有时是空串。
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestKey{}).(string)
	return id
}

// requestHandler 给用带请求号的 ctx 记的日志补上 req 字段。
type requestHandler struct{ slog.Handler }

func (h requestHandler) Handle(ctx context.Context, r slog.Record) error {
	if id := RequestID(ctx); id != "" {
		r.AddAttrs(slog.String("req", id))
	}
	return h.Handler.Handle(ctx, r)
}

func (h requestHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return requestHandler{h.Handler.WithAttrs(a)}
}

func (h requestHandler) WithGroup(name string) slog.Handler {
	return requestHandler{h.Handler.WithGroup(name)}
}
