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
	"sync"
	"testing"
	"time"

	"arkos/internal/model"
)

type peer struct {
	s    *Store
	srv  *httptest.Server
	addr string
	once sync.Once
}

// mount 起一个节点：数据目录是 dir，卷的接口挂在一个测试用的 HTTP 服务上。
func mount(t *testing.T, dir, name string, bad func(vol, addr string)) *peer {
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
	srv := httptest.NewServer(mux)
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
