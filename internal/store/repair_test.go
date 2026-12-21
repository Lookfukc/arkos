package store

import (
	"bytes"
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
	"gitee.com/xie-fanlei/arkos/internal/root"
	"gitee.com/xie-fanlei/arkos/internal/shard"
)

func volumesOf(t *testing.T, e *Engine) []model.Volume {
	t.Helper()
	vols, err := localRoot(e, root.ListVolumes)
	if err != nil {
		t.Fatalf("列卷: %v", err)
	}
	return vols
}

// shortCopy 检查每个卷名单上的副本手上都有这一卷、而且和主副本一样长。没了的节点（stale）不看。
// 都齐了回空串；否则回第一条不对的地方。
func shortCopy(nodes map[string]*testNode, vols []model.Volume) string {
	for _, v := range vols {
		p := nodes[v.Primary]
		if p == nil || p.stale {
			return "主副本 " + v.Primary + " 不在了，没人换上来：" + v.ID
		}
		pv, ok := p.e.vols.Get(v.ID)
		if !ok {
			return v.Primary + " 手上没有自己的卷 " + v.ID
		}
		for _, id := range v.Replicas {
			if n := nodes[id]; n != nil && !n.stale {
				if nv, ok := n.e.vols.Get(v.ID); !ok {
					return id + " 手上没有卷 " + v.ID
				} else if nv.Length() != pv.Length() {
					return id + " 上的卷 " + v.ID + " 比主副本短"
				}
			}
		}
	}
	return ""
}

// 一台节点没了：它手上那些卷的副本要挪到还在的节点上，每个卷还是两份；它带着空盘回来之后
// 也读得到、集群概况里不该有欠账。
func TestVolumeCopiesMoveWhenANodeIsGone(t *testing.T) {
	ctx := context.Background()
	a := startNode(t, "n1", "", 2)
	waitReady(t, a)
	b := startNode(t, "n2", a.addr, 2)
	c := startNode(t, "n3", a.addr, 2)
	waitCluster(t, a, 3)
	objectShardReady(t, a.e)
	if err := a.e.Meta.InsertBucket(ctx, Bucket{Name: "move", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶: %v", err)
	}
	data := map[string][]byte{"one.bin": pattern(300 << 10), "two.bin": pattern(300 << 10), "three.bin": pattern(300 << 10)}
	putObj(t, a.e, "move", "one.bin", data["one.bin"], "")
	putObj(t, b.e, "move", "two.bin", data["two.bin"], "")
	putObj(t, c.e, "move", "three.bin", data["three.bin"], "")
	nodes := map[string]*testNode{"n1": a, "n2": b, "n3": c}

	// 健康的时候：每个卷两份，副本都齐
	var why string
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); {
		if why = shortCopy(nodes, volumesOf(t, a.e)); why == "" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if why != "" {
		t.Fatalf("三台都在的时候副本就不齐：%s", why)
	}

	// n3 没了（停掉、盘也清掉）：名册里把它划掉，它手上的副本挪到 n2 身上
	c.close()
	if err := os.RemoveAll(c.dir); err != nil {
		t.Fatalf("清掉 n3 的数据目录: %v", err)
	}
	for deadline := time.Now().Add(150 * time.Second); time.Now().Before(deadline); {
		vols := volumesOf(t, a.e)
		moved := true
		for _, v := range vols {
			if slices.Contains(v.Replicas, c.id) || len(v.Replicas) != 2 {
				moved = false
			}
		}
		if why = shortCopy(nodes, vols); moved && why == "" {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if why != "" {
		t.Fatalf("n3 没了之后副本没挪到别的节点上：%s", why)
	}

	// n3 带着空盘回来：数据读得到，概况里没有欠账
	c.e, c.stop, c.done = openTest(t, c.id, c.addr, c.dir, a.addr, 2)
	c.stale = false
	waitCluster(t, a, 3)
	// 盘慢的时候（整套测试一起跑）追上并补成有投票权的副本要一两分钟：这里等的是「迟早会补齐」，不是速度。
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); {
		if h, err := a.e.Meta.ClusterHealth(ctx); err == nil && h.UnderReplicated == 0 && h.VolumesUnderReplicated == 0 && h.VolumesBehind == 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if h, err := a.e.Meta.ClusterHealth(ctx); err != nil || h.UnderReplicated != 0 || h.Unavailable != 0 ||
		h.VolumesUnderReplicated != 0 || h.VolumesUnavailable != 0 || h.VolumesBehind != 0 {
		t.Fatalf("n3 回来之后概况里还有欠账：%+v，%v", h, err)
	}
	for _, n := range []*testNode{a, b, c} {
		for key, want := range data {
			if _, got := readObj(t, n.e, "move", key); !bytes.Equal(got, want) {
				t.Fatalf("从 %s 读 %s，内容不对", n.id, key)
			}
		}
	}
}

// 三台约好一起建群（初始成员写的是三台），其实是一台一台起来的：前两台凑够多数派、根分区已经能读写的时候，
// 第一个对象分区不能就建出来——那时名册里只有两台，建出来只有两票（名册更慢的时候只有一票），等第三台
// 上线之前哪台一停，这个分区的容错就差一截。要等三台都上线再建，建出来就是三票。
func TestFirstShardWaitsForTheWholeCluster(t *testing.T) {
	a, b, c := blankNode(t, "n1"), blankNode(t, "n2"), blankNode(t, "n3")
	peers := []Peer{{a.id, a.addr}, {b.id, b.addr}, {c.id, c.addr}}
	startFixed(t, a, peers, 2)
	startFixed(t, b, peers, 2)
	waitReady(t, a)
	waitCluster(t, a, 2)
	time.Sleep(3*passEvery + 2*time.Second) // 名册里有两台之后再过三轮
	if list, err := a.e.loadShards(context.Background()); err != nil || len(list) != 0 {
		t.Fatalf("三台没到齐就建了对象分区：%+v（%v）", list, err)
	}

	startFixed(t, c, peers, 2)
	waitCluster(t, a, 3)
	objectShardReady(t, a.e)
	waitShardCopies(t, a.e, 3)
	list, err := a.e.loadShards(context.Background())
	if err != nil || len(list) != 1 || list[0].Voters != 3 || len(list[0].Replicas) != 3 {
		t.Fatalf("第一个对象分区该是三票：%+v（%v）", list, err)
	}
}

// 一个分区有投票权的副本都不在线：补副本这件事对它无能为力（改成员要它的主节点来办），要马上跳过去。
// 要是每次都去找它的主节点，一等就是十秒，会把这一轮的时间占光，排在后面的补卷副本、封口、压实全都轮不上。
func TestAShardWithoutAVoterIsSkippedAtOnce(t *testing.T) {
	a := startNode(t, "n1", "", 2)
	waitReady(t, a)
	b := startNode(t, "n2", a.addr, 2)
	waitCluster(t, a, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	online, err := a.e.onlineNodes(ctx)
	if err != nil {
		t.Fatalf("列在线的节点: %v", err)
	}
	on := map[string]bool{}
	for _, n := range online {
		on[n.ID] = true
	}
	nodes, _ := a.e.nodeTable(ctx)
	s := model.Shard{ID: model.ShardID(7), Kind: model.ShardObject, Start: []byte("o7"), State: model.ShardReady,
		Replicas: []string{"ghost", a.id, b.id}, Voters: 1}

	before := time.Now()
	a.e.repairOneShard(ctx, s, online, on, nodes, 3)
	if took := time.Since(before); took > time.Second {
		t.Fatalf("有投票权的副本都不在线的分区该马上跳过，却花了 %v", took)
	}
}

func rootVoters(t *testing.T, e *Engine) int {
	t.Helper()
	g := e.m.Group(shard.Root)
	if g == nil {
		return 0
	}
	n := 0
	for _, p := range g.Peers() {
		if p.Voter {
			n++
		}
	}
	return n
}

// 第三台比第二台晚入群：第二台已经拿到投票权之后，第三台也必须拿到。
// 以前 repairRootVoters 数票的时候，把「给已经有投票权的节点再加一次」也算成一票（Raft 库不拒绝这种请求，
// 票数却不会真的多），数够了就收工，排在后面的第三台一直轮不到；停掉第一台就选不出新的主节点。
// 三台一起来的时候碰不上（第二、第三台在同一轮里一起提上去），所以这个用例故意让第三台晚到。
func TestALateThirdNodeGetsItsVoteOnTheRootShard(t *testing.T) {
	if testing.Short() {
		t.Skip("短模式不起三节点")
	}
	n1 := startNode(t, "n1", "", 2)
	waitReady(t, n1)
	n2 := startNode(t, "n2", n1.addr, 2)
	waitReady(t, n2)
	waitCluster(t, n1, 2)
	waitRootVoters(t, n2.e, 2) // 第二台已经拿到了投票权

	n3 := startNode(t, "n3", n1.addr, 2)
	waitReady(t, n3)
	waitCluster(t, n1, 3)
	waitShardCopies(t, n3.e, 3)
	deadline := time.Now().Add(30 * time.Second)
	for rootVoters(t, n3.e) < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("第三台晚入群之后根分区上还是只有 %d 个有投票权的节点", rootVoters(t, n3.e))
		}
		time.Sleep(100 * time.Millisecond)
	}
}
