package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
)

// objectShardReady 等到管这个桶的对象分区分出来了。集群刚建起来的时候第一个对象分区要一两秒才建好。
func objectShardReady(t *testing.T, e *Engine) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if list, err := e.loadShards(context.Background()); err == nil && len(list) > 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("半分钟内没有建出第一个对象分区")
}

// waitShardCopies 等到对象分区的名单里至少有 want 个节点（后台补副本要几轮）。
func waitShardCopies(t *testing.T, e *Engine, want int) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if list, err := e.loadShards(context.Background()); err == nil {
			for _, s := range list {
				if s.Kind == "object" && len(s.Replicas) >= want && s.Voters >= want {
					return
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("一分钟内没有把对象分区补到 %d 个节点上", want)
}

// waitRootVoters 等到根分区上有投票权的节点达到 want 个。新加进来的节点先是没投票权的，追上了才提上去；
// 主节点在提成之前就没了，剩下的节点凑不出能选举的那一组，之后谁当主节点都不行。
func waitRootVoters(t *testing.T, e *Engine, want int) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if g := e.m.Group(shard.Root); g != nil {
			n := 0
			for _, p := range g.Peers() {
				if p.Voter {
					n++
				}
			}
			if n >= want {
				return
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("一分半内根分区上没有 %d 个有投票权的节点", want)
}

// 这一组测试直接开真的引擎（真的 Raft、真的 Pebble、真的卷文件），在一个进程里起一个或三个节点，
// 走一遍建桶、上传、下载、删除、分片上传，再看跨节点的读写和节点下线之后还能不能读。

type testNode struct {
	id    string
	addr  string
	dir   string
	e     *Engine
	stop  context.CancelFunc
	done  <-chan struct{}
	stale bool
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("找一个空端口: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func openTest(t *testing.T, id, addr, dir string, join string, replicas int) (*Engine, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	return openTestWith(t, id, addr, dir, join, replicas, nil)
}

// openTestWith 同 openTest，另外可以带上「第一次启动时一起建群的初始成员」。
func openTestWith(t *testing.T, id, addr, dir string, join string, replicas int, peers []Peer) (*Engine, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	return openTestOpts(t, id, addr, dir, join, replicas, peers, nil)
}

// openTestOpts 同 openTestWith，另外可以用 tune 改打开参数（磁盘剩余空间下限、查盘容量的函数这些）。
func openTestOpts(t *testing.T, id, addr, dir string, join string, replicas int, peers []Peer, tune func(*Options)) (*Engine, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	// 设了 ARKOS_TEST_LOG 就把引擎的日志打到标准错误（排问题时用）。
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if os.Getenv("ARKOS_TEST_LOG") != "" {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	opts := Options{NodeID: id, Listen: addr, Advertise: addr, Secret: "test-secret", Join: join, Peers: peers, Replicas: replicas, Version: "test"}
	if tune != nil {
		tune(&opts)
	}
	e, err := Open(dir, opts, log)
	if err != nil {
		t.Fatalf("打开引擎 %s: %v", id, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Run(ctx)
	}()
	return e, cancel, done
}

// startNode 起一个节点；join 是要加入的集群里任意一个节点的内部地址，空表示自己建群。
func startNode(t *testing.T, id, join string, replicas int) *testNode {
	t.Helper()
	return startNodeOpts(t, id, join, replicas, nil)
}

// startNodeOpts 同 startNode，另外可以用 tune 改打开参数。
func startNodeOpts(t *testing.T, id, join string, replicas int, tune func(*Options)) *testNode {
	t.Helper()
	n := &testNode{id: id, addr: freeAddr(t), dir: t.TempDir()}
	n.e, n.stop, n.done = openTestOpts(t, id, n.addr, n.dir, join, replicas, nil, tune)
	t.Cleanup(n.close)
	return n
}

// blankNode 只占好地址和数据目录，引擎先不开（要和别的节点约好初始成员再开）。
func blankNode(t *testing.T, id string) *testNode {
	t.Helper()
	n := &testNode{id: id, addr: freeAddr(t), dir: t.TempDir(), stale: true}
	t.Cleanup(n.close)
	return n
}

// startFixed 按「和 peers 一起建群」把一个还没开的节点开起来。
func startFixed(t *testing.T, n *testNode, peers []Peer, replicas int) {
	t.Helper()
	n.e, n.stop, n.done = openTestWith(t, n.id, n.addr, n.dir, "", replicas, peers)
	n.stale = false
}

// close 把这个节点彻底停掉；已经停过就什么都不做。
func (n *testNode) close() {
	if n.stale {
		return
	}
	n.stale = true
	n.stop()
	<-n.done
	_ = n.e.Close()
}

// restart 在同一个数据目录、同一个地址上把节点再拉起来。
func (n *testNode) restart(t *testing.T, replicas int) {
	t.Helper()
	n.close()
	n.e, n.stop, n.done = openTest(t, n.id, n.addr, n.dir, "", replicas)
	n.stale = false
}

// waitReady 等到根分区能读、能写为止。
func waitReady(t *testing.T, n *testNode) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := n.e.Meta.SetSetting(ctx, "probe."+n.id, time.Now().Format(time.RFC3339Nano))
		cancel()
		if err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("节点 %s 一分钟内没有就绪", n.id)
}

// waitCluster 等到名册里在线的节点数达到 want。
func waitCluster(t *testing.T, n *testNode, want int) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		nodes, err := n.e.Meta.ListNodes(ctx)
		cancel()
		if err == nil {
			on := 0
			for _, x := range nodes {
				if x.Status == "online" {
					on++
				}
			}
			if on >= want {
				return
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("名册里的在线节点一分钟内没有到 %d 个", want)
}

// pattern 造一段确定性的、看不出规律的测试数据（不会重复，也不会被压缩）。
func pattern(n int) []byte {
	r := rand.New(rand.NewPCG(7, 42))
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(r.Uint64())
	}
	return out
}

func putObj(t *testing.T, e *Engine, bucket, key string, data []byte, contentType string) Object {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// 写的时候正好赶上这个分区在分裂，会回「这个键已经归别的分区管了」；和真正的客户端一样等一下再写。
	var o Object
	var err error
	for o, err = e.PutObject(ctx, bucket, key, bytes.NewReader(data), int64(len(data)), Object{ContentType: contentType}, nil); errors.Is(err, ErrMoved) && ctx.Err() == nil; {
		time.Sleep(100 * time.Millisecond)
		o, err = e.PutObject(ctx, bucket, key, bytes.NewReader(data), int64(len(data)), Object{ContentType: contentType}, nil)
	}
	if err != nil {
		t.Fatalf("写 %s/%s（%d 字节）: %v", bucket, key, len(data), err)
	}
	if o.Size != int64(len(data)) {
		t.Fatalf("写 %s/%s：登记的长度是 %d，实际 %d", bucket, key, o.Size, len(data))
	}
	return o
}

func readObj(t *testing.T, e *Engine, bucket, key string) (Object, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// 和写一样：赶上分区在分裂就等一下再读。
	var o Object
	var d io.ReadCloser
	var err error
	for o, d, err = e.GetObject(ctx, bucket, key); errors.Is(err, ErrMoved) && ctx.Err() == nil; {
		time.Sleep(100 * time.Millisecond)
		o, d, err = e.GetObject(ctx, bucket, key)
	}
	if err != nil {
		t.Fatalf("读 %s/%s: %v", bucket, key, err)
	}
	b, err := io.ReadAll(d)
	_ = d.Close()
	if err != nil {
		t.Fatalf("读 %s/%s 的数据: %v", bucket, key, err)
	}
	if o.Size != int64(len(b)) {
		t.Fatalf("读 %s/%s：登记 %d 字节，读出来 %d 字节", bucket, key, o.Size, len(b))
	}
	return o, b
}

func same(t *testing.T, what string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("%s：读回来不一样（读到 %d 字节，应该是 %d 字节）", what, len(got), len(want))
	}
}

func mustNoKey(t *testing.T, e *Engine, bucket, key string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, d, err := e.GetObject(ctx, bucket, key)
	if d != nil {
		_ = d.Close()
	}
	if !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("读 %s/%s：应该已经不存在了，得到 %v", bucket, key, err)
	}
}

func TestSingleNodeObjects(t *testing.T) {
	n := startNode(t, "n1", "", 1)
	e := n.e
	waitReady(t, n)
	ctx := context.Background()

	b, err := e.Meta.GetBucket(ctx, "one")
	if !errors.Is(err, ErrNoSuchBucket) || b.Name != "" {
		t.Fatalf("还没有的桶应该报不存在，得到 %+v %v", b, err)
	}
	if err := e.Meta.InsertBucket(ctx, Bucket{Name: "one", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶: %v", err)
	}
	if err := e.Meta.InsertBucket(ctx, Bucket{Name: "one", CreatedAt: time.Now()}); !errors.Is(err, ErrBucketAlreadyOwned) {
		t.Fatalf("重复建桶应该报已存在，得到 %v", err)
	}
	if b, err = e.Meta.GetBucket(ctx, "one"); err != nil || b.Name != "one" {
		t.Fatalf("读桶: %+v %v", b, err)
	}

	// 内联的小对象
	small := pattern(1000)
	o := putObj(t, e, "one", "dir/small.txt", small, "text/plain")
	if o.ETag == "" {
		t.Fatal("小对象没有记 ETag")
	}
	_, got := readObj(t, e, "one", "dir/small.txt")
	same(t, "小对象", got, small)

	// 进卷的大对象：两块多一点
	big := pattern(9<<20 + 123)
	putObj(t, e, "one", "big.bin", big, "application/octet-stream")
	_, got = readObj(t, e, "one", "big.bin")
	same(t, "大对象", got, big)

	// 范围读：从第二块里取一段
	gctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	_, d, err := e.GetObject(gctx, "one", "big.bin")
	if err != nil {
		t.Fatalf("打开大对象: %v", err)
	}
	if _, err := d.Seek(5<<20, io.SeekStart); err != nil {
		t.Fatalf("跳到 5 MiB: %v", err)
	}
	seg := make([]byte, 1<<20+7)
	if _, err := io.ReadFull(d, seg); err != nil {
		t.Fatalf("范围读: %v", err)
	}
	_ = d.Close()
	cancel()
	same(t, "范围读", seg, big[5<<20:6<<20+7])

	// 覆盖写入：同名只留新的
	putObj(t, e, "one", "dir/small.txt", big, "text/plain")
	_, got = readObj(t, e, "one", "dir/small.txt")
	same(t, "覆盖之后", got, big)

	// 列举
	res, err := e.Meta.ListObjects(ctx, "one", "", "/", "", "", 100)
	if err != nil {
		t.Fatalf("列举: %v", err)
	}
	names := map[string]int{}
	for _, x := range res.Objects {
		names[x.Key]++
	}
	for _, x := range res.Prefixes {
		names[x]++
	}
	if names["big.bin"] != 1 || names["dir/"] != 1 || len(res.Objects)+len(res.Prefixes) != 2 {
		t.Fatalf("列举结果不对: %+v / %+v", res.Objects, res.Prefixes)
	}

	// 复制（真的复制一份）
	if _, err := e.CopyObject(ctx, "one", "big.bin", "one", "copy.bin", nil); err != nil {
		t.Fatalf("复制: %v", err)
	}
	if err := e.DeleteObject(ctx, "one", "big.bin"); err != nil {
		t.Fatalf("删除: %v", err)
	}
	mustNoKey(t, e, "one", "big.bin")
	_, got = readObj(t, e, "one", "copy.bin")
	same(t, "源删了之后的副本", got, big)

	// 分片上传：三片，前两片都超过一片最少的大小（5 MiB），最后一片小
	up, err := e.NewMultipartUpload(ctx, "one", "multi.bin", "application/octet-stream", nil)
	if err != nil {
		t.Fatalf("发起分片上传: %v", err)
	}
	p1, p2, p3 := pattern(5<<20+1), pattern(MaxBlockSize+11), pattern(1<<20)
	for i, p := range [][]byte{p1, p2, p3} {
		if _, err := e.PutPart(ctx, up, i+1, bytes.NewReader(p), int64(len(p)), nil); err != nil {
			t.Fatalf("传第 %d 片: %v", i+1, err)
		}
	}
	parts, err := e.ListParts(ctx, up)
	if err != nil || len(parts) != 3 {
		t.Fatalf("列分片: %d 个 %v", len(parts), err)
	}
	if _, err := e.CompleteMultipartUpload(ctx, up, []int{1, 2, 3}); err != nil {
		t.Fatalf("合并分片: %v", err)
	}
	want := append(append(append([]byte{}, p1...), p2...), p3...)
	_, got = readObj(t, e, "one", "multi.bin")
	same(t, "分片上传的对象", got, want)

	// 批量删除
	deleted, err := e.DeleteObjects(ctx, "one", []string{"copy.bin", "multi.bin", "not-there"})
	if err != nil || deleted != 2 {
		t.Fatalf("批量删除: %d 个 %v", deleted, err)
	}
	mustNoKey(t, e, "one", "copy.bin")
	mustNoKey(t, e, "one", "multi.bin")

	// 桶不空不能删；强删之后桶没了
	if err := e.Meta.DeleteBucket(ctx, "one"); !errors.Is(err, ErrBucketNotEmpty) {
		t.Fatalf("桶不空应该删不掉，得到 %v", err)
	}
	if err := e.DeleteBucketForce(ctx, "one"); err != nil {
		t.Fatalf("强删桶: %v", err)
	}
	if _, err := e.Meta.GetBucket(ctx, "one"); !errors.Is(err, ErrNoSuchBucket) {
		t.Fatalf("删掉的桶应该读不到，得到 %v", err)
	}

	// 重启之后数据还在
	if err := e.Meta.InsertBucket(ctx, Bucket{Name: "two", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶 b2: %v", err)
	}
	putObj(t, e, "two", "keep.txt", small, "text/plain")
	n.restart(t, 1)
	waitReady(t, n)
	putObj(t, n.e, "two", "after.txt", big, "text/plain")
	_, got = readObj(t, n.e, "two", "keep.txt")
	same(t, "重启之后的小对象", got, small)
	_, got = readObj(t, n.e, "two", "after.txt")
	same(t, "重启之后写的大对象", got, big)
}

func TestClusterThreeNodes(t *testing.T) {
	if testing.Short() {
		t.Skip("短模式不起三节点")
	}
	n1 := startNode(t, "n1", "", 2)
	waitReady(t, n1)
	n2 := startNode(t, "n2", n1.addr, 2)
	n3 := startNode(t, "n3", n1.addr, 2)
	waitReady(t, n2)
	waitReady(t, n3)
	waitCluster(t, n1, 3)
	ctx := context.Background()

	if err := n1.e.Meta.InsertBucket(ctx, Bucket{Name: "shared", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("在 n1 上建桶: %v", err)
	}
	small := pattern(2048)
	big := pattern(12<<20 + 5)
	putObj(t, n2.e, "shared", "via-n2-small", small, "text/plain")
	putObj(t, n2.e, "shared", "via-n2-big", big, "application/octet-stream")
	putObj(t, n3.e, "shared", "via-n3", small, "text/plain")

	// 每个节点上读到的都一样（读的时候先对齐，所以不用等）
	for _, n := range []*testNode{n1, n2, n3} {
		_, got := readObj(t, n.e, "shared", "via-n2-small")
		same(t, n.id+" 上读到的小对象", got, small)
		_, got = readObj(t, n.e, "shared", "via-n2-big")
		same(t, n.id+" 上读到的大对象", got, big)
		_, got = readObj(t, n.e, "shared", "via-n3")
		same(t, n.id+" 上读到 n3 写的对象", got, small)
	}

	// 目标副本数是 2，但元数据分区在三台上各留一份：两份凑不出容错，见 shardCopies。等名单补满，
	// 也等三台都拿到投票权（新来的是追上了才提成有投票权的）；不然停掉 n1 就凑不出能选举的那一组。
	waitShardCopies(t, n2.e, 3)
	waitRootVoters(t, n2.e, 3)

	// 停掉 n1：第一个分区起初就在它上面。另外两个节点照样读得到、写得进
	n1.close()
	putObj(t, n2.e, "shared", "after-n1-down", big, "application/octet-stream")
	for _, n := range []*testNode{n2, n3} {
		_, got := readObj(t, n.e, "shared", "after-n1-down")
		same(t, "n1 停了之后 "+n.id+" 上读到的新对象", got, big)
		_, got = readObj(t, n.e, "shared", "via-n2-small")
		same(t, "n1 停了之后 "+n.id+" 上读到之前写的对象", got, small)
		_, got = readObj(t, n.e, "shared", "via-n2-big")
		same(t, "n1 停了之后 "+n.id+" 上读到之前写的大对象", got, big)
	}

	// n1 回来：它自己又能读能写，停掉的那段时间里写的也看得到
	n1.restart(t, 2)
	waitReady(t, n1)
	putObj(t, n1.e, "shared", "n1-back", small, "text/plain")
	_, got := readObj(t, n3.e, "shared", "n1-back")
	same(t, "n1 回来之后写的对象", got, small)
	_, got = readObj(t, n1.e, "shared", "after-n1-down")
	same(t, "n1 回来之后读到它停着时写的对象", got, big)
}

func TestDataDirLayout(t *testing.T) {
	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	ctx := context.Background()
	if err := n.e.Meta.InsertBucket(ctx, Bucket{Name: "one", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶: %v", err)
	}
	putObj(t, n.e, "one", "big.bin", pattern(9<<20), "application/octet-stream")
	n.close()
	for _, name := range []string{"arkos.v2", "engine", "raft.db", "shards", "vols"} {
		if _, err := os.Stat(filepath.Join(n.dir, name)); err != nil {
			t.Fatalf("数据目录里应该有 %s: %v", name, err)
		}
	}
	if err := n.e.Retire(); err != nil {
		t.Fatalf("清空被移出节点的数据目录: %v", err)
	}
	for _, name := range []string{"removed"} {
		if _, err := os.Stat(filepath.Join(n.dir, name)); err != nil {
			t.Fatalf("清空之后应该有 %s: %v", name, err)
		}
	}
	for _, name := range []string{"engine", "raft.db", "shards", "vols"} {
		if _, err := os.Stat(filepath.Join(n.dir, name)); !os.IsNotExist(err) {
			t.Fatalf("清空之后不应该再有 %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(n.dir, "arkos.v2")); err != nil {
		t.Fatalf("清空之后目录标记应该还在: %v", err)
	}
	// 标记在了，再在这个目录上启动就会被拒绝
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := Open(n.dir, Options{NodeID: "n1", Listen: freeAddr(t), Advertise: "127.0.0.1:1", Secret: "s"}, log); err == nil {
		t.Fatal("被移出过的数据目录不应该还能启动")
	}
}

// 名单里写着的副本，手上是换出去之前留下的那一份（完好的，只是短了一截）。以前谁也发现不了，
// 集群概况还说一切正常；现在每个副本每一轮和主副本比条数，短了就让主副本补推，并且随心跳报上去。
func TestShortReplicaCopyIsCaughtUpByTheControlLoop(t *testing.T) {
	ctx := context.Background()
	a := startNode(t, "n1", "", 2)
	waitReady(t, a)
	b := startNode(t, "n2", a.addr, 2)
	waitCluster(t, a, 2)
	objectShardReady(t, a.e)
	if err := a.e.Meta.InsertBucket(ctx, Bucket{Name: "stale", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶: %v", err)
	}
	putObj(t, a.e, "stale", "one.bin", pattern(200<<10), "")
	vols, err := localRoot(a.e, root.ListVolumes)
	if err != nil || len(vols) != 1 {
		t.Fatalf("这时候该正好有一个卷：%d 个，err=%v", len(vols), err)
	}
	vol := vols[0].ID

	// 等副本把第一条收下来。
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if gap, err := b.e.vols.Gap(ctx, a.addr, vol); err == nil && gap == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if gap, err := b.e.vols.Gap(ctx, a.addr, vol); err != nil || gap != 0 {
		t.Fatalf("n2 该已经收到第一条：差 %d 条，err=%v", gap, err)
	}

	// 主副本不再推给它（给这个副本补推没做成之后就是这样）：下一条 n2 收不到。
	a.e.vols.MarkBad(vol, b.addr)
	putObj(t, a.e, "stale", "two.bin", pattern(200<<10), "")
	lagStart := time.Now()
	if gap, err := b.e.vols.Gap(ctx, a.addr, vol); err != nil || gap != 1 {
		t.Fatalf("n2 这一份该比主副本少一条：差 %d 条，err=%v", gap, err)
	}

	// 短了一小会儿（见 askWait）就让主副本把缺的那条推过来。要连续短 tailWait 才随心跳报「落后」
	// （见 TestLaggingIsReportedOnlyWhenItLasts）：补齐花的时间不到这个数，名册里就不该看到它被报出来。
	seen, seenAfter := false, time.Duration(0)
	deadline = time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if nodes, err := a.e.Meta.ListNodes(ctx); err == nil {
			for _, n := range nodes {
				if n.ID == b.id && n.Behind > 0 && !seen {
					seen, seenAfter = true, time.Since(lagStart)
				}
			}
		}
		if gap, err := b.e.vols.Gap(ctx, a.addr, vol); err == nil && gap == 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if gap, err := b.e.vols.Gap(ctx, a.addr, vol); err != nil || gap != 0 {
		t.Fatalf("主副本该把缺的那一条推过来：还差 %d 条，err=%v", gap, err)
	}
	if seen && seenAfter < tailWait-time.Second {
		t.Fatalf("只短了 %s 就补齐的卷不该被报成落后（behind 大于 0）", seenAfter.Round(time.Second))
	}
	if gap, err := b.e.vols.Gap(ctx, a.addr, vol); err != nil || gap != 0 {
		t.Fatalf("主副本该把缺的那一条推过来：还差 %d 条，err=%v", gap, err)
	}
	pa, _ := a.e.vols.Get(vol)
	pb, _ := b.e.vols.Get(vol)
	if la, lb := pa.Length(), pb.Length(); la != lb {
		t.Fatalf("两份该一样长：主副本 %d 字节，n2 %d 字节", la, lb)
	}

	// 补齐之后不再报。
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if h, err := a.e.Meta.ClusterHealth(ctx); err == nil && h.VolumesBehind == 0 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	h, _ := a.e.Meta.ClusterHealth(ctx)
	t.Fatalf("补齐之后集群概况里不该还有落后的卷：%+v", h)
}

// 短了的卷要连续短 tailWait 才随心跳报上去（见 lagging）；补齐了就不报。
func TestLaggingIsReportedOnlyWhenItLasts(t *testing.T) {
	ctx := context.Background()
	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	behind := func() int {
		nodes, err := n.e.Meta.ListNodes(ctx)
		if err != nil {
			return -1
		}
		for _, node := range nodes {
			if node.ID == n.id {
				return node.Behind
			}
		}
		return -1
	}
	// 刚短的先不报。
	n.e.noteLag("vol-ghost", 3)
	if n.e.lagging() != 0 {
		t.Fatalf("刚短的卷不该算落后：%d 个", n.e.lagging())
	}
	// 把「短了」的时间往回拨：下一拍心跳就该把它报上去。
	n.e.lmu.Lock()
	n.e.lag["vol-ghost"] = time.Now().Add(-tailWait - time.Second)
	n.e.lmu.Unlock()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && behind() != 1 {
		time.Sleep(200 * time.Millisecond)
	}
	if behind() != 1 {
		t.Fatalf("短满 %s 的卷该随心跳报上去：名册里是 %d", tailWait, behind())
	}
	// 补齐了就不报。
	n.e.noteLag("vol-ghost", 0)
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if behind() == 0 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("补齐之后不该再报：名册里是 %d", behind())
}

// 控制台「分区」「卷」两个页签读的就是这两张表：根分区排最前，每一条带着本机看到的主节点和自己的进度。
func TestShardAndVolumeTables(t *testing.T) {
	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	ctx := context.Background()
	if err := n.e.Meta.InsertBucket(ctx, Bucket{Name: "tabs", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶: %v", err)
	}
	putObj(t, n.e, "tabs", "big.bin", pattern(200<<10), "application/octet-stream")

	shards, err := n.e.Meta.ShardTable(ctx)
	if err != nil || len(shards) != 2 {
		t.Fatalf("分区表应该有根分区和一个对象分区：(%d) %v", len(shards), err)
	}
	root, obj := shards[0], shards[1]
	if root.ID != "root" || root.Kind != "root" || !root.Here || root.Leader != "n1" ||
		len(root.Replicas) != 1 || root.Voters != 1 || root.Applied == 0 || root.Last < root.Applied {
		t.Fatalf("根分区那一行不对：%+v", root)
	}
	if obj.Kind != "object" || !obj.Here || obj.Leader != "n1" || len(obj.Replicas) != 1 || obj.Voters != 1 {
		t.Fatalf("对象分区那一行不对：%+v", obj)
	}

	vols, err := n.e.Meta.VolumeTable(ctx)
	if err != nil || len(vols) != 1 {
		t.Fatalf("卷表应该有一个卷：(%d) %v", len(vols), err)
	}
	if v := vols[0]; !v.Here || v.Length <= 64<<10 || v.Primary != "n1" || v.State != "open" || len(v.Replicas) != 1 {
		t.Fatalf("卷那一行不对：%+v", v)
	}
}
