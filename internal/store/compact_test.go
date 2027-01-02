package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/root"
)

// shortenCompaction 把「封口之后等多久才压」缩短；改成「压实中」之后到数最后一遍之间隔 settle。
func shortenCompaction(t *testing.T, settle time.Duration) {
	t.Helper()
	oldWait, oldSettle := compactWait, compactSettle
	t.Cleanup(func() { compactWait, compactSettle = oldWait, oldSettle })
	compactWait, compactSettle = 2*time.Second, settle
}

// volumeRow 读卷表里一个卷此刻的记录；卷表里已经没有它了返回 false。
func volumeRow(t *testing.T, e *Engine, id string) (model.Volume, bool) {
	t.Helper()
	for _, v := range volumesOf(t, e) {
		if v.ID == id {
			return v, true
		}
	}
	return model.Volume{}, false
}

// sealNow 把一个卷封口，封口的时间算作很久以前：等够了时候就该压了。
func sealNow(t *testing.T, e *Engine, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, ok, err := e.volumeInfo(ctx, id)
	if err != nil || !ok {
		t.Fatalf("读卷 %s 的记录：在不在=%v，错误=%v", id, ok, err)
	}
	v.State, v.SealedAt = model.VolSealed, time.Now().Add(-time.Hour)
	if err := proposeRoot(ctx, e, root.OpPutVolume, root.VolumeHead{V: v}, nil); err != nil {
		t.Fatalf("把卷 %s 封口：%v", id, err)
	}
}

// putTrash 往 bucket 里写一个留下来的对象和 deleted 个随后删掉的对象。
func putTrash(t *testing.T, e *Engine, bucket string, deleted int) []byte {
	t.Helper()
	keep := pattern(1 << 20)
	putObj(t, e, bucket, "keep.bin", keep, "")
	for i := range deleted {
		key := fmt.Sprintf("gone/%02d.bin", i)
		putObj(t, e, bucket, key, pattern(1<<20), "")
		if err := e.DeleteObject(context.Background(), bucket, key); err != nil {
			t.Fatalf("删 %s: %v", key, err)
		}
	}
	return keep
}

// 一批对象传完又全删了，卷没写满、还开着：闲置一阵之后要被封口、压实、删掉，地方腾出来；
// 留下来的对象读回来一样；之后的对象写进新的卷。
func TestAnIdleOpenVolumeIsSealedAndCompacted(t *testing.T) {
	oldSeal, oldRecheck, oldWait, oldSettle := idleSealAfter, idleRecheck, compactWait, compactSettle
	t.Cleanup(func() {
		idleSealAfter, idleRecheck, compactWait, compactSettle = oldSeal, oldRecheck, oldWait, oldSettle
	})
	idleSealAfter, idleRecheck, compactWait, compactSettle = 3*time.Second, time.Second, 2*time.Second, 200*time.Millisecond

	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	objectShardReady(t, n.e)
	ctx := context.Background()
	if err := n.e.Meta.InsertBucket(ctx, Bucket{Name: "trash", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶: %v", err)
	}
	keep := pattern(1 << 20)
	putObj(t, n.e, "trash", "keep.bin", keep, "")
	first := volumesOf(t, n.e)
	if len(first) != 1 {
		t.Fatalf("写了一个对象之后卷表里有 %d 个卷，应该是 1 个", len(first))
	}
	var gone []string
	for i := range 12 {
		key := fmt.Sprintf("gone/%02d.bin", i)
		putObj(t, n.e, "trash", key, pattern(2<<20), "")
		gone = append(gone, key)
	}
	for _, key := range gone {
		if err := n.e.DeleteObject(ctx, "trash", key); err != nil {
			t.Fatalf("删 %s: %v", key, err)
		}
	}
	// 刚删完：卷还开着，闲置的时间还没到，什么都不会动它。
	if vols := volumesOf(t, n.e); len(vols) != 1 || vols[0].State != model.VolOpen {
		t.Fatalf("刚删完卷就不在写的状态了：%+v", vols)
	}

	// 等它封口、压实、退场：卷表里和磁盘上都不再有原来那个卷。留下来的那一个对象会被搬进一个新的卷
	// （压实就是把活着的数据挪走、再删掉旧卷），所以卷表里还会剩一个开着的卷，只是不是原来那个。
	old := first[0].ID
	oldGone := func() bool {
		if n.e.vols.Has(old) {
			return false
		}
		for _, v := range volumesOf(t, n.e) {
			if v.ID == old {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(150 * time.Second)
	for !oldGone() && time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
	}
	if !oldGone() {
		states := make([]string, 0)
		for _, v := range volumesOf(t, n.e) {
			states = append(states, v.ID+":"+v.State)
		}
		t.Fatalf("两分半之后旧卷还在：卷表里 %v，本机还有它的文件=%v", states, n.e.vols.Has(old))
	}
	_, got := readObj(t, n.e, "trash", "keep.bin")
	same(t, "留下来的对象", got, keep)

	// 之后的对象写进新的卷（就是搬过去的那一个）；这个卷里活着的占绝大多数，闲置再久也不该封。
	putObj(t, n.e, "trash", "after.bin", pattern(3<<20), "")
	vols := volumesOf(t, n.e)
	if len(vols) != 1 || vols[0].ID == old || vols[0].State != model.VolOpen {
		t.Fatalf("之后写的对象没有落进一个新的、开着的卷：%+v", vols)
	}
	time.Sleep(4 * idleSealAfter)
	if vols = volumesOf(t, n.e); len(vols) != 1 || vols[0].State != model.VolOpen {
		t.Fatalf("活着的数据占绝大多数的卷被闲置封口了：%+v", vols)
	}
	_, got = readObj(t, n.e, "trash", "keep.bin")
	same(t, "留下来的对象（最后再看一遍）", got, keep)
}

// 三台各建各的卷：对象是从哪台写进去的，就落在那台自己建的卷里。都传完又全删了，三个卷都要被封口、
// 压实、删掉，不管根分区的主节点是哪台。压实原先只让根分区的主节点跑，它只压得了自己建的卷，
// 另外两个卷封了口就再没人管（容器里量到过：删掉 4.2 GB，十分钟后还有一半多没回来）。
func TestEveryNodeCompactsTheSealedVolumesItLeads(t *testing.T) {
	oldSeal, oldRecheck, oldWait, oldSettle := idleSealAfter, idleRecheck, compactWait, compactSettle
	t.Cleanup(func() {
		idleSealAfter, idleRecheck, compactWait, compactSettle = oldSeal, oldRecheck, oldWait, oldSettle
	})
	idleSealAfter, idleRecheck, compactWait, compactSettle = 3*time.Second, time.Second, 2*time.Second, 200*time.Millisecond

	nodes := []*testNode{startNode(t, "n1", "", 2)}
	for i := 2; i <= 3; i++ {
		nodes = append(nodes, startNode(t, fmt.Sprintf("n%d", i), nodes[0].addr, 2))
	}
	for _, n := range nodes {
		waitReady(t, n)
		objectShardReady(t, n.e)
	}
	ctx := context.Background()
	if err := nodes[0].e.Meta.InsertBucket(ctx, Bucket{Name: "trash", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶: %v", err)
	}
	var keys []string
	for i := range 9 {
		key := fmt.Sprintf("gone/%02d.bin", i)
		putObj(t, nodes[i%len(nodes)].e, "trash", key, pattern(2<<20), "")
		keys = append(keys, key)
	}
	var olds []string
	for _, n := range nodes {
		for _, v := range volumesOf(t, n.e) {
			if v.Primary == n.id {
				olds = append(olds, v.ID)
			}
		}
	}
	if len(olds) != len(nodes) {
		t.Fatalf("三台各写了几个对象之后，各自主副本名下共有 %d 个卷，应该是 %d 个：%+v", len(olds), len(nodes), volumesOf(t, nodes[0].e))
	}
	for _, key := range keys {
		if err := nodes[0].e.DeleteObject(ctx, "trash", key); err != nil {
			t.Fatalf("删 %s: %v", key, err)
		}
	}

	allGone := func() bool {
		for _, v := range volumesOf(t, nodes[0].e) {
			if slices.Contains(olds, v.ID) {
				return false
			}
		}
		for _, n := range nodes {
			for _, id := range olds {
				if n.e.vols.Has(id) {
					return false
				}
			}
		}
		return true
	}
	deadline := time.Now().Add(150 * time.Second)
	for !allGone() && time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
	}
	if !allGone() {
		states := make([]string, 0)
		for _, v := range volumesOf(t, nodes[0].e) {
			states = append(states, v.ID+"@"+v.Primary+":"+v.State)
		}
		var left []string
		for _, n := range nodes {
			for _, id := range olds {
				if n.e.vols.Has(id) {
					left = append(left, n.id+" 还有 "+id)
				}
			}
		}
		t.Fatalf("两分半之后还有旧卷没清掉：卷表里 %v；%v", states, left)
	}
}

// volumeGone 说明一个卷是不是彻底清掉了：卷表里没有它，这台节点的盘上也没有它的文件。
func volumeGone(t *testing.T, e *Engine, id string) bool {
	t.Helper()
	if e.vols.Has(id) {
		return false
	}
	_, ok := volumeRow(t, e, id)
	return !ok
}

// waitGone 等一个卷彻底清掉，超了 limit 就把卷表和盘上的情况报出来。
func waitGone(t *testing.T, e *Engine, id string, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if volumeGone(t, e, id) {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	v, _ := volumeRow(t, e, id)
	t.Fatalf("%s 之后卷 %s 还没清掉：卷表里它是 %+v，盘上还有它的文件=%v", limit, id, v, e.vols.Has(id))
}

// 卷表里写着「本机在压」，本机却没有在压它（压实做到一半重启之后、或者收尾的那条命令没记上，就是这样）：
// 卷要被改回「封口」，之后重新压一遍、退场；留下的对象读得回来，旧卷的文件也从盘上删掉。
func TestACompactionInterruptedOnThisNodeIsFinished(t *testing.T) {
	shortenCompaction(t, 500*time.Millisecond)

	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	objectShardReady(t, n.e)
	mkBucket(t, n.e, "trash")
	keep := putTrash(t, n.e, "trash", 8)
	old := volumesOf(t, n.e)[0].ID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, ok, err := n.e.volumeInfo(ctx, old)
	if err != nil || !ok {
		t.Fatalf("读卷 %s 的记录：在不在=%v，错误=%v", old, ok, err)
	}
	v.State, v.Primary, v.SealedAt = model.VolCompacting, n.id, time.Now().Add(-time.Hour)
	if err := proposeRoot(ctx, n.e, root.OpPutVolume, root.VolumeHead{V: v}, nil); err != nil {
		t.Fatalf("把卷写成「压实中」：%v", err)
	}
	if n.e.isCompacting(old) {
		t.Fatal("本机并没有在压这个卷")
	}

	// 之后重新压一遍、退场。改回「封口」之后紧接着就重新压，采样的间隔里不一定看得到「封口」那一下。
	waitGone(t, n.e, old, 150*time.Second)
	_, got := readObj(t, n.e, "trash", "keep.bin")
	same(t, "留下来的对象", got, keep)
}

// 真的在压实做到一半把节点停掉再拉起来：新起来的进程不记得自己在压哪个卷。最后卷照样被回收，数据完好。
func TestACompactionInterruptedByARestartIsFinished(t *testing.T) {
	// 改成「压实中」之后到数最后一遍之间留五秒：这一段时间里把节点停掉。
	shortenCompaction(t, 5*time.Second)

	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	objectShardReady(t, n.e)
	mkBucket(t, n.e, "trash")
	keep := putTrash(t, n.e, "trash", 8)
	old := volumesOf(t, n.e)[0].ID

	sealNow(t, n.e, old)
	deadline := time.Now().Add(time.Minute)
	for {
		if v, ok := volumeRow(t, n.e, old); ok && v.State == model.VolCompacting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("封口之后一分钟还没开始压实：%+v", volumesOf(t, n.e))
		}
		time.Sleep(100 * time.Millisecond)
	}
	n.restart(t, 1)
	waitReady(t, n)
	objectShardReady(t, n.e)

	waitGone(t, n.e, old, 150*time.Second)
	_, got := readObj(t, n.e, "trash", "keep.bin")
	same(t, "重启之后留下来的对象", got, keep)
}

// 压实做到一半节点停机没再起来：卷表里写着它在压，别的节点原先谁也不会去动这个卷。
// 主副本不在线之后，根分区的主节点把卷改回「封口」、换一台接着压，最后照样退场。
func TestACompactionLeftByAnOfflineNodeIsTakenOver(t *testing.T) {
	shortenCompaction(t, 500*time.Millisecond)

	nodes := []*testNode{startNode(t, "n1", "", 2)}
	for i := 2; i <= 3; i++ {
		nodes = append(nodes, startNode(t, fmt.Sprintf("n%d", i), nodes[0].addr, 2))
	}
	for _, n := range nodes {
		waitReady(t, n)
		objectShardReady(t, n.e)
	}
	waitCluster(t, nodes[0], 3)
	// 三台都有投票权之后再停掉一台，剩下的两台才凑得出多数派。
	lead, others := nodes[0], nodes[1:]
	ctx := context.Background()
	deadline := time.Now().Add(90 * time.Second)
	for len(lead.e.rootVoters()) != 3 {
		if time.Now().After(deadline) {
			t.Fatalf("一分半之内三台没有都拿到投票权，现在是 %v", lead.e.rootVoters())
		}
		time.Sleep(200 * time.Millisecond)
	}
	mkBucket(t, lead.e, "trash")
	keep := putTrash(t, lead.e, "trash", 8)
	old := volumesOf(t, lead.e)[0].ID
	deadline = time.Now().Add(90 * time.Second)
	for {
		enough := true
		for _, s := range objectShards(lead.e) {
			enough = enough && s.Voters == 3
		}
		if enough {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("一分半之内对象分区没有三个有投票权的节点：%+v", objectShards(lead.e))
		}
		time.Sleep(200 * time.Millisecond)
	}

	// 这个卷在另一台上也有了一份，就当是那一台在压它。
	deadline = time.Now().Add(time.Minute)
	var mover *testNode
	for mover == nil {
		for _, n := range others {
			if n.e.vols.Has(old) {
				mover = n
			}
		}
		if mover != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("一分钟之后另外两台都还没有这个卷的文件")
		}
		time.Sleep(200 * time.Millisecond)
	}
	mover.close()
	deadline = time.Now().Add(time.Minute)
	for {
		table, err := lead.e.nodeTable(ctx)
		if err != nil {
			t.Fatalf("读名册：%v", err)
		}
		if !lead.e.alive(table[mover.id]) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("一分钟之后 %s 还把 %s 当成在线", lead.id, mover.id)
		}
		time.Sleep(500 * time.Millisecond)
	}
	v, ok, err := lead.e.volumeInfo(ctx, old)
	if err != nil || !ok {
		t.Fatalf("读卷 %s 的记录：在不在=%v，错误=%v", old, ok, err)
	}
	v.State, v.Primary, v.SealedAt = model.VolCompacting, mover.id, time.Now().Add(-time.Hour)
	if err := proposeRoot(ctx, lead.e, root.OpPutVolume, root.VolumeHead{V: v}, nil); err != nil {
		t.Fatalf("把卷写成「%s 在压」：%v", mover.id, err)
	}

	// 压它的那一台已经停了，改回去、接着压的只能是别的节点。最后卷被清掉，数据完好。
	waitGone(t, lead.e, old, 150*time.Second)
	_, got := readObj(t, lead.e, "trash", "keep.bin")
	same(t, "留下来的对象", got, keep)
	for _, n := range others {
		if n.stale {
			continue
		}
		if n.e.vols.Has(old) {
			t.Fatalf("%s 的盘上还留着旧卷 %s 的文件", n.id, old)
		}
	}
}
