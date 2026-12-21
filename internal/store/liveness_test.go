package store

import (
	"bytes"
	"context"
	"io/fs"
	"slices"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
	"gitee.com/xie-fanlei/arkos/internal/root"
	"gitee.com/xie-fanlei/arkos/internal/shard"
)

func rosterRow(t *testing.T, e *Engine, id string) model.Node {
	t.Helper()
	n, err := localRoot(e, func(r *shard.Reader) (model.Node, error) {
		x, ok, err := root.GetNode(r, id)
		if err != nil {
			return x, err
		}
		if !ok {
			return x, fs.ErrNotExist
		}
		return x, nil
	})
	if err != nil {
		t.Fatalf("读名册：%v", err)
	}
	if n.ID == "" {
		t.Fatalf("名册里没有 %s", id)
	}
	return n
}

// 控制循环被一件很慢的事卡住（比如拷一个几个 GiB 的卷）的时候，心跳不能跟着停：别的节点超过 offlineAfter
// 没听到本机的心跳就把本机当成离线的了，本机上的卷全被挪走、正在写的请求跟着失败。所以心跳单独一个循环。
// 这里把 n2 的控制循环卡住比 offlineAfter 还久，看 n1 那头的名册里 n2 是不是一直在线、卷还在不在它手上。
func TestHeartbeatKeepsGoingWhileTheControlLoopIsStuck(t *testing.T) {
	ctx := context.Background()
	a := startNode(t, "n1", "", 2)
	waitReady(t, a)
	b := startNode(t, "n2", a.addr, 2)
	waitCluster(t, a, 2)
	objectShardReady(t, a.e)
	if err := a.e.Meta.InsertBucket(ctx, Bucket{Name: "beat", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	data := pattern(300 << 10)
	putObj(t, b.e, "beat", "one.bin", data, "")
	vol := ""
	for _, v := range volumesOf(t, b.e) {
		if v.Primary == b.id {
			vol = v.ID
		}
	}
	if vol == "" {
		t.Fatalf("n2 写完之后该有一个主副本是 n2 的卷：%+v", volumesOf(t, b.e))
	}

	// 把 n2 的控制循环卡住：它每轮一开始都要拿 e.cmu。
	hold := offlineAfter + 8*time.Second
	before := b.e.passes.Load()
	b.e.cmu.Lock()
	deadline := time.Now().Add(hold)
	var oldest time.Duration
	for time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
		if age := time.Since(rosterRow(t, a.e, b.id).LastSeen); age > oldest {
			oldest = age
		}
	}
	row := rosterRow(t, a.e, b.id)
	b.e.cmu.Unlock()
	if went := b.e.passes.Load() - before; went < 0 || went > 1 {
		t.Fatalf("这段测试的本意是卡住 n2 的控制循环，%s 里它却走了 %d 轮", hold, went)
	}
	if oldest > 2*passEvery {
		t.Fatalf("n2 的控制循环卡住的 %s 里，n1 最久有 %s 没听到 n2 的心跳", hold, oldest)
	}
	if row.Status != model.NodeOnline {
		t.Fatalf("控制循环只是慢，n2 没掉线，名册里却记成了 %s", row.Status)
	}

	// 放开之后再看几轮：n2 一直在线，它的卷不该被挪走。
	deadline = time.Now().Add(4 * passEvery)
	for time.Now().Before(deadline) {
		for _, v := range volumesOf(t, a.e) {
			if v.ID == vol && (v.State != model.VolOpen || v.Primary != b.id) {
				t.Fatalf("n2 一直在线，它的卷却被动了：state=%s primary=%s replicas=%v", v.State, v.Primary, v.Replicas)
			}
		}
		time.Sleep(passEvery / 2)
	}
	if _, got := readObj(t, a.e, "beat", "one.bin"); !bytes.Equal(got, data) {
		t.Fatal("内容和写进去的不一样")
	}
}

// 一个卷的名单里不再有本机时，本机这一份不马上删，过 dropAfter 才删：名单刚换过、别的副本还没跟上的那阵子，
// 这一份可能还是完整的。
func TestACopyIsKeptForAWhileAfterLeavingTheReplicaList(t *testing.T) {
	ctx := context.Background()
	a := startNode(t, "n1", "", 2)
	waitReady(t, a)
	b := startNode(t, "n2", a.addr, 2)
	c := startNode(t, "n3", a.addr, 2)
	waitCluster(t, a, 3)
	objectShardReady(t, a.e)
	if err := a.e.Meta.InsertBucket(ctx, Bucket{Name: "keep", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	data := pattern(300 << 10)
	putObj(t, a.e, "keep", "one.bin", data, "")
	nodes := map[string]*testNode{"n1": a, "n2": b, "n3": c}

	// 等这一份写全（两份一样长）。
	var vol model.Volume
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		vols := volumesOf(t, a.e)
		if len(vols) == 1 && len(vols[0].Replicas) == 2 && shortCopy(nodes, vols) == "" {
			vol = vols[0]
			break
		}
		time.Sleep(passEvery / 2)
	}
	if vol.ID == "" {
		t.Fatalf("一分钟里没等到两份一样长的卷：%+v", volumesOf(t, a.e))
	}
	var leaving *testNode
	for _, id := range vol.Replicas {
		if id != vol.Primary {
			leaving = nodes[id]
		}
	}
	var fresh string
	for id := range nodes {
		if !slices.Contains(vol.Replicas, id) {
			fresh = id
		}
	}
	if leaving == nil || fresh == "" {
		t.Fatalf("名单不对：%+v", vol)
	}

	// 把名单换成「主副本 + 名单外的第三台」。
	next := vol
	next.Replicas = []string{vol.Primary, fresh}
	if err := proposeRoot(ctx, a.e, root.OpPutVolume, root.VolumeHead{V: next}, nil); err != nil {
		t.Fatal(err)
	}

	// 接下来几轮：出去的那一台手上这一份还在，直到新进来的那一台补齐。
	var caught bool
	deadline = time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if !leaving.e.vols.Has(vol.ID) {
			t.Fatalf("刚出名单，%s 手上这一份就删了（该留 %s）", leaving.id, dropAfter)
		}
		vols := volumesOf(t, a.e)
		if len(vols) == 1 && slices.Equal(vols[0].Replicas, next.Replicas) && shortCopy(nodes, vols) == "" {
			caught = true
			break
		}
		time.Sleep(passEvery / 2)
	}
	if !caught {
		t.Fatalf("新名单没落地或第三台没补齐：%+v", volumesOf(t, a.e))
	}

	// 把「看到它出名单」的时间拨到 dropAfter 之前：下一轮就删。
	leaving.e.cmu.Lock()
	if leaving.e.left == nil {
		leaving.e.left = map[string]time.Time{}
	}
	leaving.e.left[vol.ID] = time.Now().Add(-dropAfter - time.Minute)
	leaving.e.cmu.Unlock()
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && leaving.e.vols.Has(vol.ID) {
		time.Sleep(passEvery / 2)
	}
	if leaving.e.vols.Has(vol.ID) {
		t.Fatalf("出了名单超过 %s，%s 手上这一份还在", dropAfter, leaving.id)
	}
	for _, n := range []*testNode{a, b, c} {
		if _, got := readObj(t, n.e, "keep", "one.bin"); !bytes.Equal(got, data) {
			t.Fatalf("从 %s 读回来的内容和写进去的不一样", n.id)
		}
	}
}
