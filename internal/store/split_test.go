package store

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/objmeta"
	"github.com/Lookfukc/arkos/internal/shard"
)

func objectShards(e *Engine) []model.Shard {
	list, err := e.loadShards(context.Background())
	if err != nil {
		return nil
	}
	var out []model.Shard
	for _, s := range list {
		if s.Kind == model.ShardObject {
			out = append(out, s)
		}
	}
	return out
}

// describeShards 把一张分区表写成一行的样子，断言失败时用。
func describeShards(list []model.Shard) string {
	var b strings.Builder
	for i, s := range list {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "%s [%x..%x] %d 字节", s.ID, s.Start, s.End, s.Bytes)
	}
	return b.String()
}

// 全部分出来的对象分区都转为可用、而且至少有 min 个，才算分完。
func waitShardsReady(t *testing.T, e *Engine, min int) []model.Shard {
	t.Helper()
	// 控制循环每 passEvery 秒转一圈，慢的机器上（开着竞态检测）切一段要好几圈，所以给到一分半
	deadline := time.Now().Add(90 * time.Second)
	var shards []model.Shard
	for time.Now().Before(deadline) {
		if shards = objectShards(e); len(shards) >= min && !slices.ContainsFunc(shards, func(s model.Shard) bool { return s.State != model.ShardReady }) {
			return shards
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, s := range shards {
		g := e.m.Group(shardID(s))
		t.Logf("分区 %s [%x .. %x) state=%s replicas=%v voters=%d objects=%d bytes=%d", s.ID, s.Start, s.End, s.State, s.Replicas, s.Voters, s.Objects, s.Bytes)
		if g != nil {
			t.Logf("  本机=%s 根分区主节点=%s 这个分区的主节点=%s churn=%d measured=%d", e.id, e.rootLeader(), g.Leader(), g.Churn(), e.measuredChurn(s.ID))
		}
	}
	t.Fatalf("30 秒内没有 %d 个对象分区全部转为可用：现在 %d 个", min, len(shards))
	return nil
}

// 分裂做到一半断了：左半的末尾已经改成切分点，右半没登记上。
// 控制循环自己发现这件事，把右半补登记上，之后和正常的分裂一样两半都转为可用；
// 落在右半那段范围里的桶照样能写能读，原来的对象也都还在。
func TestASplitInterruptedBeforeTheRightHalfWasRegisteredIsCompleted(t *testing.T) {
	a := startNode(t, "s1", "", 2)
	b := startNode(t, "s2", a.addr, 2)
	c := startNode(t, "s3", a.addr, 2)
	nodes := []*testNode{a, b, c}
	waitReady(t, a)
	waitCluster(t, a, 3)
	objectShardReady(t, a.e)
	waitShardCopies(t, a.e, 3)

	ctx := context.Background()
	const perBucket = 20
	var buckets []model.Bucket
	for i := range 4 {
		name := fmt.Sprintf("half-%d", i)
		if err := a.e.Meta.InsertBucket(ctx, Bucket{Name: name, CreatedAt: now()}); err != nil {
			t.Fatal(err)
		}
		b, err := a.e.Meta.GetBucket(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		buckets = append(buckets, b)
	}
	slices.SortFunc(buckets, func(x, y model.Bucket) int { return int(x.ID) - int(y.ID) })
	for i, b := range buckets {
		for n := range perBucket {
			putObj(t, nodes[(i+n)%len(nodes)].e, b.Name, fmt.Sprintf("k/%03d", n), pattern(4096), "text/plain")
		}
	}

	// 做到一半：只把左半的末尾改成第三个桶的开头，右半不登记。
	at := objmeta.UsageKey(buckets[2].ID)
	first := objectShards(a.e)[0]
	found, err := a.e.updateShard(ctx, shardID(first), func(x *model.Shard) { x.End = append([]byte(nil), at...) })
	if err != nil || !found {
		t.Fatalf("改左半的末尾没办成：found=%v err=%v", found, err)
	}

	shards := waitShardsReady(t, a.e, 2)
	if len(shards) != 2 {
		t.Fatalf("应当正好分成两半，现在是 %d 个分区", len(shards))
	}
	slices.SortFunc(shards, func(x, y model.Shard) int { return bytes.Compare(x.Start, y.Start) })
	left, right := shards[0], shards[1]
	if !bytes.Equal(left.End, at) || !bytes.Equal(right.Start, at) || len(right.End) != 0 {
		t.Fatalf("补登记之后的范围不对：左半 [%x..%x)，右半 [%x..%x)", left.Start, left.End, right.Start, right.End)
	}

	// 每个桶在每台节点上都能写、能读到刚写的；原来的对象也都读得到。
	for i, b := range buckets {
		for n, tn := range nodes {
			data := []byte(fmt.Sprintf("written after the split was completed: bucket %d node %d", i, n))
			putObj(t, tn.e, b.Name, "after", data, "text/plain")
			if _, got := readObj(t, a.e, b.Name, "after"); !bytes.Equal(got, data) {
				t.Fatalf("在 %s 写进 %s 的对象读出来不对", tn.id, b.Name)
			}
		}
		for n := range perBucket {
			readObj(t, c.e, b.Name, fmt.Sprintf("k/%03d", n))
		}
	}
}

// 分区长到线就自己分开：量大小 → 找切分点 → 左半切开 → 右半建组 → 转为可用，整条链路走一遍。
// 线在测试里降到 2 MiB，所以写几百个内联对象就该分。
func TestObjectShardSplitsWhenItGrowsPastTheLine(t *testing.T) {
	old := shardSplitAt
	shardSplitAt = 2 << 20
	t.Cleanup(func() { shardSplitAt = old })

	a := startNode(t, "s1", "", 2)
	b := startNode(t, "s2", a.addr, 2)
	c := startNode(t, "s3", a.addr, 2)
	nodes := []*testNode{a, b, c}
	waitReady(t, a)
	waitCluster(t, a, 3)
	objectShardReady(t, a.e)
	waitShardCopies(t, a.e, 3) // 等三台都进了第一个分区的名单再开始写，不然它分出来的每一段都只有一台

	ctx := context.Background()
	// 八个桶，每个桶 75 个 16 KiB 的对象（一共约 9.4 MiB，线在 2 MiB）。桶编号是随机的，八个桶在键的顺序上
	// 是散开的，从中间切开正好落在这里面某两个桶之间——一个桶不切开，所以要多准备几个桶。
	const buckets, perBucket, more = 8, 75, 24
	want := map[string]map[string][]byte{} // 桶 → 对象名 → 内容
	for i := range buckets {
		name := fmt.Sprintf("split-%d", i)
		if err := a.e.Meta.InsertBucket(ctx, Bucket{Name: name, CreatedAt: now()}); err != nil {
			t.Fatal(err)
		}
		want[name] = map[string][]byte{}
	}
	write := func(lo, hi int) {
		for n := lo; n < hi; n++ {
			bucket := fmt.Sprintf("split-%d", n%buckets)
			key := fmt.Sprintf("%c/%04d", 'a'+n%26, n)
			data := pattern(16 << 10)
			copy(data, []byte(fmt.Sprintf("object %d", n)))
			putObj(t, nodes[n%len(nodes)].e, bucket, key, data, "text/plain")
			want[bucket][key] = data
		}
	}
	check := func(when string) {
		t.Helper()
		for bucket, objects := range want {
			var all []string
			for k := range objects {
				all = append(all, k)
			}
			slices.Sort(all)
			for _, n := range nodes {
				list, err := n.e.Meta.ListObjects(ctx, bucket, "", "", "", "", 1000)
				if err != nil {
					t.Fatalf("%s：%s 列举 %s 失败：%v", when, n.id, bucket, err)
				}
				keys := make([]string, len(list.Objects))
				for i := range list.Objects {
					keys[i] = list.Objects[i].Key
				}
				slices.Sort(keys)
				if !slices.Equal(keys, all) {
					t.Fatalf("%s：%s 在桶 %s 里列出 %d 个对象，该有 %d 个", when, n.id, bucket, len(keys), len(all))
				}
				for key, data := range objects {
					if _, got := readObj(t, n.e, bucket, key); !bytes.Equal(got, data) {
						t.Fatalf("%s：%s 读 %s/%s，内容和写进去的不一样", when, n.id, bucket, key)
					}
				}
			}
		}
	}

	write(0, buckets*perBucket)
	shards := waitShardsReady(t, a.e, 2)
	if len(shards) < 2 {
		t.Fatalf("写了 %d 个对象（约 %d MiB）之后还是 %d 个对象分区，没有分裂", buckets*perBucket, buckets*perBucket*16>>10, len(shards))
	}
	// 范围要首尾相接：每一段的末尾是下一段的开头，最后一段到头。
	if len(shards[len(shards)-1].End) != 0 {
		t.Fatalf("分出来的范围两头不对：%x .. %x", shards[0].Start, shards[len(shards)-1].End)
	}
	for i := 1; i < len(shards); i++ {
		if !bytes.Equal(shards[i-1].End, shards[i].Start) {
			t.Fatalf("分区 %s 的末尾 %x 和分区 %s 的开头 %x 接不上", shards[i-1].ID, shards[i-1].End, shards[i].ID, shards[i].Start)
		}
	}
	var sizes []int64
	per := map[string]int{} // 每个分区里有几个桶
	for _, s := range shards {
		sizes = append(sizes, s.Bytes)
		if len(s.Replicas) != 3 {
			t.Fatalf("分区 %s 只有 %d 份：%v", s.ID, len(s.Replicas), s.Replicas)
		}
		per[s.ID] = 0
	}
	for i := range buckets {
		b, err := a.e.Meta.GetBucket(ctx, fmt.Sprintf("split-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		s, ok := shardOf(shards, objmeta.UsageKey(b.ID))
		if !ok {
			t.Fatalf("桶 split-%d（编号 %d）没有分区管", i, b.ID)
		}
		per[s.ID]++
	}
	for _, s := range shards {
		if per[s.ID] == 0 {
			t.Fatalf("分区 %s 里一个桶都没有：%v", s.ID, per)
		}
	}
	t.Logf("分成了 %d 个分区，各 %v 字节，每段里的桶数 %v", len(shards), sizes, per)
	// 刚分裂出来的两半在表里的数字是旧的（左半是整个分区的、右半是 0），本机切开之后各量一遍：
	// 等它们都有了自己的大小。
	deadline := time.Now().Add(90 * time.Second)
	for {
		shards = objectShards(a.e)
		stale := 0
		for _, s := range shards {
			if s.Bytes == 0 {
				stale++
			}
		}
		if stale == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("分裂 90 秒之后还有 %d 个分区在表里显示 0 字节：%v", stale, describeShards(shards))
		}
		time.Sleep(200 * time.Millisecond)
	}
	check("分裂之后")

	// 分开之后再写的会落到两边
	write(buckets*perBucket, buckets*perBucket+more)
	check("分开之后又写了 " + fmt.Sprint(more) + " 个")

	// 整群停了再起来：分出来的每一段都还在，数据都读得回来
	for _, n := range nodes {
		n.close()
		n.restart(t, 2)
	}
	waitReady(t, a)
	waitCluster(t, a, 3)
	objectShardReady(t, a.e)
	after := waitShardsReady(t, a.e, 2)
	for _, s := range shards {
		if !slices.ContainsFunc(after, func(x model.Shard) bool { return x.ID == s.ID && bytes.Equal(x.Start, s.Start) }) {
			t.Fatalf("重启前有的分区 %s（从 %x 起）重启后不见了：重启前 %s；重启后 %s", s.ID, s.Start, describeShards(shards), describeShards(after))
		}
	}
	// 重启之后新一轮量大小看到哪一段过线了，会接着切；切之前已有的那几段必须都还在。
	if len(after) > len(shards) {
		t.Logf("重启之后又分出了 %d 段：重启前 %s；重启后 %s", len(after)-len(shards), describeShards(shards), describeShards(after))
	}
	shards = after
	// 整群刚起来的那几秒根分区常常还在选主（三台差不多同时起来，往往要选两次），那时的请求会得到
	// 「现在没有主节点」。等每一台都能列举了再核对。
	deadline = time.Now().Add(90 * time.Second)
	for {
		var firstErr error
		for _, n := range nodes {
			if _, err := n.e.Meta.ListObjects(ctx, "split-0", "", "", "", "", 10); err != nil {
				firstErr = err
				break
			}
		}
		if firstErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("整群重启 90 秒之后还有节点列不出来：%v", firstErr)
		}
		time.Sleep(200 * time.Millisecond)
	}
	check("整群重启之后")

	// 分到一半赶上重启的那些，等它们都转为可用、都有了自己的大小；再让每个分区的主节点量一遍，
	// 还过线的会接着分。都分完之后，各分区在表里的大小加起来应该就是写进去的全部。
	for round := 0; ; round++ {
		for _, s := range objectShards(a.e) {
			for _, n := range nodes {
				if g := n.e.m.Group(shardID(s)); g != nil && g.Leader() == n.e.id {
					n.e.measureAndSplit(ctx, s, true)
				}
			}
		}
		deadline = time.Now().Add(120 * time.Second)
		for {
			shards = objectShards(a.e)
			busy, big := 0, false
			for _, s := range shards {
				if s.State != model.ShardReady || s.Bytes == 0 {
					busy++
				}
				if s.Bytes >= shardSplitAt {
					big = true
				}
			}
			if busy == 0 {
				if !big || round >= 8 {
					goto done
				}
				break
			}
			if time.Now().After(deadline) {
				for _, s := range shards {
					if s.State == model.ShardReady && s.Bytes != 0 {
						continue
					}
					for _, n := range nodes {
						g := n.e.m.Group(shardID(s))
						if g == nil {
							t.Logf("DIAG shard %s on %s: no group", s.ID, n.id)
							continue
						}
						r := g.Range()
						b, k, err := n.e.m.Engine().Size(r)
						t.Logf("DIAG shard %s on %s: leader=%v same=%v fresh=%v measured=%v local=[%x..%x] size=%d keys=%d err=%v",
							s.ID, n.id, g.Leader() == n.e.id, sameRange(r, s), n.e.isFresh(s.ID), n.e.wasMeasured(s.ID), r.Start, r.End, b, k, err)
					}
				}
				t.Fatalf("整群重启 120 秒之后还有 %d 个分区没转为可用、或者没量出大小：%v", busy, describeShards(shards))
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
done:
	var sum int64
	for _, s := range shards {
		if s.Objects == 0 || s.State != model.ShardReady {
			t.Fatalf("分区 %s 在表里没有大小：%v", s.ID, s)
		}
		sum += s.Bytes
	}
	if want := int64((buckets*perBucket + more) * 16 << 10); sum < want*9/10 || sum > want*11/10 {
		t.Fatalf("各分区在表里的大小加起来是 %d 字节，写进去的约 %d 字节", sum, want)
	}
}

// 最大的那个桶排在最后：过了中线之后再也没有别的桶了，切分点是它的开头（在它前面切）。
// 2026-12-20 在容器里压测时撞到过：混合读写的那个桶比其它八个加起来还大、又正好排在最后，整个分区就一直不分。
func TestSplitPointCutsBeforeABucketThatIsLastAndTooBig(t *testing.T) {
	a := startNode(t, "s1", "", 2)
	waitReady(t, a)
	objectShardReady(t, a.e)
	ctx := context.Background()

	const small = 8
	names := make([]string, 0, small+1)
	for i := 0; i <= small; i++ {
		name := fmt.Sprintf("sp-%d", i)
		if err := a.e.Meta.InsertBucket(ctx, Bucket{Name: name, CreatedAt: now()}); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	// 桶编号是随机的：找出排在最后的那个桶
	var last string
	var lastKey []byte
	for _, n := range names {
		b, err := a.e.Meta.GetBucket(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		if key := objmeta.UsageKey(b.ID); last == "" || bytes.Compare(key, lastKey) > 0 {
			last, lastKey = n, key
		}
	}
	for _, n := range names {
		count := 2
		if n == last {
			count = 60 // 比其它八个桶加起来还多
		}
		for j := 0; j < count; j++ {
			putObj(t, a.e, n, fmt.Sprintf("o/%03d", j), pattern(16<<10), "text/plain")
		}
	}

	g := a.e.m.Group(shardID(objectShards(a.e)[0]))
	total, _, err := a.e.m.Engine().Size(g.Range())
	if err != nil {
		t.Fatal(err)
	}
	var at []byte
	err = a.e.m.ReadLocal(g.ID(), func(r *shard.Reader) error {
		at, err = objmeta.SplitPoint(r, total/2)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(at, lastKey) {
		t.Fatalf("切分点是 %x，应该是排在最后的那个桶 %s 的开头 %x", at, last, lastKey)
	}
}
