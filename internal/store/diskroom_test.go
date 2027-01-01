package store

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
)

// fakeDisk 让本机「看到」的盘一共 1000 字节，剩多少由测试说了算；查得到查不到也由测试说了算。
// 引擎的控制循环每一拍都会来查一次，所以这里的数都放在原子变量里。
type fakeDisk struct {
	free   atomic.Int64
	broken atomic.Bool
}

func (d *fakeDisk) stat(string) (int64, int64, error) {
	if d.broken.Load() {
		return 0, 0, errors.New("stat not available")
	}
	return 1000, d.free.Load(), nil
}

// 磁盘剩余空间低于下限时不再接收新的写入（507），已经写进去的照常读；
// 空间回到下限之上、下限是 0、或者查不到盘的容量时，写入照常。
func TestWritesAreRefusedWhenTheDiskIsNearlyFull(t *testing.T) {
	disk := &fakeDisk{}
	disk.free.Store(1000)
	n := startNodeOpts(t, "disk", "", 1, func(o *Options) {
		o.MinFreePercent = 10
		o.DiskStats = disk.stat
	})
	waitReady(t, n)
	objectShardReady(t, n.e)
	ctx := context.Background()
	mkBucket(t, n.e, "books")
	putObj(t, n.e, "books", "before.bin", []byte("written while there was room"), "text/plain")

	// 剩 9.5%，低于下限 10%。引擎每一拍才查一次盘，这里直接叫它重查，不等下一拍。
	disk.free.Store(95)
	n.e.refreshDisk()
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
	disk.free.Store(105)
	n.e.refreshDisk()
	putObj(t, n.e, "books", "after.bin", []byte("written after space was freed"), "text/plain")

	// 查不到盘的容量时不拦。
	disk.broken.Store(true)
	n.e.refreshDisk()
	putObj(t, n.e, "books", "unknown.bin", []byte("x"), "text/plain")
	n.close()

	// 下限是 0：不看磁盘，一点不剩也照常写。
	empty := &fakeDisk{}
	zero := startNodeOpts(t, "disk0", "", 1, func(o *Options) {
		o.MinFreePercent = 0
		o.DiskStats = empty.stat
	})
	waitReady(t, zero)
	objectShardReady(t, zero.e)
	mkBucket(t, zero.e, "books")
	putObj(t, zero.e, "books", "any.bin", []byte("x"), "text/plain")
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
