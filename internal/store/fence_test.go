package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/root"
)

// shortFence 把「卷表多久读一次」缩短：下面几个测试要等节点手里的卷表过期。
func shortFence(t *testing.T) {
	t.Helper()
	old := fenceRefresh
	t.Cleanup(func() { fenceRefresh = old })
	fenceRefresh = 50 * time.Millisecond
}

// markVolume 直接改卷表里一个卷的状态。节点手上那份卷表不会跟着变，要等到它下一次去读。
func markVolume(t *testing.T, e *Engine, id, state string) model.Volume {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, ok, err := e.volumeInfo(ctx, id)
	if err != nil || !ok {
		t.Fatalf("读卷 %s 的记录：在不在=%v，错误=%v", id, ok, err)
	}
	v.State = state
	if err := proposeRoot(ctx, e, root.OpPutVolume, root.VolumeHead{V: v}, nil); err != nil {
		t.Fatalf("把卷 %s 改成「%s」：%v", id, state, err)
	}
	return v
}

// lengthOf 是本机上这个卷的文件有多长。
func lengthOf(t *testing.T, e *Engine, id string) int64 {
	t.Helper()
	v, ok := e.vols.Get(id)
	if !ok {
		t.Fatalf("本机没有卷 %s", id)
	}
	return v.Length()
}

// 一个节点被别的节点当成离线，它的卷在卷表里被封了口，它手上那份还是旧的：
// 下一个对象不能再写进这个卷，要换一个卷写，写完读得回来。
func TestASealedVolumeIsNotWrittenToAnyMore(t *testing.T) {
	shortFence(t)
	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	objectShardReady(t, n.e)
	mkBucket(t, n.e, "books")
	putObj(t, n.e, "books", "first.bin", pattern(1<<20), "")
	vols := volumesOf(t, n.e)
	if len(vols) != 1 || vols[0].State != model.VolOpen {
		t.Fatalf("写了一个对象之后卷表里是 %+v，应该只有一个开着的卷", vols)
	}
	old := vols[0].ID
	before := lengthOf(t, n.e, old)

	markVolume(t, n.e, old, model.VolSealed)
	time.Sleep(4 * fenceRefresh)

	second := pattern(1 << 20)
	putObj(t, n.e, "books", "second.bin", second, "")
	if after := lengthOf(t, n.e, old); after != before {
		t.Fatalf("卷封口之后还往里写了 %d 字节", after-before)
	}
	_, got := readObj(t, n.e, "books", "second.bin")
	same(t, "写进新卷的对象", got, second)
	_, got = readObj(t, n.e, "books", "first.bin")
	same(t, "原来那个对象", got, pattern(1<<20))

	vols = volumesOf(t, n.e)
	var fresh int
	for _, v := range vols {
		if v.ID != old && v.State == model.VolOpen {
			fresh++
		}
	}
	if len(vols) != 2 || fresh != 1 {
		t.Fatalf("第二个对象应该写进一个新的、开着的卷，卷表里现在是 %+v", vols)
	}
}

// 分片所在的卷已经开始压实：这时候合并分片，生成的对象会指着正在被删的文件。
// 所以合并要回「暂时不可用」，对象不存在；卷退回「已封口」之后照常合并，读回来是对的。
func TestMergingPartsIsRefusedWhileTheirVolumeIsBeingCompacted(t *testing.T) {
	shortFence(t)
	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	objectShardReady(t, n.e)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	mkBucket(t, n.e, "books")
	upload, err := n.e.NewMultipartUpload(ctx, "books", "big.bin", "application/octet-stream", nil)
	if err != nil {
		t.Fatalf("开始分片上传：%v", err)
	}
	// 最后一片以外每一片至少 5 MB，这是合并的规矩；最后一片小一点没关系。
	p1, p2 := pattern(5<<20), pattern(2<<20)
	for i, p := range [][]byte{p1, p2} {
		if _, err := n.e.PutPart(ctx, upload, i+1, bytes.NewReader(p), int64(len(p)), nil); err != nil {
			t.Fatalf("传第 %d 片：%v", i+1, err)
		}
	}
	vols := volumesOf(t, n.e)
	if len(vols) != 1 {
		t.Fatalf("传了两片之后卷表里有 %d 个卷，应该是 1 个", len(vols))
	}
	vol := vols[0].ID

	// 当作这个卷正在被压实：卷表里写「压实中」，本机也记上「正在压它」（巡检会把没人压的「压实中」改回去）。
	markVolume(t, n.e, vol, model.VolCompacting)
	if !n.e.beginCompact(vol) {
		t.Fatal("本机已经在压别的卷了")
	}
	time.Sleep(4 * fenceRefresh)
	if _, err := n.e.CompleteMultipartUpload(ctx, upload, []int{1, 2}); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("分片所在的卷在压实，合并要回「暂时不可用」，实际是 %v", err)
	}
	if _, _, err := n.e.GetObject(ctx, "books", "big.bin"); !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("被拒绝的合并不该留下对象，读它得到 %v", err)
	}

	n.e.endCompact(vol)
	markVolume(t, n.e, vol, model.VolSealed)
	time.Sleep(4 * fenceRefresh)
	if _, err := n.e.CompleteMultipartUpload(ctx, upload, []int{1, 2}); err != nil {
		t.Fatalf("卷退回「已封口」之后合并：%v", err)
	}
	_, got := readObj(t, n.e, "books", "big.bin")
	same(t, "合并出来的对象", got, bytes.Join([][]byte{p1, p2}, nil))
}

// 压实数最后一遍活数据之前要等够 compactSettle，等过了各节点手里卷表最多能旧的时间；数完是 0，卷才退场。
func TestCompactionSettlesBeforeTheLastCount(t *testing.T) {
	if compactSettle < fenceGrace {
		t.Fatalf("压实改成「压实中」之后只等 %s 就数最后一遍，比各节点手里的卷表最多能旧的 %s 还短", compactSettle, fenceGrace)
	}
	oldSettle := compactSettle
	t.Cleanup(func() { compactSettle = oldSettle })
	compactSettle = 400 * time.Millisecond

	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	objectShardReady(t, n.e)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	mkBucket(t, n.e, "trash")
	keep := pattern(1 << 20)
	putObj(t, n.e, "trash", "keep.bin", keep, "")
	for i := range 12 {
		key := fmt.Sprintf("gone/%02d.bin", i)
		putObj(t, n.e, "trash", key, pattern(2<<20), "")
		if err := n.e.DeleteObject(ctx, "trash", key); err != nil {
			t.Fatalf("删 %s：%v", key, err)
		}
	}
	vols := volumesOf(t, n.e)
	if len(vols) != 1 {
		t.Fatalf("卷表里有 %d 个卷，应该是 1 个", len(vols))
	}
	old := markVolume(t, n.e, vols[0].ID, model.VolSealed)

	start := time.Now()
	n.e.compactVolume(ctx, old)
	if d := time.Since(start); d < compactSettle {
		t.Fatalf("压实只用了 %s，没有等够 %s", d.Round(time.Millisecond), compactSettle)
	}
	if v := volumesOf(t, n.e); len(v) != 2 {
		t.Fatalf("压实之后卷表里是 %+v：旧卷等着删，留下来的对象在一个新的卷里", v)
	}
	// 旧卷退场是控制循环的事：卷表里和磁盘上都不再有它。
	deadline := time.Now().Add(30 * time.Second)
	for n.e.vols.Has(old.ID) && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	for _, v := range volumesOf(t, n.e) {
		if v.ID == old.ID || n.e.vols.Has(old.ID) {
			t.Fatalf("半分钟之后旧卷还在：卷表里 %+v，本机还有它的文件=%v", volumesOf(t, n.e), n.e.vols.Has(old.ID))
		}
	}
	_, got := readObj(t, n.e, "trash", "keep.bin")
	same(t, "留下来的对象", got, keep)
}

// 别的节点刚建了卷、马上有写入要引用这个卷里的数据（合并分片）：本机手里缓存的卷表里还没有它。
// 这时要重新读一遍卷表再下结论，不能直接回「卷正在清理」。
func TestAPartInAVolumeAnotherNodeJustCreatedCanBeCompleted(t *testing.T) {
	n1 := startNode(t, "n1", "", 2)
	n2 := startNode(t, "n2", n1.addr, 2)
	waitCluster(t, n1, 2)
	objectShardReady(t, n1.e)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mkBucket(t, n1.e, "books")
	const size = 200 << 10

	// 本机先读过一份卷表：这时 n2 还没有建任何卷。
	if _, err := n1.e.fencedVolumes(ctx); err != nil {
		t.Fatal(err)
	}

	// n2 开始一次分片上传、传一片：这一片落在 n2 新建的卷里。
	id, err := n2.e.NewMultipartUpload(ctx, "books", "movie.bin", "video/x-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	data := pattern(size)
	if _, err := n2.e.PutPart(ctx, id, 1, bytes.NewReader(data), size, nil); err != nil {
		t.Fatal(err)
	}
	u, err := n1.e.Meta.GetUpload(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_, runs, err := n1.e.Meta.ListParts(ctx, u)
	if err != nil || len(runs) == 0 {
		t.Fatalf("读 n2 传的分片：数据段=%v，错误=%v", runs, err)
	}
	// 本机手里的卷表是 n2 建卷之前读的，而且按时间看还很新（还在缓存有效期内）：
	// 别的节点建卷的同一刻，本机刚好读完一遍。正常读到的一份里不会有 n2 新建的那个卷，这里手工摆出这个状态。
	n1.e.tabmu.Lock()
	if _, cached := n1.e.tab[runs[0].Vol]; cached {
		n1.e.tabmu.Unlock()
		t.Fatal("测试的前提不成立：本机缓存的卷表里已经有这个卷了")
	}
	n1.e.tabAt = time.Now()
	n1.e.tabmu.Unlock()

	// 在本机合并：合并出来的对象要引用那个卷里的数据段。
	if _, err := n1.e.CompleteMultipartUpload(ctx, id, []int{1}); err != nil {
		t.Fatalf("引用别的节点刚建的卷里的数据被拒了：%v", err)
	}
	_, got := readObj(t, n1.e, "books", "movie.bin")
	same(t, "合并出来的对象", got, data)
}
