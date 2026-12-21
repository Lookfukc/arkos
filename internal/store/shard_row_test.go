package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
	"gitee.com/xie-fanlei/arkos/internal/root"
)

// 量大小的、补副本的、改状态的、切范围的都是整行提交。谁拿着读出来的旧行写回来，就把别人刚写的盖掉了
// （出过的事：刚补上的副本被一次大小更新抹掉，概况里一直欠着一份副本）。所以根分区只收「带着最新版本号」
// 的整行：拿旧行写回来会被拒绝，已经有的行也不能当新行盖掉。
func TestAShardRowWrittenBackStaleIsRefused(t *testing.T) {
	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	ctx := context.Background()
	if err := n.e.Meta.InsertBucket(ctx, Bucket{Name: "rows", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶: %v", err)
	}
	putObj(t, n.e, "rows", "a.txt", []byte("row"), "text/plain")

	// 等控制循环把「刚建出来的分区量一次大小」做完，免得它和下面的改动前后脚写同一行。
	for deadline := time.Now().Add(60 * time.Second); !n.e.wasMeasured("1"); {
		if time.Now().After(deadline) {
			t.Fatalf("一分钟内没有量对象分区的大小")
		}
		time.Sleep(50 * time.Millisecond)
	}

	const id = uint64(1) // 第一个对象分区
	before, found, err := n.e.shardRow(ctx, id)
	if err != nil || !found || before.Kind != model.ShardObject {
		t.Fatalf("没读到对象分区那一行：found=%v %v %+v", found, err, before)
	}

	// 有人记了一次大小
	if _, err := n.e.updateShard(ctx, id, func(s *model.Shard) { s.Bytes, s.Objects = 4096, 7 }); err != nil {
		t.Fatalf("记大小: %v", err)
	}

	// 另一个人拿着这之前读出来的那一行（还顺手改了名单）整行写回来：要被拒绝，大小不能被它抹掉。
	stale := before
	stale.Replicas = []string{"n1", "n2"}
	err = proposeRoot(ctx, n.e, root.OpPutShard, root.ShardHead{ID: id, S: stale}, nil)
	if !errors.Is(err, model.ErrStale) {
		t.Fatalf("拿旧行写回来应该被拒绝，得到 %v", err)
	}
	after, _, err := n.e.shardRow(ctx, id)
	if err != nil || after.Bytes != 4096 || after.Objects != 7 || len(after.Replicas) != 1 || after.Rev != before.Rev+1 {
		t.Fatalf("旧行写回来之后这一行变了：(%v) %+v", err, after)
	}

	// 已经有的行不能当新行盖掉；带着版本号写一行已经不在了的，也算找不到。
	err = proposeRoot(ctx, n.e, root.OpPutShard, root.ShardHead{ID: id, S: model.Shard{Kind: model.ShardObject, State: model.ShardOpening}}, nil)
	if !errors.Is(err, model.ErrStale) {
		t.Fatalf("把已有的行当新行盖掉应该被拒绝，得到 %v", err)
	}
	ghost := after
	ghost.ID = model.ShardID(77)
	err = proposeRoot(ctx, n.e, root.OpPutShard, root.ShardHead{ID: 77, S: ghost}, nil)
	if !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("带着版本号写一行已经不在的，应该说找不到，得到 %v", err)
	}

	// 按最新的那一行改就没事：改大小不动名单，改名单不动大小。
	if _, err := n.e.updateShard(ctx, id, func(s *model.Shard) { s.Replicas = nil }); err != nil {
		t.Fatalf("改名单: %v", err)
	}
	if _, err := n.e.updateShard(ctx, id, func(s *model.Shard) { s.Bytes = 99 }); err != nil {
		t.Fatalf("再记大小: %v", err)
	}
	last, _, err := n.e.shardRow(ctx, id)
	if err != nil || last.Bytes != 99 || len(last.Replicas) != 0 || last.Objects != 7 {
		t.Fatalf("按最新的那一行改，两样应该都留下：(%v) %+v", err, last)
	}
}
