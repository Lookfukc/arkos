package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// startCluster 在同进程里起 n 个节点组成一个集群。每个节点有独立的数据目录和内部端口。
func startCluster(t *testing.T, n, replicas int) ([]*Engine, []string, string) {
	t.Helper()
	const secret = "test-cluster-secret-0123456789"
	addrs := make([]string, n)
	peers := make([]Peer, n)
	for i := range n {
		addrs[i] = freeAddr(t)
		peers[i] = Peer{ID: fmt.Sprintf("n%d", i+1), Addr: addrs[i]}
	}

	engines := make([]*Engine, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		dir := t.TempDir()
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			e, err := Open(dir, Options{
				NodeID:    peers[idx].ID,
				Listen:    addrs[idx],
				Advertise: addrs[idx],
				Secret:    secret,
				Peers:     peers,
				Replicas:  replicas,
			}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			engines[idx] = e
			errs[idx] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			for _, e := range engines {
				if e != nil {
					_ = e.Close()
				}
			}
			t.Fatalf("Open n%d: %v", i+1, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	for _, e := range engines {
		go e.Run(ctx)
	}
	t.Cleanup(func() {
		cancel()
		for _, e := range engines {
			if e != nil {
				_ = e.Close()
			}
		}
	})

	// 等所有节点都在名册里在线，并且已经选出主节点。
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if leaderOf(engines) != nil {
			nodes, err := engines[0].Meta.ListNodes(context.Background())
			if err == nil && len(liveNodes(nodes)) == n {
				return engines, addrs, secret
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("集群在 15 秒内没有全部上线")
	return nil, nil, ""
}

func leaderOf(engines []*Engine) *Engine {
	for _, e := range engines {
		if e != nil && e.g != nil && e.g.isLeader() {
			return e
		}
	}
	return nil
}

func TestClusterWriteFailoverAndRepair(t *testing.T) {
	engines, _, _ := startCluster(t, 3, 2)
	ctx := context.Background()

	// 从从节点发起建桶和写对象，验证写转发 + 读对齐。
	var writer *Engine
	for _, e := range engines {
		if !e.g.isLeader() {
			writer = e
			break
		}
	}
	if writer == nil {
		t.Fatal("应该有从节点")
	}
	mustBucket(t, writer, "docs")
	body := "hello cluster world — replicated across nodes"
	obj := put(t, writer, "docs", "a.txt", body)

	// 每个节点都能读到一致内容。
	for i, e := range engines {
		e.Barrier(ctx)
		_, got := get(t, e, "docs", "a.txt")
		if got != body {
			t.Fatalf("节点 n%d 读回不对：%q", i+1, got)
		}
	}

	// 查这块放在哪两个节点上，挑其中一个非主节点停掉。
	refs, err := writer.Meta.ContentRef(ctx, obj.ID, "")
	if err != nil || len(refs) != 1 {
		t.Fatalf("ContentRef: %v (%d)", err, len(refs))
	}
	chunkID := refs[0].ID
	holders, err := writer.Meta.ChunkNodes(ctx, chunkID, "")
	if err != nil || len(holders) != 2 {
		t.Fatalf("期望 2 份副本，实际 %v (err=%v)", holders, err)
	}

	var victimIdx = -1
	for i, e := range engines {
		if !e.g.isLeader() && (e.id == holders[0] || e.id == holders[1]) {
			victimIdx = i
			break
		}
	}
	if victimIdx < 0 {
		t.Fatalf("没找到持副本的非主节点：%v", holders)
	}
	victimID := engines[victimIdx].id
	_ = engines[victimIdx].Close()
	engines[victimIdx] = nil

	// 停掉一个节点后，从剩下的节点照常读得到。
	leader := leaderOf(engines)
	if leader == nil {
		t.Fatal("停掉一个非主节点后主节点不该丢")
	}
	for i, e := range engines {
		if e == nil {
			continue
		}
		_, got := get(t, e, "docs", "a.txt")
		if got != body {
			t.Fatalf("停节点后 n%d 读回不对：%q", i+1, got)
		}
	}

	// 标记离线后跑一轮补副本，应该把副本补到剩下的第 2 个活节点上。
	if err := leader.Meta.SetNodeStatus(ctx, victimID, NodeOffline); err != nil {
		t.Fatalf("SetNodeStatus: %v", err)
	}
	leader.repair(ctx, leader.Replicas())

	holders, err = leader.Meta.ChunkNodes(ctx, chunkID, "")
	if err != nil {
		t.Fatalf("ChunkNodes after repair: %v", err)
	}
	liveCount := 0
	for _, h := range holders {
		if h != victimID {
			liveCount++
		}
	}
	if liveCount != 2 {
		t.Fatalf("补副本后活节点上的副本数应为 2，实际 %d (%v)", liveCount, holders)
	}

	// 把目标副本数改到 1，再跑一轮清理，应该把多余的活副本裁到 1 份。
	if err := leader.SetReplicas(ctx, 1); err != nil {
		t.Fatalf("SetReplicas: %v", err)
	}
	leader.trim(ctx, 1)
	holders, err = leader.Meta.ChunkNodes(ctx, chunkID, "")
	if err != nil {
		t.Fatalf("ChunkNodes after trim: %v", err)
	}
	liveCount = 0
	for _, h := range holders {
		if h != victimID {
			liveCount++
		}
	}
	if liveCount != 1 {
		t.Fatalf("降副本数到 1 后活副本应为 1，实际 %d (%v)", liveCount, holders)
	}
}

func TestClusterJoinAndRemove(t *testing.T) {
	engines, addrs, secret := startCluster(t, 3, 2)
	ctx := context.Background()

	// 第 4 个节点用 Join 加入。
	n4Addr := freeAddr(t)
	n4, err := Open(t.TempDir(), Options{
		NodeID:    "n4",
		Listen:    n4Addr,
		Advertise: n4Addr,
		Secret:    secret,
		Join:      addrs[0],
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("n4 Open(Join): %v", err)
	}
	n4Ctx, n4Cancel := context.WithCancel(ctx)
	go n4.Run(n4Ctx)
	t.Cleanup(func() {
		n4Cancel()
		_ = n4.Close()
	})

	// 等 n4 在名册里上线。
	deadline := time.Now().Add(10 * time.Second)
	joined := false
	for time.Now().Before(deadline) {
		n, err := engines[0].Meta.GetNode(ctx, "n4")
		if err == nil && nodeIsLive(n) {
			joined = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !joined {
		t.Fatal("n4 加入后没有在名册上线")
	}

	// 在 n4 上读写都正常。
	mustBucket(t, n4, "shared")
	put(t, n4, "shared", "k1", "from-n4")
	engines[0].Barrier(ctx)
	if _, got := get(t, engines[0], "shared", "k1"); got != "from-n4" {
		t.Fatalf("n1 读 n4 写的对象不对：%q", got)
	}

	// 在线时不允许直接移除。
	if err := engines[0].RemoveNode(ctx, "n4"); err == nil {
		t.Fatal("在线节点不该允许直接移除")
	}

	// 把 n4 停掉并标为离线后再从集群移除。
	n4Cancel()
	_ = n4.Close()
	if err := engines[0].Meta.SetNodeStatus(ctx, "n4", NodeOffline); err != nil {
		t.Fatalf("SetNodeStatus n4 offline: %v", err)
	}
	if err := engines[0].RemoveNode(ctx, "n4"); err != nil {
		t.Fatalf("RemoveNode n4: %v", err)
	}
	if _, err := engines[0].Meta.GetNode(ctx, "n4"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("移除后 n4 应不存在，实际 err=%v", err)
	}
}

func TestContentMismatchDoesNotHalt(t *testing.T) {
	var halted atomic.Bool
	e, err := Open(t.TempDir(), Options{
		Halt: func(error) { halted.Store(true) },
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	ctx := context.Background()
	mustBucket(t, e, "bucket")

	// 对不存在的内容调 PutObject(Reuse=true)（模拟去重命中瞬间内容恰好被删），
	// 状态机应返回 ErrContentMismatch，且不能触发 Halt。
	_, err = e.Meta.PutObject(ctx, Object{
		ID:     "nonexistent-content-id",
		Bucket: "bucket",
		Key:    "ghost",
		Size:   5,
		ETag:   "d41d8cd98f00b204e9800998ecf8427e",
	}, NewContent{Reuse: true})
	if !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("期望 ErrContentMismatch，实际 %v", err)
	}
	if halted.Load() {
		t.Fatal("业务错误 ErrContentMismatch 不应触发 Halt")
	}
}
