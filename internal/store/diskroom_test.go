package store

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
)

// fakeDisk 让本机「看到」的盘一共 1000 字节、剩 free 字节。
func fakeDisk(e *Engine, free int64) {
	e.diskStat = func(string) (int64, int64, error) { return 1000, free, nil }
	e.refreshDisk()
}

// 磁盘剩余空间低于下限时不再接收新的写入（507），已经写进去的照常读；
// 空间回到下限之上、下限改成 0、或者查不到盘的容量时，写入照常。
func TestWritesAreRefusedWhenTheDiskIsNearlyFull(t *testing.T) {
	n := startNode(t, "disk", "", 1)
	waitReady(t, n)
	objectShardReady(t, n.e)
	ctx := context.Background()
	mkBucket(t, n.e, "books")
	n.e.minFree = 10
	putObj(t, n.e, "books", "before.bin", []byte("written while there was room"), "text/plain")

	// 剩 9.5%，低于下限 10%。
	fakeDisk(n.e, 95)
	_, err := n.e.PutObject(ctx, "books", "big.bin", bytes.NewReader(pattern(4096)), 4096, Object{ContentType: "text/plain"}, nil)
	if !errors.Is(err, model.ErrDiskLow) {
		t.Fatalf("盘快满时写入要回「空间不足」，实际是 %v", err)
	}
	if model.ErrDiskLow.Status != 507 || model.ErrDiskLow.Code != "InsufficientStorage" {
		t.Fatalf("空间不足应当是 507 InsufficientStorage，实际是 %d %s", model.ErrDiskLow.Status, model.ErrDiskLow.Code)
	}
	readObj(t, n.e, "books", "before.bin")

	// 分片上传同样被拒。
	id, err := n.e.NewMultipartUpload(ctx, "books", "part.bin", "application/octet-stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.e.PutPart(ctx, id, 1, bytes.NewReader(pattern(4096)), 4096, nil); !errors.Is(err, model.ErrDiskLow) {
		t.Fatalf("盘快满时分片上传要回「空间不足」，实际是 %v", err)
	}

	// 空对象不占空间，照常能写。
	putObj(t, n.e, "books", "empty.bin", nil, "application/octet-stream")

	// 剩 10.5%：回到下限之上，恢复。
	fakeDisk(n.e, 105)
	putObj(t, n.e, "books", "after.bin", []byte("written after space was freed"), "text/plain")

	// 下限改成 0：不看磁盘。
	n.e.minFree = 0
	fakeDisk(n.e, 0)
	putObj(t, n.e, "books", "any.bin", []byte("x"), "text/plain")

	// 查不到盘的容量时不拦。
	n.e.minFree = 10
	n.e.diskStat = func(string) (int64, int64, error) { return 0, 0, errors.New("stat not available") }
	n.e.refreshDisk()
	putObj(t, n.e, "books", "unknown.bin", []byte("x"), "text/plain")
}

// 就绪检查：根分区有主节点、本机追上了日志才算就绪；主节点停了、凑不够多数派，就不再就绪。
func TestReadyOnlyWhileTheRootPartitionCanServe(t *testing.T) {
	n1 := startNode(t, "n1", "", 2)
	n2 := startNode(t, "n2", n1.addr, 2)
	waitCluster(t, n1, 2)
	// 刚入群的节点要等根分区的主节点第一次跟它握上手，才算就绪。
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, n := range []*testNode{n1, n2} {
		for !n.e.Ready(ctx) {
			if ctx.Err() != nil {
				t.Fatalf("%s 入群 20 秒之后还没有就绪", n.id)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	leader, other := n1, n2
	if n1.e.rootLeader() != n1.e.id {
		leader, other = n2, n1
	}
	leader.close()
	// 库发现主节点没了要几秒。
	for other.e.Ready(ctx) {
		if ctx.Err() != nil {
			t.Fatalf("主节点停了 20 秒，%s 的就绪检查还在回「就绪」", other.id)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
