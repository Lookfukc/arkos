package store

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/objmeta"
)

// 两个对象分区的集群（照分裂测试的做法：把第一个分区的末尾一改，控制循环就补出右半）。
func twoShards(t *testing.T) (*testNode, []*testNode, []model.Bucket) {
	t.Helper()
	a := startNode(t, "m1", "", 2)
	b := startNode(t, "m2", a.addr, 2)
	c := startNode(t, "m3", a.addr, 2)
	nodes := []*testNode{a, b, c}
	waitReady(t, a)
	waitCluster(t, a, 3)
	objectShardReady(t, a.e)
	waitShardCopies(t, a.e, 3)

	ctx := context.Background()
	var buckets []model.Bucket
	for i := range 2 {
		name := []string{"left", "right"}[i]
		if err := a.e.Meta.InsertBucket(ctx, Bucket{Name: name, CreatedAt: now()}); err != nil {
			t.Fatal(err)
		}
		b, err := a.e.Meta.GetBucket(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		buckets = append(buckets, b)
	}
	// 桶编号是随机的：按编号排一下，buckets[0] 落在左半、buckets[1] 落在右半。
	slices.SortFunc(buckets, func(x, y model.Bucket) int { return bytes.Compare(objmeta.UsageKey(x.ID), objmeta.UsageKey(y.ID)) })
	at := objmeta.UsageKey(buckets[1].ID)
	first := objectShards(a.e)[0]
	found, err := a.e.updateShard(ctx, shardID(first), func(x *model.Shard) { x.End = append([]byte(nil), at...) })
	if err != nil || !found {
		t.Fatalf("改左半的末尾没办成：found=%v err=%v", found, err)
	}
	shards := waitShardsReady(t, a.e, 2)
	if len(shards) != 2 {
		t.Fatalf("应当正好分成两半，现在是 %d 个分区", len(shards))
	}
	for _, n := range nodes {
		for _, b := range buckets {
			putObj(t, n.e, b.Name, "probe.bin", pattern(1024), "text/plain")
		}
	}
	return a, nodes, buckets
}

// 状态机回「归别的分区管了」时，手里分区表旧了的那一下重查之后能做成，外面看不到任何错误。
func TestAStaleShardTableIsRefreshedAndTheWriteGoesThrough(t *testing.T) {
	a, _, buckets := twoShards(t)

	// 把本机缓存的分区表换回分裂之前的样子：只有一个分区，管到头。
	current := objectShards(a.e)
	stale := []model.Shard{{ID: current[0].ID, Kind: model.ShardObject, Start: current[0].Start, State: model.ShardReady}}
	a.e.smu.Lock()
	a.e.shards, a.e.shardsAt, a.e.shardsFresh = stale, time.Now(), false
	a.e.smu.Unlock()

	putObj(t, a.e, buckets[1].Name, "after-split.bin", pattern(1024), "text/plain")
	readObj(t, a.e, buckets[1].Name, "after-split.bin")
	putObj(t, a.e, buckets[1].Name, "after-split.bin", pattern(2048), "text/plain")
	readObj(t, a.e, buckets[1].Name, "after-split.bin")
}

// 一直回「归别的分区管了」：等一小会儿之后回 ErrSplitting（503 SlowDown，客户端会重试），不是内部错误。
func TestAWriteThatKeepsMovingIsRefusedWithARetryableError(t *testing.T) {
	a, _, buckets := twoShards(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// 等待的上限缩到 300 毫秒，测试不用真等 15 秒。
	a.e.movedWait = 300 * time.Millisecond

	tries := 0
	_, err := a.e.objectOp(ctx, buckets[0].ID, func(uint64) (model.Command, error) {
		tries++
		// 命令里写的是右半的那个桶：状态机每次都回 ErrMoved。
		return newCommand(objmeta.OpCreateBucket, objmeta.BucketHead{B: buckets[1].ID}, nil)
	})
	if !errors.Is(err, model.ErrSplitting) {
		t.Fatalf("要回「正在换分区，稍后重试」，实际是 %v", err)
	}
	if model.ErrSplitting.Status != 503 || model.ErrSplitting.Code != "SlowDown" {
		t.Fatalf("应当是 503 SlowDown，实际是 %d %s", model.ErrSplitting.Status, model.ErrSplitting.Code)
	}
	if tries < 2 {
		t.Fatalf("回「正在换分区」之前应当重试过，实际只提交了 %d 次", tries)
	}
	var se *model.S3Error
	if !errors.As(err, &se) || se != model.ErrSplitting {
		t.Fatalf("错误要带着 S3 的状态码和错误码，实际是 %#v", err)
	}
	// 读也一样：读的命令落在左半的分区上，要读的却是右半的桶。
	_, _, err = queryObject[objView](ctx, a.e, buckets[0].ID, "ObjGet", &BucketArgs{B: buckets[1].ID, Key: "probe.bin"})
	if !errors.Is(err, model.ErrSplitting) {
		t.Fatalf("读的时候要回「正在换分区，稍后重试」，实际是 %v", err)
	}

	// 不这么读的话一切正常：两个桶在三个节点上都能读能写。
	for _, b := range buckets {
		readObj(t, a.e, b.Name, "probe.bin")
	}
}
