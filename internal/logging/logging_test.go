package logging

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func logged(t *testing.T, format string, fn func(log *slog.Logger, ctx context.Context)) string {
	t.Helper()
	var buf bytes.Buffer
	var base slog.Handler
	if format == "json" {
		base = slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	} else {
		base = slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	}
	fn(slog.New(requestHandler{base}), context.Background())
	return buf.String()
}

func TestRequestIDIsAddedToLogsThatCarryIt(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		out := logged(t, format, func(log *slog.Logger, ctx context.Context) {
			ctx = WithRequestID(ctx, "abc123")
			if RequestID(ctx) != "abc123" {
				t.Fatalf("取出来的请求号不对: %q", RequestID(ctx))
			}
			log.InfoContext(ctx, "处理完了", "op", "GetObject")
			log.Warn("没有请求号的日志")
			log.With("comp", "store").ErrorContext(ctx, "带着字段的日志")
		})
		mark := "req=abc123"
		if format == "json" {
			mark = `"req":"abc123"`
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 3 {
			t.Fatalf("应当是三行日志，实际 %d:\n%s", len(lines), out)
		}
		if !strings.Contains(lines[0], mark) {
			t.Fatalf("%s：带请求号的日志要写上 %s:\n%s", format, mark, lines[0])
		}
		if strings.Contains(lines[1], "req") {
			t.Fatalf("%s：没有请求号的日志不该有 req:\n%s", format, lines[1])
		}
		if !strings.Contains(lines[2], mark) || !strings.Contains(lines[2], "comp") {
			t.Fatalf("%s：带字段的日志也要有请求号:\n%s", format, lines[2])
		}
	}
}

func TestRequestIDIsNotLoggedWhenAbsent(t *testing.T) {
	if RequestID(context.Background()) != "" {
		t.Fatal("没有请求号时应当是空串")
	}
	out := logged(t, "text", func(log *slog.Logger, ctx context.Context) {
		log.InfoContext(WithRequestID(ctx, ""), "空的请求号")
	})
	if strings.Contains(out, "req=") {
		t.Fatalf("空的请求号不该写进日志:\n%s", out)
	}
}
