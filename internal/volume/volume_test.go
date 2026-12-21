package volume

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
)

// sameLength 等到两个节点上这个卷的记录一样长，或者超时。
func sameLength(t *testing.T, a, b *peer, vol string) bool {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		pa, oka := a.s.StatsOf(vol)
		pb, okb := b.s.StatsOf(vol)
		if oka && okb && pa.Total == pb.Total && pa.Total > 0 {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	pa, oka := a.s.StatsOf(vol)
	pb, okb := b.s.StatsOf(vol)
	t.Fatalf("两个节点上的卷到超时都没一样长：a=%+v ok=%v，b=%+v ok=%v", pa, oka, pb, okb)
	return false
}

type peer struct {
	s    *Store
	srv  *httptest.Server
	addr string
	once sync.Once
}

// mount 起一个节点：数据目录是 dir，卷的接口挂在一个测试用的 HTTP 服务上。
func mount(t *testing.T, dir, name string, bad func(vol, addr string)) *peer {
	t.Helper()
	return mountWrapped(t, dir, name, bad, nil)
}

// mountWrapped 和 mount 一样，只是卷的接口外面再包一层 wrap（数一数收到了几个请求）。
func mountWrapped(t *testing.T, dir, name string, bad func(vol, addr string), wrap func(http.Handler) http.Handler) *peer {
	t.Helper()
	var out io.Writer = io.Discard
	if os.Getenv("ARKOS_TEST_LOG") != "" {
		out = os.Stderr
	}
	s, err := Open(dir, name, slog.New(slog.NewTextHandler(out, nil)), nil, bad)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.Register(func(pattern string, fn http.HandlerFunc) { mux.HandleFunc(pattern, fn) })
	var h http.Handler = mux
	if wrap != nil {
		h = wrap(mux)
	}
	srv := httptest.NewServer(h)
	p := &peer{s: s, srv: srv, addr: srv.Listener.Addr().String()}
	s.SetSelf(p.addr)
	t.Cleanup(p.shutdown)
	return p
}

func (p *peer) shutdown() {
	p.once.Do(func() {
		p.srv.Close()
		_ = p.s.Close()
	})
}

func pair(t *testing.T, bad func(vol, addr string)) (a, b *peer, vol string) {
	t.Helper()
	a = mount(t, t.TempDir(), "a", bad)
	b = mount(t, t.TempDir(), "b", nil)
	vol = NewID("a")
	if err := a.s.Create(vol); err != nil {
		t.Fatal(err)
	}
	return a, b, vol
}

func mustRead(t *testing.T, p *peer, run model.Run, want []byte, others ...string) {
	t.Helper()
	got, err := p.s.Read(context.Background(), run, others)
	if err != nil {
		t.Fatalf("读 %s 里的 %v 没读出来：%v", p.s.node, run, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("读 %s 里的 %v 读回来不对：长度 %d，应当是 %d", p.s.node, run, len(got), len(want))
	}
}

func TestAppendReplicatesAndReadsBack(t *testing.T) {
	ctx := context.Background()
	a, b, vol := pair(t, nil)
	data := bytes.Repeat([]byte("arkos!"), 1000)
	run, failed, err := a.s.Append(ctx, vol, []string{b.addr}, data)
	if err != nil {
		t.Fatal(err)
	}
	if len(failed) != 0 {
		t.Fatalf("两个副本都该写进去，没写成的：%v", failed)
	}
	if run.Vol != vol || run.Len != int64(len(data)) {
		t.Fatalf("返回的位置不对：%+v", run)
	}
	if !b.s.Has(vol) {
		t.Fatal("副本上没有这个卷")
	}
	mustRead(t, a, run, data)
	mustRead(t, b, run, data)

	// 第三台没有这个卷：给出别的节点的地址就能读。
	c := mount(t, t.TempDir(), "c", nil)
	if _, err := c.s.Read(ctx, run, nil); !errors.Is(err, ErrGone) {
		t.Fatalf("没有可读的副本时应当报卷不在了，得到：%v", err)
	}
	mustRead(t, c, run, data, b.addr)

	if st, ok := a.s.StatsOf(vol); !ok || st.Total < int64(len(data)) {
		t.Fatalf("卷的占用统计不对：%+v ok=%v", st, ok)
	}
}

func TestHoleInReplicaIsFilledByPrimary(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var noted []string
	a, b, vol := pair(t, func(vol, addr string) {
		mu.Lock()
		defer mu.Unlock()
		noted = append(noted, vol+"@"+addr)
	})

	one := []byte("first record")
	run1, failed, err := a.s.Append(ctx, vol, []string{b.addr}, one)
	if err != nil || len(failed) != 0 {
		t.Fatalf("第一条没写好：err=%v failed=%v", err, failed)
	}

	// 副本中间缺了一条（它的文件从空卷重来）：下一条推过去时它说「我到第 1 条」，主副本把缺的补上再推这一条。
	if err := b.s.Remove(vol); err != nil {
		t.Fatal(err)
	}
	if err := b.s.Create(vol); err != nil {
		t.Fatal(err)
	}
	two := bytes.Repeat([]byte("y"), 9000)
	run2, failed, err := a.s.Append(ctx, vol, []string{b.addr}, two)
	if err != nil || len(failed) != 0 {
		t.Fatalf("缺一条的副本应当被补齐：err=%v failed=%v", err, failed)
	}
	mustRead(t, b, run1, one)
	mustRead(t, b, run2, two)
	if reps := a.s.BadReps(vol); len(reps) != 0 {
		t.Fatalf("补齐了就不该记成跟不上了：%v", reps)
	}
	if b.s.Behind(vol) {
		t.Fatal("副本接上之后不该还记着自己缺了一段")
	}
	mu.Lock()
	n := len(noted)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("补齐了的副本不该回调说它跟不上了，回调记录：%v", noted)
	}
}

// 副本缺得多（几十 MiB，多过当场补的上限 inlineFill）的时候不当场补：放到后台一段一段地补，
// 这一次写入照常成功、不等它；补的时候接着写的每一条也要到它那头。
func TestBigGapIsCaughtUpInBackground(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var noted []string
	a, b, vol := pair(t, func(vol, addr string) {
		mu.Lock()
		defer mu.Unlock()
		noted = append(noted, vol+"@"+addr)
	})
	type item struct {
		run  model.Run
		data []byte
	}
	var items []item
	write := func(size int) {
		t.Helper()
		data := bytes.Repeat([]byte("z"), size)
		run, failed, err := a.s.Append(ctx, vol, []string{b.addr}, data)
		if err != nil || len(failed) != 0 {
			t.Fatalf("写 %d 字节没写好：err=%v failed=%v", size, err, failed)
		}
		items = append(items, item{run, data})
	}
	// 先写 40 条、每条 1 MiB。
	for n := 0; n < 40; n++ {
		write(1 << 20)
	}
	sameLength(t, a, b, vol)

	// 副本的文件从空卷重来：接下来的一条推过去，它说「我到第 0 条」。
	if err := b.s.Remove(vol); err != nil {
		t.Fatal(err)
	}
	if err := b.s.Create(vol); err != nil {
		t.Fatal(err)
	}
	write(1000)
	if reps := a.s.BadReps(vol); len(reps) != 0 {
		t.Fatalf("缺得多的副本在后台补，不该记成跟不上了：%v", reps)
	}
	for n := 0; n < 20; n++ {
		write(64 << 10)
	}
	sameLength(t, a, b, vol)
	for _, it := range items {
		mustRead(t, b, it.run, it.data)
	}
	mu.Lock()
	n := len(noted)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("补齐了的副本不该回调说它跟不上了，回调记录：%v", noted)
	}
}

// 补记录是一个请求一段一段推的：每段不超过 fillChunk、切在记录的边界上；几段下来副本上的和主副本上的一样。
func TestFillIsSentInChunksOnRecordBoundaries(t *testing.T) {
	ctx := context.Background()
	var appends atomic.Int64
	b := mountWrapped(t, t.TempDir(), "b", nil, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/append") {
				appends.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})
	a := mount(t, t.TempDir(), "a", nil)
	vol := NewID("a")
	if err := a.s.Create(vol); err != nil {
		t.Fatal(err)
	}
	if err := b.s.Create(vol); err != nil {
		t.Fatal(err)
	}
	type item struct {
		run  model.Run
		data []byte
	}
	var items []item
	for n := 0; n < 24; n++ {
		data := bytes.Repeat([]byte{byte(n + 1)}, 1<<20)
		run, _, err := a.s.Append(ctx, vol, nil, data)
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, item{run, data})
	}
	// 每段最多 2.5 MiB：一条记录是 1 MiB 加 32 字节的记录头，一段装两条，24 条正好 12 个请求。
	old := fillChunk
	fillChunk = 2_621_440
	defer func() { fillChunk = old }()
	if err := b.s.CatchUp(ctx, a.addr, vol); err != nil {
		t.Fatal(err)
	}
	sameLength(t, a, b, vol)
	for _, it := range items {
		mustRead(t, b, it.run, it.data)
	}
	if n := appends.Load(); n != 12 {
		t.Fatalf("补 24 条记录该分成 12 个请求，实际 %d 个", n)
	}
}

func TestReplicaThatCannotBeReached(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var noted []string
	a, _, vol := pair(t, func(vol, addr string) {
		mu.Lock()
		defer mu.Unlock()
		noted = append(noted, vol+"@"+addr)
	})
	dead := "127.0.0.1:1"
	data := []byte("written with a dead replica")
	run, failed, err := a.s.Append(ctx, vol, []string{dead}, data)
	if err != nil {
		t.Fatalf("副本连不上不该让本机这条记录作废：%v", err)
	}
	if len(failed) != 1 || failed[0] != dead {
		t.Fatalf("应当说出哪个副本没写成，得到：%v", failed)
	}
	mustRead(t, a, run, data)
	mu.Lock()
	got := len(noted) == 1 && noted[0] == vol+"@"+dead
	mu.Unlock()
	if !got {
		t.Fatalf("应当回调一次说出这个副本写不成，回调记录：%v", noted)
	}
	if reps := a.s.BadReps(vol); len(reps) != 1 || reps[0] != dead {
		t.Fatalf("写不成的副本名单不对：%v", reps)
	}

	// 之后再写不再推给它（等名单换人），本机照写。
	next := []byte("next record")
	run2, failed, err := a.s.Append(ctx, vol, []string{dead}, next)
	if err != nil || len(failed) != 0 {
		t.Fatalf("第二条：err=%v failed=%v", err, failed)
	}
	mustRead(t, a, run2, next)
}

func TestCaughtUpReplicaResumesReceiving(t *testing.T) {
	ctx := context.Background()
	a, b, vol := pair(t, nil)
	one := []byte("first record")
	run1, _, err := a.s.Append(ctx, vol, []string{b.addr}, one)
	if err != nil {
		t.Fatal(err)
	}
	two := bytes.Repeat([]byte("z"), 7000)
	run2, _, err := a.s.Append(ctx, vol, []string{b.addr}, two)
	if err != nil {
		t.Fatal(err)
	}

	// c 新加进名单：它整卷拷回来，主副本那头把它从「跟不上了」里去掉。
	c := mount(t, t.TempDir(), "c", nil)
	if v, ok := a.s.Get(vol); !ok {
		t.Fatal("主副本上没有这个卷")
	} else {
		v.mu.Lock()
		if v.bad == nil {
			v.bad = map[string]bool{}
		}
		v.bad[c.addr] = true
		v.mu.Unlock()
	}
	if err := c.s.Sync(ctx, a.addr, vol); err != nil {
		t.Fatalf("整卷拷回来没办成：%v", err)
	}
	mustRead(t, c, run1, one)
	mustRead(t, c, run2, two)

	deadline := time.Now().Add(5 * time.Second)
	for len(a.s.BadReps(vol)) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if reps := a.s.BadReps(vol); len(reps) != 0 {
		t.Fatalf("副本补齐之后主副本还认为它跟不上：%v", reps)
	}

	// 之后的记录重新推给它。
	four := []byte("a record pushed after the catch-up")
	run4, failed, err := a.s.Append(ctx, vol, []string{c.addr}, four)
	if err != nil || len(failed) != 0 {
		t.Fatalf("补齐之后的第一条：err=%v failed=%v", err, failed)
	}
	mustRead(t, c, run4, four)
}

// 名单里写着的副本，手上是换出去之前留下的那一份：文件完好，只是短了一截——既不算「缺了一段」，
// 也不算「没有」。要靠比条数发现：短了就让主副本把差的推过来；一直补不上就整卷重新拷。
func TestShortReplicaCopyIsCaughtUp(t *testing.T) {
	ctx := context.Background()
	a, b, vol := pair(t, nil)
	one, two := []byte("first record"), bytes.Repeat([]byte("q"), 8000)
	three, four := bytes.Repeat([]byte("r"), 9000), []byte("fourth record")
	run1, _, err := a.s.Append(ctx, vol, []string{b.addr}, one)
	if err != nil {
		t.Fatal(err)
	}
	run2, _, err := a.s.Append(ctx, vol, []string{b.addr}, two)
	if err != nil {
		t.Fatal(err)
	}

	// 主副本不再推给它（给一个新副本补推没做成之后就是这样）：后两条 b 没收到。
	a.s.MarkBad(vol, b.addr)
	run3, _, err := a.s.Append(ctx, vol, []string{b.addr}, three)
	if err != nil {
		t.Fatal(err)
	}
	run4, _, err := a.s.Append(ctx, vol, []string{b.addr}, four)
	if err != nil {
		t.Fatal(err)
	}
	if b.s.Behind(vol) {
		t.Fatal("b 这一份中间没有缺，不该记成缺了一段")
	}
	if gap, err := b.s.Gap(ctx, a.addr, vol); err != nil || gap != 2 {
		t.Fatalf("b 该比主副本少两条：差 %d 条，err=%v", gap, err)
	}
	if gap, err := a.s.Gap(ctx, b.addr, vol); err != nil || gap != 0 {
		t.Fatalf("不比对方短就是 0：得到 %d，err=%v", gap, err)
	}
	if err := b.s.Sync(ctx, a.addr, vol); err != nil {
		t.Fatal(err)
	}
	if gap, _ := b.s.Gap(ctx, a.addr, vol); gap != 2 {
		t.Fatalf("Sync 只管「没有」和「缺了一段」，这一份它不拷：现在差 %d 条", gap)
	}

	// 让主副本把差的推过来。推在主副本那头后台做，等它一会儿。
	if err := b.s.CatchUp(ctx, a.addr, vol); err != nil {
		t.Fatalf("让主副本补推没办成：%v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if gap, err := b.s.Gap(ctx, a.addr, vol); err == nil && gap == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if gap, err := b.s.Gap(ctx, a.addr, vol); err != nil || gap != 0 {
		t.Fatalf("补推之后不该还短：差 %d 条，err=%v", gap, err)
	}
	mustRead(t, b, run1, one)
	mustRead(t, b, run2, two)
	mustRead(t, b, run3, three)
	mustRead(t, b, run4, four)
	if reps := a.s.BadReps(vol); len(reps) != 0 {
		t.Fatalf("补齐了主副本就不该再把它记成跟不上了：%v", reps)
	}

	// 整卷重新拷：c 是按早一刻拷的，之后主副本又写了一条。Sync 不管（c 不算缺了一段），Refit 换成整个。
	five := bytes.Repeat([]byte("s"), 7000)
	run5, _, err := a.s.Append(ctx, vol, nil, five)
	if err != nil {
		t.Fatal(err)
	}
	c := mount(t, t.TempDir(), "c", nil)
	if err := c.s.Sync(ctx, a.addr, vol); err != nil {
		t.Fatalf("整卷拷过来没办成：%v", err)
	}
	six := []byte("sixth record")
	run6, _, err := a.s.Append(ctx, vol, nil, six)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.s.Sync(ctx, a.addr, vol); err != nil {
		t.Fatal(err)
	}
	if gap, _ := c.s.Gap(ctx, a.addr, vol); gap != 1 {
		t.Fatalf("c 该比主副本少一条：差 %d 条", gap)
	}
	if err := c.s.Refit(ctx, a.addr, vol); err != nil {
		t.Fatalf("整卷重新拷没办成：%v", err)
	}
	if gap, err := c.s.Gap(ctx, a.addr, vol); err != nil || gap != 0 {
		t.Fatalf("整卷重新拷之后不该还短：差 %d 条，err=%v", gap, err)
	}
	mustRead(t, c, run2, two)
	mustRead(t, c, run5, five)
	mustRead(t, c, run6, six)
}

func TestTornRecordIsDiscardedOnReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := mount(t, dir, "a", nil)
	vol := NewID("a")
	if err := a.s.Create(vol); err != nil {
		t.Fatal(err)
	}
	whole := []byte("a complete record")
	run, _, err := a.s.Append(ctx, vol, nil, whole)
	if err != nil {
		t.Fatal(err)
	}
	// 最后一刻只写了一半的记录：文件尾上多出半截。
	f, err := os.OpenFile(a.s.path(vol), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("AR\x00\x00\x00\x00\x00\x00half of a record")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	a.shutdown()

	b := mount(t, dir, "a", nil)
	raw, err := os.ReadFile(b.s.path(vol))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("half of a record")) {
		t.Fatal("重新打开之后半截记录还在")
	}
	mustRead(t, b, run, whole)
	next := []byte("written after restart")
	run2, failed, err := b.s.Append(ctx, vol, nil, next)
	if err != nil || len(failed) != 0 {
		t.Fatalf("重启后追加：err=%v failed=%v", err, failed)
	}
	mustRead(t, b, run2, next)
}

func TestZeroTailAfterLastRecordIsTrimmedOnReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := mount(t, dir, "a", nil)
	vol := NewID("a")
	if err := a.s.Create(vol); err != nil {
		t.Fatal(err)
	}
	whole := []byte("a complete record")
	run, _, err := a.s.Append(ctx, vol, nil, whole)
	if err != nil {
		t.Fatal(err)
	}
	a.shutdown()

	// 旧版本预先占位置时会把文件长度撑出来一段全零（实际遇到过 25 MB）。重新打开不能把它当成损坏。
	f, err := os.OpenFile(a.s.path(vol), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, (3<<20)+7)); err != nil {
		t.Fatal(err)
	}
	f.Close()

	b := mount(t, dir, "a", nil)
	v, ok := b.s.Get(vol)
	if !ok {
		t.Fatal("重新打开之后找不到这个卷")
	}
	end := int64(HeaderSize + len(whole))
	if v.Length() != end {
		t.Fatalf("全零的那一段该截掉：长度 %d，应当是 %d", v.Length(), end)
	}
	mustRead(t, b, run, whole)
	next := []byte("written after restart")
	run2, failed, err := b.s.Append(ctx, vol, nil, next)
	if err != nil || len(failed) != 0 {
		t.Fatalf("重启后追加：err=%v failed=%v", err, failed)
	}
	if run2.Off != end+HeaderSize {
		t.Fatalf("新记录该接在原来最后一条的后面：位置 %d，应当是 %d", run2.Off, end+HeaderSize)
	}
	mustRead(t, b, run2, next)
}

func TestZerosInMiddleAreStillCorruption(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := mount(t, dir, "a", nil)
	vol := NewID("a")
	if err := a.s.Create(vol); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.s.Append(ctx, vol, nil, []byte("first record")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.s.Append(ctx, vol, nil, []byte("second record")); err != nil {
		t.Fatal(err)
	}
	a.shutdown()
	// 第二条记录被抹成零，后面再补两笔：中间的零不是「到了头」，还得报损坏，不能把后面的记录悄悄丢掉。
	name := a.s.path(vol)
	size := int64(HeaderSize + len("first record") + HeaderSize + len("second record"))
	f, err := os.OpenFile(name, os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(make([]byte, HeaderSize+len("second record")), int64(HeaderSize+len("first record"))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("AR"), size); err != nil {
		t.Fatal(err)
	}
	f.Close()
	f, err = os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, _, err := scanRecords(f, size+2); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("中间的零应当报损坏，得到：%v", err)
	}
}

func TestReadDetectsCorruption(t *testing.T) {
	ctx := context.Background()
	a, b, vol := pair(t, nil)
	data := bytes.Repeat([]byte("z"), 7000)
	run, _, err := a.s.Append(ctx, vol, []string{b.addr}, data)
	if err != nil {
		t.Fatal(err)
	}
	// 本机这份坏了一个字节。
	f, err := os.OpenFile(a.s.path(vol), os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{'Q'}, run.Off+100); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := a.s.Read(ctx, run, nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("坏了一个字节应当报记录损坏，得到：%v", err)
	}
	// 给出别的副本就能读：不会把坏数据当好的交出去。
	mustRead(t, a, run, data, b.addr)
}

func TestSyncFromMissingVolume(t *testing.T) {
	a, _, _ := pair(t, nil)
	b := mount(t, t.TempDir(), "b", nil)
	if err := b.s.Sync(context.Background(), a.addr, "nosuchvolume"); !errors.Is(err, ErrGone) {
		t.Fatalf("来源上没有这个卷时应当报卷不在了，得到：%v", err)
	}
}
