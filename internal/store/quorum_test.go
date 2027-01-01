package store

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/shard"
)

// mkBucket 建一个桶。
func mkBucket(t *testing.T, e *Engine, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.Meta.InsertBucket(ctx, Bucket{Name: name, CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶 %s: %v", name, err)
	}
}

// 两台的集群停掉主节点之后，剩下的那一台读不了也写不了（副本凑不够多数派）。
// 每个请求最多只等一小会儿（看能不能选出主节点），就该回「暂时不可用」；刚确认过的，直接回。不能挂到客户端超时。
func TestRequestsWithoutQuorumFailFast(t *testing.T) {
	n1 := startNode(t, "n1", "", 2)
	n2 := startNode(t, "n2", n1.addr, 2)
	waitCluster(t, n1, 2)
	mkBucket(t, n1.e, "books")
	putObj(t, n1.e, "books", "k", []byte("hello"), "text/plain")
	readObj(t, n2.e, "books", "k")

	// 停掉根分区的主节点，从另一台上发请求。
	leader, other := n1, n2
	if n1.e.rootLeader() != n1.e.id {
		leader, other = n2, n1
	}
	leader.close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err := other.e.GetObject(ctx, "books", "k")
	if !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("停掉主节点之后读：要回「暂时不可用」，实际是 %v", err)
	}
	t.Logf("第一个读用了 %s", time.Since(start).Round(time.Millisecond))
	// 发现主节点没了要一两秒（库的心跳超时），再给它 leaderGoneWait 选新的，再问一遍别的节点。
	// 本地量到的是 5 秒上下；机器慢（比如开着竞态检测的持续集成机器）会更久，所以上限放到 15 秒。
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("第一个读用了 %s：等选出主节点的时间应该是十几秒以内", d.Round(time.Millisecond))
	}

	for i := range 3 {
		start = time.Now()
		_, _, err = other.e.GetObject(ctx, "books", "k")
		if !errors.Is(err, model.ErrUnavailable) {
			t.Fatalf("第 %d 个读：要回「暂时不可用」，实际是 %v", i+2, err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("第 %d 个读用了 %s：已经知道选不出主节点，不该再等", i+2, d.Round(time.Millisecond))
		}
	}
	start = time.Now()
	_, err = other.e.PutObject(ctx, "books", "k2", bytes.NewReader([]byte("x")), 1, Object{ContentType: "text/plain"}, nil)
	if !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("停掉主节点之后写：要回「暂时不可用」，实际是 %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("写用了 %s：已经知道选不出主节点，不该再等", d.Round(time.Millisecond))
	}

	// 主节点回来之后照常读写（「暂时不可用」的记录过一会儿就失效）。
	leader.restart(t, 2)
	waitCluster(t, other, 2)
	putObj(t, other.e, "books", "k3", []byte("again"), "text/plain")
	_, got := readObj(t, other.e, "books", "k3")
	same(t, "主节点回来之后写的对象", got, []byte("again"))
}

// leaderOf 是一台节点记下的某个分区的主节点，调试用。
func leaderOf(e *Engine, sid uint64) string {
	g := e.m.Group(sid)
	switch {
	case g == nil:
		return "-"
	case g.Leader() == "":
		return "(none)"
	}
	return g.Leader()
}

// membersOf 把一台节点记下的某个分区的成员列出来（有投票权的带 *），调试用。
func membersOf(e *Engine, sid uint64) string {
	g := e.m.Group(sid)
	if g == nil {
		return "[-]"
	}
	var b strings.Builder
	b.WriteByte('[')
	for _, p := range g.Peers() {
		if p.Voter {
			b.WriteByte('*')
		}
		b.WriteString(p.ID)
		b.WriteByte(' ')
	}
	b.WriteByte(']')
	return b.String()
}

// putObjSoon 同 putObj，刚停过节点的那一两秒里可能正好在选主节点，所以遇到「暂时不可用」就重试。
func putObjSoon(t *testing.T, e *Engine, bucket, key string, data []byte) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err := e.PutObject(ctx, bucket, key, bytes.NewReader(data), int64(len(data)), Object{ContentType: "application/octet-stream"}, nil)
		cancel()
		if err == nil {
			return
		}
		if !errors.Is(err, model.ErrUnavailable) || time.Now().After(deadline) {
			who := "root=" + leaderOf(e, shard.Root) + membersOf(e, shard.Root)
			for _, s := range objectShards(e) {
				if n, err := strconv.ParseUint(s.ID, 10, 64); err == nil {
					who += " shard" + s.ID + "=" + leaderOf(e, n) + membersOf(e, n)
				}
			}
			t.Fatalf("写 %s/%s（%d 字节）: %v（主节点：%s）", bucket, key, len(data), err, who)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// health 读一份集群概况。
func health(t *testing.T, e *Engine) ClusterHealth {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h, err := e.Meta.ClusterHealth(ctx)
	if err != nil {
		t.Fatalf("读集群概况: %v", err)
	}
	return h
}

// waitHealth 等到集群概况满足 cond。
func waitHealth(t *testing.T, e *Engine, what string, cond func(ClusterHealth) bool) ClusterHealth {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var h ClusterHealth
	for time.Now().Before(deadline) {
		if h = health(t, e); cond(h) {
			return h
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("一分钟内集群概况没有等到「%s」：现在是 %+v", what, h)
	return h
}

// 缺副本的数按「现有节点放得下几份」算。目标副本数是 2 而集群只有一台时，卷只能存 1 份，不算缺副本。
func TestHealthCountsOnlyCopiesThatFit(t *testing.T) {
	n1 := startNode(t, "n1", "", 2)
	mkBucket(t, n1.e, "books")
	putObj(t, n1.e, "books", "k", pattern(200<<10), "application/octet-stream")
	h := waitHealth(t, n1.e, "有一个分区和一个卷", func(h ClusterHealth) bool { return h.Shards == 1 && h.Volumes == 1 })
	if h.Total != 1 || h.Replicas != 2 {
		t.Fatalf("应该是 1 台节点、目标副本数 2，实际是 %d 台、目标 %d", h.Total, h.Replicas)
	}
	if h.UnderReplicated != 0 || h.VolumesUnderReplicated != 0 {
		t.Fatalf("单机不该报缺副本：缺副本的分区 %d 个、卷 %d 个", h.UnderReplicated, h.VolumesUnderReplicated)
	}

	// 加到两台：第二份副本补上之后仍然是 0。
	n2 := startNode(t, "n2", n1.addr, 2)
	waitCluster(t, n1, 2)
	h = waitHealth(t, n2.e, "两台都不缺副本", func(h ClusterHealth) bool {
		return h.Total == 2 && h.UnderReplicated == 0 && h.VolumesUnderReplicated == 0
	})
	t.Logf("两台时：%+v", h)
}

// 副本比主副本短的卷，补齐之后「落后」的标记要及时去掉，不能等下一轮（正在写的卷两轮之间隔 15 秒）：
// 节点刚回来那阵，卷其实已经补齐了，集群概况里不该还报着落后。
func TestLagFlagClearsOnceTheTailArrives(t *testing.T) {
	nodes := map[string]*testNode{"n1": startNode(t, "n1", "", 2)}
	nodes["n2"] = startNode(t, "n2", nodes["n1"].addr, 2)
	nodes["n3"] = startNode(t, "n3", nodes["n1"].addr, 2)
	waitCluster(t, nodes["n1"], 3)
	// 三台都拿到根分区的投票权再开始：刚入群的那两台先是出不投票的副本，这期间根分区只有一票，
	// 停错一台整个集群就选不出主节点，量不出「落后」。
	waitNode(t, nodes["n1"].e, nodes["n2"].id, func(n model.Node) bool { return n.Voter })
	waitNode(t, nodes["n1"].e, nodes["n3"].id, func(n model.Node) bool { return n.Voter })
	mkBucket(t, nodes["n1"].e, "books")
	putObj(t, nodes["n1"].e, "books", "one", pattern(200<<10), "application/octet-stream")

	// 找到正在写的那个卷，挑一个不是主副本的节点当作掉线的那一台。
	var laggard *testNode
	var vol model.Volume
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && laggard == nil {
		for _, v := range volumesOf(t, nodes["n1"].e) {
			if v.State != model.VolOpen || len(v.Replicas) != 2 {
				continue
			}
			for _, id := range v.Replicas {
				if id != v.Primary && nodes[id] != nil {
					laggard, vol = nodes[id], v
				}
			}
		}
		if laggard == nil {
			time.Sleep(150 * time.Millisecond)
		}
	}
	if laggard == nil {
		t.Fatalf("半分钟内没有看到一个有两个副本、正在写的卷")
	}
	// 它回来之后报「落后」、卷的尾巴到了、标记要马上清掉——这几步在这里直接摆出来量。真要让一个卷短着，
	// 得让主副本推不过去半分钟以上，测起来又慢又不稳。
	// 把「短了」的记录往回拨一分钟：落后的卷数（lagging，随心跳报上去，集群概况里看得见）就是 1。
	setLag := func() {
		laggard.e.lmu.Lock()
		laggard.e.lag = map[string]time.Time{vol.ID: time.Now().Add(-time.Minute)}
		laggard.e.lmu.Unlock()
	}
	laggard.close()
	laggard.restart(t, 2)
	src := laggard.e.replicaAddr(t.Context(), vol)
	if src == "" {
		t.Fatalf("回来之后名册里找不到卷 %s 的主副本 %s", vol.ID, vol.Primary)
	}
	// 连着来两回：第二回也要清，说明看完了记录没有留着、下次还看得上。
	for range 2 {
		setLag()
		start := time.Now()
		laggard.e.watchTail(src, vol.ID)
		for laggard.e.lagging() != 0 {
			d := time.Since(start)
			// watchTail 每 2 秒核对一次，慢的机器上再放宽些
			if d > 15*time.Second {
				t.Fatalf("尾巴到了 15 秒之后「落后」还报着：应该核对一两回就清")
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Logf("尾巴到了之后 %s 清掉", time.Since(start).Round(time.Millisecond))
	}
}
