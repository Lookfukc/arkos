package chunk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// streamContent 在 s 上收一份 data，收的同时推给 peers，交回结果。
func streamContent(t *testing.T, s *Store, data []byte, peers []Node, withSHA bool) Result {
	t.Helper()
	w := s.NewWriter(withSHA)
	w.ReplicateTo(peers)
	if err := w.Stream(context.Background(), bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	res, err := w.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// waitPushed 等所有边收边推的节点给出结果，交回第一个出错的节点（都没有错返回 nil）。
func waitPushed(t *testing.T, res Result) *PushState {
	t.Helper()
	var failed *PushState
	for _, ps := range res.Pushed {
		select {
		case <-ps.done:
		case <-time.After(20 * time.Second):
			t.Fatalf("节点 %s 迟迟不给结果", ps.node.ID)
		}
		if ps.err != nil && failed == nil {
			failed = ps
		}
	}
	return failed
}

// tmpLeft 列出一个节点的临时目录里还剩哪些文件。
func tmpLeft(t *testing.T, s *Store) []string {
	t.Helper()
	es, err := os.ReadDir(s.tmp)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(es))
	for i, e := range es {
		names[i] = e.Name()
	}
	return names
}

func TestStreamReplicatesWhileReceiving(t *testing.T) {
	p := newPair(t)
	data := testData(MaxSize + 3000) // 两块
	res := streamContent(t, p.a, data, []Node{p.bNode}, true)

	if len(res.Pushed) != 1 || res.Pushed[0].node.ID != "b" {
		t.Fatalf("边收边推的节点不对: %+v", res.Pushed)
	}
	if ps := waitPushed(t, res); ps != nil {
		t.Fatalf("对端没收成: %v", ps.err)
	}
	// Place 还没调，远端就已经有了，内容一样
	for _, spec := range res.Specs {
		if !p.b.Has(spec.ID) {
			t.Fatalf("远端缺块 %s", spec.ID)
		}
		got, err := os.ReadFile(p.b.Path(spec.ID))
		if err != nil || !bytes.Equal(got, data[spec.Offset:spec.Offset+spec.Size]) {
			t.Fatalf("远端的块 %s 不对: %v", spec.ID, err)
		}
	}
	sum := sha256.Sum256(data)
	if res.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("边推边算，整个对象的 SHA-256 不对")
	}

	// Place 只认对端的确认，不用再推一遍
	placed, err := p.a.Place(context.Background(), res, []Node{{ID: "a"}, p.bNode}, 2)
	if err != nil || len(placed) != 2 || placed[0] != "a" || placed[1] != "b" {
		t.Fatalf("放置结果不对: %v %v", placed, err)
	}
}

func TestStreamEmptyNeverHangs(t *testing.T) {
	p := newPair(t)
	res := streamContent(t, p.a, nil, []Node{p.bNode}, false)
	placed, err := p.a.Place(context.Background(), res, []Node{{ID: "a"}, p.bNode}, 2)
	if err != nil || len(placed) != 0 {
		t.Fatalf("空内容: %v %v", placed, err)
	}
	if ps := waitPushed(t, res); ps != nil {
		t.Fatalf("空内容不该出错: %v", ps.err)
	}
}

// 对端自己算出来的编号、长度要和尾部报的对得上，对不上就拒收，不留东西。
func TestStreamPeerChecksTrailer(t *testing.T) {
	p := newPair(t)
	ctx := context.Background()
	data := testData(1000)
	id := sha256.Sum256(data)

	st := p.a.client.OpenStream(ctx, p.bNode.Addr)
	if _, err := st.Write(data); err != nil {
		t.Fatal(err)
	}
	err := st.Finish(hex.EncodeToString(make([]byte, 32)), int64(len(data)))
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("编号报错了应该被拒收，得到 %v", err)
	}
	if p.b.Has(hex.EncodeToString(id[:])) {
		t.Fatal("拒收之后对端不该留下块文件")
	}
	if left := tmpLeft(t, p.b); len(left) != 0 {
		t.Fatalf("拒收之后对端不该留下临时文件：%v", left)
	}

	st = p.a.client.OpenStream(ctx, p.bNode.Addr)
	if _, err := st.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := st.Finish(hex.EncodeToString(id[:]), 999); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("长度报错了应该被拒收，得到 %v", err)
	}
	if left := tmpLeft(t, p.b); len(left) != 0 {
		t.Fatalf("拒收之后对端不该留下临时文件：%v", left)
	}

	// 报对了才收下
	st = p.a.client.OpenStream(ctx, p.bNode.Addr)
	if _, err := st.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := st.Finish(hex.EncodeToString(id[:]), int64(len(data))); err != nil {
		t.Fatalf("报对了应该收下: %v", err)
	}
	if !p.b.Has(hex.EncodeToString(id[:])) {
		t.Fatal("对端应该有这一块")
	}
}

// 中途放弃：对端正在收的那一半要删掉，收完的块也清掉；这次上传在本机也不算数。
func TestStreamAbortLeavesNothingBehind(t *testing.T) {
	p := newPair(t)
	// 数一下对端的收流请求处理完了几个：处理函数返回时它那边的清理才做完，之后再看目录才有意义
	// （只看「临时目录空了」不行——对端的文件可能还没建出来）。
	var handled atomic.Int32
	inner := p.b.Handler()
	p.bServ.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chunk/stream" {
			defer handled.Add(1)
		}
		inner.ServeHTTP(w, r)
	})
	data := testData(700)
	w := p.a.NewWriter(false)
	w.ReplicateTo([]Node{p.bNode})
	if err := w.Stream(context.Background(), &shortReader{data: data}, int64(len(data))); !errors.Is(err, ErrIncompleteBody) {
		t.Fatalf("数据不完整应该报错，得到 %v", err)
	}
	// 等对端处理完收流的那一半
	deadline := time.Now().Add(10 * time.Second)
	for handled.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if handled.Load() == 0 {
		t.Fatal("对端一直没有处理收流的请求")
	}
	if left := tmpLeft(t, p.b); len(left) != 0 || len(tmpLeft(t, p.a)) != 0 {
		t.Fatalf("放弃之后两边都不该留临时文件：对端 %v，本机 %v", left, tmpLeft(t, p.a))
	}
	if files, _, err := p.b.List(); err != nil || len(files) != 0 {
		t.Fatalf("放弃之后对端不该有块: %d 个，%v", len(files), err)
	}
}

// shortReader 读到最后 10 个字节就断了（到头了）。
type shortReader struct {
	data []byte
	n    int
}

func (r *shortReader) Read(b []byte) (int, error) {
	left := len(r.data) - 10 - r.n
	if left <= 0 {
		return 0, io.EOF
	}
	n := copy(b, r.data[r.n:r.n+min(left, len(b))])
	r.n += n
	return n, nil
}

// 对端一开始就拒收：不影响收数据，Place 改用整块推的办法把份数补够。
func TestStreamFallsBackToPutChunk(t *testing.T) {
	p := newPair(t)
	var streams, puts atomic.Int32
	inner := p.b.Handler()
	p.bServ.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chunk/stream" {
			streams.Add(1)
			http.Error(w, "不收流", http.StatusInternalServerError)
			return
		}
		if r.Method == http.MethodPut {
			puts.Add(1)
		}
		inner.ServeHTTP(w, r)
	})
	data := testData(900)
	res := streamContent(t, p.a, data, []Node{p.bNode}, false)
	if ps := waitPushed(t, res); ps == nil {
		t.Fatal("对端拒收了，这个节点应该记成没收成")
	}
	placed, err := p.a.Place(context.Background(), res, []Node{{ID: "a"}, p.bNode}, 2)
	if err != nil || len(placed) != 2 || placed[1] != "b" {
		t.Fatalf("应该改用整块推补上: %v %v", placed, err)
	}
	if !p.b.Has(res.Specs[0].ID) || streams.Load() != 1 || puts.Load() != 1 {
		t.Fatalf("流 %d 次、整块推 %d 次", streams.Load(), puts.Load())
	}
}

// 对端卡住不动（收了一点就不再收，最后回个错误）：不能让整次上传等它到底，
// 超时把它记成没收成，份数改由别的节点补。
func TestStreamStalledPeer(t *testing.T) {
	p := newPair(t)
	oldStall, oldTick := pushStall, watchTick
	pushStall, watchTick = 300*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { pushStall, watchTick = oldStall, oldTick })

	var hits atomic.Int32
	stuck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(800 * time.Millisecond)
		http.Error(w, "卡住了", http.StatusServiceUnavailable)
	}))
	t.Cleanup(stuck.Close)
	stuckNode := Node{ID: "stuck", Addr: stuck.Listener.Addr().String()}

	data := testData(48 << 20) // 比两边的套接字缓冲加起来还大，对端不收就写不进去
	t0 := time.Now()
	res := streamContent(t, p.a, data, []Node{stuckNode}, false)
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("收数据被卡住的节点拖了 %v", d)
	}
	if ps := waitPushed(t, res); ps == nil {
		t.Fatal("卡住的节点应该被记成没收成")
	}
	// Place 会用整块推再试它一次，还是不行就换 b
	placed, err := p.a.Place(context.Background(), res, []Node{{ID: "a"}, stuckNode, p.bNode}, 2)
	if err != nil || len(placed) != 2 || placed[0] != "a" || placed[1] != "b" {
		t.Fatalf("应该换到 b: %v %v", placed, err)
	}
	for _, spec := range res.Specs {
		if !p.b.Has(spec.ID) {
			t.Fatalf("b 缺块 %s", spec.ID)
		}
	}

	// 再来一次，这回没有别的节点可换：卡住的那个会用整块推再试一次，还不行就只算本机这一份，不报错
	res = streamContent(t, p.a, testData(3000), []Node{stuckNode}, false)
	before := hits.Load()
	placed, err = p.a.Place(context.Background(), res, []Node{{ID: "a"}, stuckNode}, 2)
	if err != nil || len(placed) != 1 || placed[0] != "a" {
		t.Fatalf("没有可换的节点时写出几份算几份: %v %v", placed, err)
	}
	// 整块重试至少发生一次（流式那一次有没有送到对方那里看时机，不计）
	if n := hits.Load() - before; n < 1 {
		t.Fatalf("卡住的节点应该用整块推再试一次，实际 %d 次", n)
	}
}

// 对端把数据收完了却迟迟不确认：等到超时就不再等它。
func TestStreamPeerNeverConfirms(t *testing.T) {
	p := newPair(t)
	oldStall, oldTick := pushStall, watchTick
	pushStall, watchTick = 300*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { pushStall, watchTick = oldStall, oldTick })

	mute := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // 全收下，就是不理
		time.Sleep(3 * time.Second)
	}))
	t.Cleanup(mute.Close)
	muteNode := Node{ID: "mute", Addr: mute.Listener.Addr().String()}

	data := testData(5000)
	res := streamContent(t, p.a, data, []Node{muteNode}, false)
	t0 := time.Now()
	if ps := waitPushed(t, res); ps == nil {
		t.Fatal("不确认的节点应该被记成没收成")
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("等一个不确认的节点等了 %v", d)
	}
}
