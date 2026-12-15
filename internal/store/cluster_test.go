package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"arkos/internal/chunk"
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

// 一批上传都经过同一个节点时，第二份副本要在其余节点之间轮着放，不能全挤在同一台上。
func TestReplicaPlacementIsBalanced(t *testing.T) {
	engines, _, _ := startCluster(t, 3, 2)
	ctx := context.Background()
	e := engines[0]
	mustBucket(t, e, "bucket")

	const n = 30
	count := map[string]int{}
	for i := range n {
		body := fmt.Sprintf("balance-%03d-%s", i, strings.Repeat("x", i*37))
		put(t, e, "bucket", fmt.Sprintf("k%03d", i), body)
		nodes, err := e.Meta.ChunkNodes(ctx, chunk.Sum([]byte(body)), e.id)
		if err != nil {
			t.Fatalf("ChunkNodes: %v", err)
		}
		for _, id := range nodes {
			count[id]++
		}
	}
	if count[e.id] != n {
		t.Fatalf("收下上传的节点应该每份都有：%v", count)
	}
	shares := []int{0, 0}
	k := 0
	for id, c := range count {
		if id == e.id {
			continue
		}
		shares[k%2] += c
		k++
	}
	if k != 2 || shares[0]+shares[1] != n || shares[1]-shares[0] > 1 || shares[0]-shares[1] > 1 {
		t.Fatalf("第二份副本应该在另外两台之间均分（各约 %d 份）：%v", n/2, count)
	}
}

// 重启之后 Raft 库会把日志重新交给状态机（没有快照时是从第一条开始）。已经做过的命令不能再做一遍：
// 旧密码会把新密码盖回去、流量会多算一遍。这里单节点起、停、再起，连着重启三轮。
func TestRestartDoesNotReapply(t *testing.T) {
	dir := t.TempDir()
	opts := Options{NodeID: "n1", Listen: freeAddr(t), Secret: "restart-secret-0123456789", Replicas: 1}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := func() (*Engine, context.CancelFunc) {
		t.Helper()
		e, err := Open(dir, opts, log)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		go e.Run(ctx)
		deadline := time.Now().Add(15 * time.Second)
		for !e.g.isLeader() {
			if time.Now().After(deadline) {
				t.Fatal("单节点 15 秒内没有就绪")
			}
			time.Sleep(50 * time.Millisecond)
		}
		e.Barrier(context.Background())
		return e, cancel
	}
	stop := func(e *Engine, cancel context.CancelFunc) {
		cancel()
		_ = e.Close()
	}
	hour := time.Now().UTC().Truncate(time.Hour)
	check := func(e *Engine, phase string, ingress int64) {
		t.Helper()
		e.Barrier(context.Background())
		ctx := context.Background()
		if a, err := e.Meta.GetAdminByName(ctx, "root"); err != nil || a.PasswordHash != "h2" || a.TokenVersion != 2 {
			t.Errorf("%s：管理员不对，旧日志被重做会把密码盖回去：%+v %v", phase, a, err)
		}
		if _, got := get(t, e, "data", "a.txt"); got != "v1" {
			t.Errorf("%s：a.txt 读回不对：%q", phase, got)
		}
		if bs, err := e.Meta.QueryTraffic(ctx, hour.Add(-time.Second)); err != nil || len(bs) != 1 || bs[0].IngressBytes != ingress || bs[0].Requests != ingress/5 {
			t.Errorf("%s：流量应该是累计 %d（重做会多算）：%+v %v", phase, ingress, bs, err)
		}
	}

	e, cancel := start()
	ctx := context.Background()
	mustBucket(t, e, "data")
	put(t, e, "data", "a.txt", "v1")
	a := &Admin{UserName: "root", PasswordHash: "h1", Status: 1}
	if err := e.Meta.InsertAdmin(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := e.Meta.UpdateAdminPassword(ctx, a.ID, "h2", false); err != nil {
		t.Fatal(err)
	}
	if err := e.Meta.RecordTraffic(ctx, hour, 10, 0, 2); err != nil {
		t.Fatal(err)
	}
	e.Meta.(*clusterMeta).flush(ctx)
	check(e, "写入之后还没重启", 10)
	stop(e, cancel)

	for round := 1; round <= 2; round++ {
		e, cancel = start()
		check(e, fmt.Sprintf("第 %d 次重启", round), int64(10+5*(round-1)))
		// 接着写，再重启：新日志接在旧日志后面，旧的那部分仍然不能重做。
		put(t, e, "data", fmt.Sprintf("r%d.txt", round), fmt.Sprintf("v%d", round+1))
		if err := e.Meta.RecordTraffic(ctx, hour, 5, 0, 1); err != nil {
			t.Fatal(err)
		}
		e.Meta.(*clusterMeta).flush(ctx)
		stop(e, cancel)
	}
	e, cancel = start()
	defer stop(e, cancel)
	check(e, "第 3 次重启", 20)
	for _, k := range []string{"r1.txt", "r2.txt"} {
		e.Barrier(context.Background())
		if _, err := e.Meta.GetObject(context.Background(), "data", k); err != nil {
			t.Errorf("重启后 %s 不见了：%v", k, err)
		}
	}
}

// 拍过快照之后重启：启动时 Raft 库先让状态机恢复快照，再回放快照后面的日志。恢复失败节点就起不来
// （库里只报一句 failed to load any existing snapshots）。这里拍一次快照再重启，确认起得来、数据完整、之后照常读写。
func TestRestartAfterSnapshot(t *testing.T) {
	dir := t.TempDir()
	opts := Options{NodeID: "n1", Listen: freeAddr(t), Secret: "snapshot-secret-0123456", Replicas: 1}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	start := func() *Engine {
		t.Helper()
		e, err := Open(dir, opts, log)
		if err != nil {
			t.Fatalf("Open: %v\n%s", err, lastLines(logs.String(), 1500))
		}
		ctx, cancel := context.WithCancel(context.Background())
		go e.Run(ctx)
		deadline := time.Now().Add(15 * time.Second)
		for !e.g.isLeader() {
			if time.Now().After(deadline) {
				_ = e.Close()
				t.Fatal("单节点 15 秒内没有就绪")
			}
			time.Sleep(50 * time.Millisecond)
		}
		e.Barrier(context.Background())
		t.Cleanup(func() { cancel(); _ = e.Close() })
		return e
	}
	want := func(e *Engine, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			k := fmt.Sprintf("k%d.txt", i)
			if _, got := get(t, e, "data", k); got != "v"+strconv.Itoa(i) {
				t.Errorf("%s 读回不对：%q", k, got)
			}
		}
	}

	e := start()
	mustBucket(t, e, "data")
	for i := 0; i < 5; i++ {
		put(t, e, "data", fmt.Sprintf("k%d.txt", i), "v"+strconv.Itoa(i))
	}
	if err := e.g.r.Snapshot().Error(); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	applied := e.g.applied.Load()
	_ = e.Close()

	// 快照之后、重启之前还有新日志：恢复快照之后要接着回放它们。
	e = start()
	if !strings.Contains(logs.String(), "已从快照恢复元数据") {
		t.Fatalf("重启时没有从快照恢复：\n%s", lastLines(logs.String(), 800))
	}
	if got := e.g.applied.Load(); got < applied {
		t.Fatalf("恢复之后「应用到了哪」不对：got %d want >= %d", got, applied)
	}
	want(e, 5)
	put(t, e, "data", "k5.txt", "v5")
	_ = e.Close()

	e = start()
	want(e, 6)
	if !strings.Contains(logs.String(), "已从快照恢复元数据") {
		t.Fatal("第二次重启也没有从快照恢复")
	}
}

// 巡检不能把「列完目录才放上来的块」当成缺的摘掉登记：摘之前要再单独看一眼磁盘。
func TestAuditKeepsChunksPlacedAfterListing(t *testing.T) {
	ents := map[string]chunk.Entry{"listed": {}, "orphan": {}}
	// late：登记比目录快照晚，目录里没有，但磁盘上已经有了；gone：磁盘上真没有
	got := missingChunks([]string{"late", "listed", "gone"}, ents, func(id string) bool { return id == "late" })
	if join(got) != "gone" {
		t.Errorf("该摘登记的只有磁盘上真没有的那一块，得到 %q", join(got))
	}
	if _, ok := ents["listed"]; ok {
		t.Error("登记过、磁盘上也有的块不该再留在没登记的文件表里")
	}
	if _, ok := ents["orphan"]; !ok {
		t.Error("没登记的文件要留在表里，交给后面清垃圾和重新登记")
	}
}

// placementsOf 数出一个桶里每个对象的块登记在几个节点上，返回「登记数不等于 want 的对象」。
func placementsOf(t *testing.T, e *Engine, bucket string, want int) (checked, under int, sample []string) {
	t.Helper()
	ctx := context.Background()
	lo := ""
	for {
		objs, err := e.Meta.ListObjects(ctx, bucket, lo, false, "", 500)
		if err != nil {
			t.Fatalf("ListObjects: %v", err)
		}
		if len(objs) == 0 {
			return checked, under, sample
		}
		for _, o := range objs {
			refs, err := e.Meta.ContentRef(ctx, o.ID, e.id)
			if err != nil {
				t.Fatalf("ContentRef %s: %v", o.Key, err)
			}
			for _, c := range refs {
				nodes, err := e.Meta.ChunkNodes(ctx, c.ID, e.id)
				if err != nil {
					t.Fatalf("ChunkNodes %s: %v", o.Key, err)
				}
				checked++
				if len(nodes) != want {
					under++
					if len(sample) < 5 {
						sample = append(sample, fmt.Sprintf("%s→%v", o.Key, nodes))
					}
				}
			}
			lo = o.Key
		}
	}
}

// 三个节点一边写、每个节点一边巡检：巡检不能把刚放上来的块摘掉登记。
// 以前巡检先列目录、后读登记，两次读之间放上去的块会被当成缺的——两个副本节点同时摘，这块就没有任何副本了。
// 每轮巡检一结束就核对，赶在控制器补回来之前发现问题。
func TestAuditUnderLoadKeepsPlacements(t *testing.T) {
	engines, _, _ := startCluster(t, 3, 2)
	ctx := context.Background()
	mustBucket(t, engines[0], "busy")

	var seq atomic.Int64
	var firstErr atomic.Value
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, e := range engines {
		wg.Add(1)
		go func(e *Engine) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				n := seq.Add(1)
				key := fmt.Sprintf("k%07d", n)
				body := fmt.Sprintf("busy-%07d-%s", n, strings.Repeat("z", 20000))
				if _, err := e.PutObject(ctx, "busy", key, strings.NewReader(body), int64(len(body)), Object{ContentType: "text/plain"}, nil); err != nil {
					if firstErr.Load() == nil {
						firstErr.Store(err.Error())
					}
					return
				}
			}
		}(e)
	}
	// 巡检一直跑到写够为止：刚启动时先要选主，头几轮里落下来的对象很少，固定跑几轮等于没测。
	deadline := time.Now().Add(60 * time.Second)
	for round := 0; ; round++ {
		for _, e := range engines {
			e.audit()
		}
		checked, under, sample := placementsOf(t, engines[0], "busy", 2)
		if under > 0 {
			close(stop)
			wg.Wait()
			t.Fatalf("第 %d 轮巡检之后有 %d 块的登记数不是 2：%v", round+1, under, sample)
		}
		if checked >= 300 {
			break
		}
		if time.Now().After(deadline) {
			close(stop)
			wg.Wait()
			t.Fatalf("巡检了 %d 轮只写进去 %d 块，写入太慢，这个测试没有起到边写边巡检的作用", round+1, checked)
		}
	}
	close(stop)
	wg.Wait()
	if v := firstErr.Load(); v != nil {
		t.Fatalf("写入中途出错：%v", v)
	}
	checked, under, sample := placementsOf(t, engines[0], "busy", 2)
	if under > 0 {
		t.Fatalf("有 %d 块的登记数不是 2：%v", under, sample)
	}
	if checked < 300 {
		t.Fatalf("只写进去 %d 块", checked)
	}
}

// 一份副本登记都不剩的块，控制器也要看得到：以前只数副本清单，这种块在清单里根本不出现，永远轮不到补。
func TestControllerSeesChunkWithNoPlacement(t *testing.T) {
	engines, _, _ := startCluster(t, 3, 2)
	ctx := context.Background()
	leader := leaderOf(engines)
	mustBucket(t, leader, "docs")
	body := "a chunk whose placements are all removed"
	put(t, leader, "docs", "a.txt", body)
	id := chunk.Sum([]byte(body))
	nodes, err := leader.Meta.ChunkNodes(ctx, id, leader.id)
	if err != nil || len(nodes) != 2 {
		t.Fatalf("刚写完的块应该登记在 2 个节点上：%v %v", nodes, err)
	}
	for _, n := range nodes {
		if err := leader.Meta.UnplaceChunk(ctx, id, n); err != nil {
			t.Fatalf("UnplaceChunk %s: %v", n, err)
		}
	}

	need, err := leader.Meta.UnderReplicated(ctx, 2, "", 100)
	if err != nil {
		t.Fatalf("UnderReplicated: %v", err)
	}
	found := false
	for _, p := range need {
		if p.Chunk == id {
			found = true
			if len(p.Nodes) != 0 {
				t.Errorf("这块的登记已经全摘了，副本清单应该是空的：%v", p.Nodes)
			}
		}
	}
	if !found {
		t.Errorf("没有任何登记的块也要出现在「副本不够」的清单里，得到 %v", need)
	}
	h, err := leader.Meta.ClusterHealth(ctx, 2)
	if err != nil {
		t.Fatalf("ClusterHealth: %v", err)
	}
	if h.Unavailable != 1 || h.UnderReplicated != 0 {
		t.Errorf("健康统计应该是 1 块没有可用副本、0 块副本不够，得到 %+v", h)
	}

	// 没人引用的块登记不上去（补副本的那一会儿对象正好被删了，再登就是一条没人清的登记）
	if err := leader.Meta.PlaceChunk(ctx, strings.Repeat("ab", 32), nodes[0]); !errors.Is(err, ErrNotFound) {
		t.Errorf("给没人引用的块登记应该回 ErrNotFound，得到 %v", err)
	}
	// 有人引用的登记得上，重复登记不报错也不多出一条
	for range 2 {
		if err := leader.Meta.PlaceChunk(ctx, id, nodes[0]); err != nil {
			t.Fatalf("PlaceChunk: %v", err)
		}
	}
	h, err = leader.Meta.ClusterHealth(ctx, 2)
	if err != nil {
		t.Fatalf("ClusterHealth: %v", err)
	}
	if h.Unavailable != 0 || h.UnderReplicated != 1 {
		t.Errorf("登记回一份之后应该是 0 块没有可用副本、1 块副本不够，得到 %+v", h)
	}
}

// memSink 把快照内容收进内存（Raft 的 SnapshotSink）。
type memSink struct {
	w   io.Writer
	err error
}

func (s *memSink) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s *memSink) ID() string                  { return "mem" }
func (s *memSink) Close() error                { return s.err }
func (s *memSink) Cancel() error               { return nil }

// 快照的复制不在状态机线程上做：取句柄的时候什么都不复制，状态机照常往前应用；之后真正复制出来的内容
// 不早于句柄对应的进度（只多不少），复制出来的库里记的「应用到了哪」也跟着走。
// 否则每次拍快照（几千条日志一次）状态机都要停住等整库复制完，读写请求跟着卡一下。
func TestSnapshotCopiesAfterRequest(t *testing.T) {
	opts := Options{NodeID: "n1", Listen: freeAddr(t), Secret: "snapshot-secret-0123456", Replicas: 1}
	e, err := Open(t.TempDir(), opts, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go e.Run(ctx)
	t.Cleanup(func() { cancel(); _ = e.Close() })
	deadline := time.Now().Add(15 * time.Second)
	for !e.g.isLeader() {
		if time.Now().After(deadline) {
			t.Fatal("单节点 15 秒内没有就绪")
		}
		time.Sleep(50 * time.Millisecond)
	}
	mustBucket(t, e, "data")
	put(t, e, "data", "k0.txt", "v0")

	snap, err := (&metaFSM{g: e.g}).Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if names, _ := filepath.Glob(filepath.Join(e.g.root, "tmp", "snap-*.db")); len(names) != 0 {
		t.Fatalf("取句柄的时候不该复制，已经有了：%v", names)
	}
	applied := e.g.applied.Load()

	// 句柄取过之后状态机又往前走了，复制出来的内容可以比句柄新，不能比它旧。
	put(t, e, "data", "k1.txt", "v1")
	var buf bytes.Buffer
	sink := &memSink{w: &buf}
	if err := snap.Persist(sink); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	path := filepath.Join(t.TempDir(), "snap.db")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("写快照文件: %v", err)
	}
	m, err := openMeta(path, true)
	if err != nil {
		t.Fatalf("打开快照里的库: %v", err)
	}
	defer m.Close()
	if _, err := m.GetObject(context.Background(), "data", "k0.txt"); err != nil {
		t.Errorf("快照里应该有取句柄之前写的对象：%v", err)
	}
	if got := persistedApplied(m); got < applied {
		t.Errorf("快照里记的进度不对：got %d want >= %d", got, applied)
	}
}

// lastLines 返回 s 的最后 n 个字符，用于把日志尾巴带进断言信息。
func lastLines(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// logBuffer 是可以多个协程同时写的日志缓冲（Raft 的协程和引擎的协程都会往里写）。
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// 空白节点第一次启动时自己还没登记进名册，Raft 却已经在找自己的地址：按自己的编号问地址要直接得到对外地址。
// 以前这里去查名册、查不到就报错，Raft 退回用拨号地址，同时每找一次就在日志里告警一回。
func TestServerAddrResolvesSelfWithoutRegistry(t *testing.T) {
	var logs logBuffer
	addr := freeAddr(t)
	e, err := Open(t.TempDir(), Options{
		NodeID:    "solo",
		Listen:    addr,
		Advertise: addr,
		Secret:    "test-cluster-secret-0123456789",
		Replicas:  1,
	}, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if err != nil {
		t.Fatalf("打开单节点：%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go e.Run(ctx)
	t.Cleanup(func() {
		cancel()
		_ = e.Close()
	})

	got, err := e.g.ServerAddr(raft.ServerID("solo"))
	if err != nil || string(got) != addr {
		t.Fatalf("按自己的编号问地址：got %q, %v；want %q", got, err, addr)
	}
	if _, err := e.g.ServerAddr(raft.ServerID("nobody")); err == nil {
		t.Fatal("名册里没有的节点不该解析出地址")
	}

	// 等选主结束（那之前 Raft 已经找过自己的地址）；告警级别的日志里不该再有「找自己地址失败」。
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && !e.g.isLeader() {
		time.Sleep(50 * time.Millisecond)
	}
	if !e.g.isLeader() {
		t.Fatal("单节点 15 秒内没有成为主节点")
	}
	time.Sleep(300 * time.Millisecond)
	if out := logs.String(); strings.Contains(out, "not in the registry") {
		t.Fatalf("启动日志里仍然有找自己地址失败的告警：\n%s", lastLines(out, 1500))
	}
}
