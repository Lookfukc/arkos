package store

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
)

func openSingle(t *testing.T) *Engine {
	t.Helper()
	e, err := Open(t.TempDir(), Options{NodeID: "n1"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	objectShardReady(t, e)
	return e
}

// 没配节点名、端口、口令的时候 Open 也要能开（单机就是这么用的），而且重启还是同一个节点名。
func TestOpenWithNothingConfigured(t *testing.T) {
	dir := t.TempDir()
	e, err := Open(dir, Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	first := e.NodeID()
	if first == "" || e.InternalAddr() == "" {
		t.Fatalf("节点名 %q、内部地址 %q", first, e.InternalAddr())
	}
	_ = e.Close()
	e, err = Open(dir, Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.NodeID() != first {
		t.Fatalf("重启之后节点名变了：%q → %q", first, e.NodeID())
	}
}

// 「没有这个桶」必须是 ErrNotFound：S3 那边靠它回 404，别的一律回 500。
func TestMissingThingsAreNotFound(t *testing.T) {
	e := openSingle(t)
	ctx := context.Background()
	if _, err := e.Meta.GetBucket(ctx, "no-such-bucket"); !errors.Is(err, ErrNoSuchBucket) {
		t.Fatalf("读一个没有的桶，得到 %T：%v", err, err)
	}
	if _, err := e.Meta.CountObjects(ctx, "no-such-bucket", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("数一个没有的桶里的对象，得到 %T：%v", err, err)
	}
	if _, err := e.Meta.ListObjects(ctx, "no-such-bucket", "", "/", "", "", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("列一个没有的桶，得到 %T：%v", err, err)
	}
	if _, err := e.Meta.PrefixUsage(ctx, "no-such-bucket", []string{""}); err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatalf("读一个没有的桶的用量，得到 %T：%v", err, err)
	}
}
