package main

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
)

func quietLog() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// 整群一起重启的时候根分区头几秒没有主节点：这不该让进程退出，要等它选出来。
func TestBootstrapAdminWaitsForTheRootShard(t *testing.T) {
	calls := 0
	password, err := bootstrapAdmin(context.Background(), quietLog(), func(context.Context) (string, error) {
		calls++
		switch calls {
		case 1:
			return "", model.ErrNotReady // 还没有主节点
		case 2:
			return "", model.ErrUnavailable // 主节点联系不上
		default:
			return "s3cret", nil
		}
	})
	if err != nil || password != "s3cret" {
		t.Fatalf("got password %q, err %v; want the password and no error", password, err)
	}
	if calls != 3 {
		t.Fatalf("attempted %d times, want 3", calls)
	}
}

// 读超时也算「还没起来」：本机回放日志慢的时候读根分区会超时，不是配置错了。
func TestBootstrapAdminRetriesOnReadTimeout(t *testing.T) {
	calls := 0
	password, err := bootstrapAdmin(context.Background(), quietLog(), func(context.Context) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.Join(context.DeadlineExceeded, errors.New("read index: context deadline exceeded"))
		}
		return "s3cret", nil
	})
	if err != nil || password != "s3cret" || calls != 2 {
		t.Fatalf("got password %q, err %v after %d calls, want the password after 2 calls", password, err, calls)
	}
}

// 配置不合法这类错误不是「还没起来」：马上报出来，不重试。
func TestBootstrapAdminGivesUpOnOtherErrorsAtOnce(t *testing.T) {
	boom := errors.New("password hash is unreadable")
	calls := 0
	_, err := bootstrapAdmin(context.Background(), quietLog(), func(context.Context) (string, error) {
		calls++
		return "", boom
	})
	if !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("got %v after %d calls, want the original error after 1 call", err, calls)
	}
}

// 一直起不来的话，等调用方不要等了（进程要退出）就收手。
func TestBootstrapAdminStopsWhenTheCallerStopsWaiting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	done := make(chan error, 1)
	go func() {
		_, err := bootstrapAdmin(ctx, quietLog(), func(context.Context) (string, error) {
			calls++
			return "", model.ErrNotReady
		})
		done <- err
	}()
	time.Sleep(600 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, model.ErrNotReady) && !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want the last attempt's error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bootstrapAdmin did not return after the context was cancelled")
	}
	if calls < 2 {
		t.Fatalf("attempted %d times in 600ms, want it to keep retrying", calls)
	}
}

func TestStillStarting(t *testing.T) {
	for _, err := range []error{model.ErrNotReady, model.ErrUnavailable, context.DeadlineExceeded, errors.Join(model.ErrUnavailable, context.DeadlineExceeded)} {
		if !stillStarting(err) {
			t.Errorf("stillStarting(%v) = false, want true", err)
		}
	}
	for _, err := range []error{nil, errors.New("disk full"), context.Canceled} {
		if stillStarting(err) {
			t.Errorf("stillStarting(%v) = true, want false", err)
		}
	}
}
