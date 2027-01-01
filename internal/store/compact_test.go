package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
)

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
