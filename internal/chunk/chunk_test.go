package chunk

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // 测试里对照 ETag 用
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testSecret = "s3cret"

// testPair 起两个「节点」：a 是本机，b 挂在一个测试 HTTP 服务上模拟远端节点。
type testPair struct {
	a, b   *Store
	bNode  Node
	bServ  *httptest.Server
	aServ  *httptest.Server
	bad    []string // onBad 收到的通报，格式「块/节点」
	lookup func(Spec) []Node
}

func newPair(t *testing.T) *testPair {
	t.Helper()
	open := func(self string) *Store {
		base := t.TempDir()
		s, err := Open(filepath.Join(base, "chunks"), filepath.Join(base, "tmp"), self, testSecret, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	p := &testPair{a: open("a"), b: open("b")}
	p.bServ = httptest.NewServer(p.b.Handler())
	p.aServ = httptest.NewServer(p.a.Handler())
	t.Cleanup(p.bServ.Close)
	t.Cleanup(p.aServ.Close)
	p.bNode = Node{ID: "b", Addr: p.bServ.Listener.Addr().String()}
	p.lookup = func(Spec) []Node { return []Node{{ID: "a", Addr: ""}, p.bNode} }
	return p
}

// onBad 记录坏副本通报。
func (p *testPair) onBad(chunkID, nodeID string) { p.bad = append(p.bad, chunkID+"/"+nodeID) }

var testSeq uint64

// testData 造一段确定性的伪随机数据。每次调用用的种子都不一样，所以两次调用得到的内容不同。
func testData(n int) []byte {
	testSeq++
	rnd := rand.New(rand.NewPCG(testSeq, 11))
	b := make([]byte, n)
	for i := 0; i < n; i += 8 {
		v := rnd.Uint64()
		for j := 0; j < 8 && i+j < n; j++ {
			b[i+j] = byte(v >> (8 * j))
		}
	}
	return b
}

func writeContent(t *testing.T, s *Store, data []byte, withSHA bool) Result {
	t.Helper()
	w := s.NewWriter(withSHA)
	if err := w.Stream(context.Background(), bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	res, err := w.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func readAll(t *testing.T, r *Reader) []byte {
	t.Helper()
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWriterSplitsAndHashes(t *testing.T) {
	s := newPair(t).a
	data := testData(MaxSize + 5000)
	res := writeContent(t, s, data, true)

	if len(res.Specs) != 2 || res.Specs[0].Size != MaxSize || res.Specs[1].Size != 5000 || res.Specs[1].Offset != MaxSize {
		t.Fatalf("块清单不对: %+v", res.Specs)
	}
	if size, err := Layout(res.Specs); err != nil || size != int64(len(data)) {
		t.Fatalf("清单规整检查: size=%d err=%v", size, err)
	}
	sum := sha256.Sum256(data[:MaxSize])
	if res.Specs[0].ID != hex.EncodeToString(sum[:]) {
		t.Fatal("第一块的编号不对")
	}
	m := md5.Sum(data)                                               //nolint:gosec
	if !bytes.Equal(res.MD5, m[:]) || res.Size != int64(len(data)) { //nolint:gosec
		t.Fatal("整个对象的 MD5 或长度不对")
	}
	full := sha256.Sum256(data)
	if res.SHA256 != hex.EncodeToString(full[:]) {
		t.Fatal("整个对象的 SHA-256 不对")
	}
	if res.ContentID() != ContentID(res.Specs) || len(res.ContentID()) != 64 {
		t.Fatal("内容编号不对")
	}
	if len(res.Paths) != 2 {
		t.Fatalf("临时文件数不对: %d", len(res.Paths))
	}
}

func TestWriterEmptyAndSmall(t *testing.T) {
	s := newPair(t).a
	res := writeContent(t, s, nil, false)
	if len(res.Specs) != 0 || res.Size != 0 || res.SHA256 != "" || res.ContentID() != ContentID(nil) {
		t.Fatalf("空内容的结果不对: %+v", res)
	}
	data := testData(1000)
	res = writeContent(t, s, data, false)
	if len(res.Specs) != 1 || res.Specs[0].ID != Sum(data) {
		t.Fatal("小文件应该只有一块，编号是内容的 SHA-256")
	}
}

func TestStreamSizeMismatch(t *testing.T) {
	s := newPair(t).a
	data := testData(100)
	// 声明得比实际长
	w := s.NewWriter(false)
	if err := w.Stream(context.Background(), bytes.NewReader(data), 101); !errors.Is(err, ErrIncompleteBody) {
		t.Fatalf("短了应该回 ErrIncompleteBody，得到 %v", err)
	}
	// 声明得比实际短
	w = s.NewWriter(false)
	if err := w.Stream(context.Background(), bytes.NewReader(data), 99); !errors.Is(err, ErrIncompleteBody) {
		t.Fatalf("长了应该回 ErrIncompleteBody，得到 %v", err)
	}
	// 不知道长度
	w = s.NewWriter(false)
	if err := w.Stream(context.Background(), bytes.NewReader(data), -1); err != nil {
		t.Fatal(err)
	}
	if res, _ := w.Finish(); res.Size != 100 {
		t.Fatalf("未知长度时应该读完全部: %d", res.Size)
	}
}

func TestPlaceLocalThenRemote(t *testing.T) {
	p := newPair(t)
	data := testData(MaxSize + 100)
	res := writeContent(t, p.a, data, false)

	// 只要 1 份：本机存下，远端没有
	placed, err := p.a.Place(context.Background(), res, []Node{{ID: "a"}, p.bNode}, 1)
	if err != nil || len(placed) != 1 || placed[0] != "a" {
		t.Fatalf("本机放置: %v %v", placed, err)
	}
	for i, spec := range res.Specs {
		if !p.a.Has(spec.ID) || p.b.Has(spec.ID) {
			t.Fatalf("第 %d 块应该只在本机", i)
		}
		if _, err := os.Stat(res.Paths[i]); !os.IsNotExist(err) {
			t.Fatalf("第 %d 块的临时文件应该已经被搬走", i)
		}
	}

	// 同样的数据再写一次、要 2 份：本机沿用旧文件，远端从本机正式文件读出来推过去
	res2 := writeContent(t, p.a, data, false)
	placed, err = p.a.Place(context.Background(), res2, []Node{{ID: "a"}, p.bNode}, 2)
	if err != nil || len(placed) != 2 {
		t.Fatalf("两份放置: %v %v", placed, err)
	}
	for _, spec := range res.Specs {
		if !p.b.Has(spec.ID) {
			t.Fatalf("远端缺块 %s", spec.ID)
		}
		got, err := os.ReadFile(p.b.Path(spec.ID))
		if err != nil || len(got) != int(spec.Size) {
			t.Fatalf("远端的块 %s 不对: %v", spec.ID, err)
		}
	}
}

func TestPlaceSkipsFailedNode(t *testing.T) {
	p := newPair(t)
	data := testData(500)
	res := writeContent(t, p.a, data, false)
	// 第一个候选是个连不上的地址，应该跳过去写到 b
	dead := Node{ID: "x", Addr: "127.0.0.1:1"}
	placed, err := p.a.Place(context.Background(), res, []Node{dead, p.bNode}, 1)
	if err != nil || len(placed) != 1 || placed[0] != "b" {
		t.Fatalf("应该跳过坏节点写到 b: %v %v", placed, err)
	}
	if p.a.Has(res.Specs[0].ID) {
		t.Fatal("本机不在候选里，不应该写到本机")
	}
	// 一个都写不进去才报错
	res = writeContent(t, p.a, data, false)
	if _, err := p.a.Place(context.Background(), res, []Node{dead}, 1); err == nil {
		t.Fatal("全部失败应该报错")
	}
	for _, path := range res.Paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("失败后临时文件应该被清掉")
		}
	}
}

func TestReaderSeekAndRange(t *testing.T) {
	p := newPair(t)
	data := testData(MaxSize + 3000)
	res := writeContent(t, p.a, data, false)
	if _, err := p.a.Place(context.Background(), res, []Node{{ID: "a"}}, 1); err != nil {
		t.Fatal(err)
	}
	r := p.a.NewReader(context.Background(), res.Specs, p.lookup, p.onBad)
	if got := readAll(t, r); !bytes.Equal(got, data) {
		t.Fatal("整份读出来不一样")
	}

	r = p.a.NewReader(context.Background(), res.Specs, p.lookup, p.onBad)
	// 落在第二块里的一个区间
	start := int64(MaxSize - 10)
	if _, err := r.Seek(start, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2000)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, data[start:start+2000]) {
		t.Fatal("跨块的区间读出来不一样")
	}
	// 往回读第一块
	if n, err := r.Seek(5, io.SeekStart); err != nil || n != 5 {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(r, buf[:16]); err != nil || !bytes.Equal(buf[:16], data[5:21]) {
		t.Fatal("回到第一块读出来不一样")
	}
	// 从末尾往前、越过末尾
	if n, err := r.Seek(-3, io.SeekEnd); err != nil || n != int64(len(data))-3 {
		t.Fatal(err)
	}
	tail, _ := io.ReadAll(r)
	if !bytes.Equal(tail, data[len(data)-3:]) {
		t.Fatal("末尾读出来不一样")
	}
	if _, err := r.Seek(10, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(buf); err != io.EOF {
		t.Fatalf("越过末尾读应该回 EOF，得到 %v", err)
	}
	if _, err := r.Seek(-1, io.SeekStart); err == nil {
		t.Fatal("定位到开头之前应该报错")
	}
	// 空内容
	empty := p.a.NewReader(context.Background(), nil, p.lookup, p.onBad)
	if _, err := empty.Read(buf); err != io.EOF {
		t.Fatal("空内容应该直接 EOF")
	}
}

func TestReaderFallsBackWhenLocalCorrupt(t *testing.T) {
	p := newPair(t)
	data := testData(700)
	res := writeContent(t, p.a, data, false)
	if _, err := p.a.Place(context.Background(), res, []Node{{ID: "a"}, p.bNode}, 2); err != nil {
		t.Fatal(err)
	}
	id := res.Specs[0].ID

	// 本机这份被改坏：应该通报并从 b 读到正确内容
	if err := os.WriteFile(p.a.Path(id), bytes.Repeat([]byte{0}, 700), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, p.a.NewReader(context.Background(), res.Specs, p.lookup, p.onBad)); !bytes.Equal(got, data) {
		t.Fatal("本机坏了应该从远端读到正确内容")
	}
	if len(p.bad) != 1 || p.bad[0] != id+"/a" {
		t.Fatalf("应该通报本机这份坏了: %v", p.bad)
	}

	// 本机文件没了也一样
	if err := p.a.Remove(id); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, p.a.NewReader(context.Background(), res.Specs, p.lookup, p.onBad)); !bytes.Equal(got, data) {
		t.Fatal("本机没了应该从远端读到正确内容")
	}
	if len(p.bad) != 2 {
		t.Fatalf("本机文件没了也要通报: %v", p.bad)
	}

	// 两边都坏：报 ErrGone，并且通报 b
	if err := os.WriteFile(p.b.Path(id), bytes.Repeat([]byte{1}, 700), 0o644); err != nil {
		t.Fatal(err)
	}
	r := p.a.NewReader(context.Background(), res.Specs, p.lookup, p.onBad)
	if _, err := r.Read(make([]byte, 10)); !errors.Is(err, ErrGone) {
		t.Fatalf("所有副本都坏应该回 ErrGone，得到 %v", err)
	}
	if len(p.bad) != 4 || p.bad[3] != id+"/b" {
		t.Fatalf("远端那份校验不过也要通报: %v", p.bad)
	}
}

func TestReaderRemoteUnreachableIsNotBadCopy(t *testing.T) {
	p := newPair(t)
	data := testData(300)
	res := writeContent(t, p.a, data, false)
	// 本机没放；唯一的位置是一个密钥不对的服务
	other := httptest.NewServer(newPair(t).b.Handler())
	defer other.Close()
	lookup := func(Spec) []Node { return []Node{{ID: "z", Addr: other.Listener.Addr().String()}} }
	r := p.a.NewReader(context.Background(), res.Specs, lookup, p.onBad)
	if _, err := r.Read(make([]byte, 10)); !errors.Is(err, ErrGone) {
		t.Fatalf("应该回 ErrGone，得到 %v", err)
	}
	if len(p.bad) != 0 {
		t.Fatalf("连不上不算坏副本，名册上没有本机时本机没这个文件也不该通报: %v", p.bad)
	}

	// 名册上记着本机有这份、文件却没了：这时才通报本机
	if _, err := p.a.Place(context.Background(), res, []Node{{ID: "a"}}, 1); err != nil {
		t.Fatal(err)
	}
	if err := p.a.Remove(res.Specs[0].ID); err != nil {
		t.Fatal(err)
	}
	lookup = func(Spec) []Node { return []Node{{ID: "a"}} }
	r = p.a.NewReader(context.Background(), res.Specs, lookup, p.onBad)
	if _, err := r.Read(make([]byte, 10)); !errors.Is(err, ErrGone) {
		t.Fatalf("唯一的一份没了应该回 ErrGone，得到 %v", err)
	}
	if len(p.bad) != 1 || p.bad[0] != res.Specs[0].ID+"/a" {
		t.Fatalf("名册上有本机而文件没了要通报本机: %v", p.bad)
	}
}

func TestKeepVerifies(t *testing.T) {
	s := newPair(t).a
	data := testData(200)
	id := Sum(data)
	spec := Spec{ID: id, Size: 200}
	if err := s.Keep(context.Background(), spec, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if !s.Has(id) {
		t.Fatal("接收之后本机应该有这块")
	}
	// 本机已有完好的一份：不管送来什么都沿用旧的（同一个块会被反复推，内容只会是同一份）
	if err := s.Keep(context.Background(), spec, bytes.NewReader(testData(200))); err != nil {
		t.Fatalf("本机已有完好的一份时不该报错，得到 %v", err)
	}
	if got, _ := os.ReadFile(s.Path(id)); !bytes.Equal(got, data) {
		t.Fatal("沿用之后内容应该完好")
	}
	// 本机没有这一块时：内容对不上编号，拒收，文件不落下
	other := testData(200)
	if err := s.Keep(context.Background(), Spec{ID: Sum(other), Size: 200}, bytes.NewReader(data)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("内容不对应该回 ErrCorrupt，得到 %v", err)
	}
	// 长度对不上：拒收
	if err := s.Keep(context.Background(), Spec{ID: Sum(other), Size: 199}, bytes.NewReader(other)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("长度不对应该回 ErrCorrupt，得到 %v", err)
	}
	if err := s.Keep(context.Background(), Spec{ID: Sum(other), Size: 201}, bytes.NewReader(other)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("长度不对应该回 ErrCorrupt，得到 %v", err)
	}
	// 非法编号：拒收
	if err := s.Keep(context.Background(), Spec{ID: "../x", Size: 1}, bytes.NewReader(data[:1])); err == nil {
		t.Fatal("非法编号应该拒收")
	}
	ents, _, err := s.List()
	if err != nil || len(ents) != 1 {
		t.Fatalf("块目录里应该只有一块: %v %v", ents, err)
	}
	if files, _ := os.ReadDir(s.tmp); len(files) != 0 {
		t.Fatalf("失败的接收不应该留下临时文件: %d", len(files))
	}
}

func TestReplaceKeepsExistingGoodFile(t *testing.T) {
	s := newPair(t).a
	data := testData(50)
	spec := Spec{ID: Sum(data), Size: 50}
	if err := s.Keep(context.Background(), spec, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(s.Path(spec.ID))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := s.Keep(context.Background(), spec, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(s.Path(spec.ID))
	if err != nil || !after.ModTime().After(before.ModTime()) {
		t.Fatal("再次收到同一块应该沿用旧文件并更新修改时间")
	}
	if got, _ := os.ReadFile(s.Path(spec.ID)); !bytes.Equal(got, data) {
		t.Fatal("沿用之后内容应该完好")
	}
}

func TestRemoveStaleHonorsGrace(t *testing.T) {
	s := newPair(t).a
	data := testData(50)
	id := Sum(data)
	if err := s.Keep(context.Background(), Spec{ID: id, Size: 50}, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if s.RemoveStale(id, time.Hour) {
		t.Fatal("保护期内不应该删")
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(s.Path(id), old, old); err != nil {
		t.Fatal(err)
	}
	if !s.RemoveStale(id, time.Hour) || s.Has(id) {
		t.Fatal("过了保护期应该删掉")
	}
	if s.RemoveStale(id, time.Hour) {
		t.Fatal("已经没有了不算删掉")
	}
	if s.RemoveStale("../x", time.Hour) {
		t.Fatal("非法编号不处理")
	}
}

func TestHTTPHandlers(t *testing.T) {
	p := newPair(t)
	data := testData(120)
	id := Sum(data)
	base := p.aServ.URL + "/v1/chunk/" + id

	// 没带密钥：401
	req, _ := http.NewRequest(http.MethodPut, base+"?size=120", bytes.NewReader(data))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("没有密钥应该 401: %v %v", err, resp)
	} else {
		resp.Body.Close()
	}
	// 带密钥推过去：204，然后能取回来
	req, _ = http.NewRequest(http.MethodPut, base+"?size=120", bytes.NewReader(data))
	req.Header.Set(SecretHeader, testSecret)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("推块应该 204: %v %v", err, resp)
	} else {
		resp.Body.Close()
	}
	if resp, err := p.a.Client().GetChunk(context.Background(), p.aServ.Listener.Addr().String(), Spec{ID: id, Size: 120}); err != nil {
		t.Fatal(err)
	} else {
		got, _ := io.ReadAll(resp)
		resp.Close()
		if !bytes.Equal(got, data) {
			t.Fatal("取回来的内容不对")
		}
	}
	// 长度和登记的对不上：422，并且客户端看得到 ErrCorrupt
	if _, err := p.a.Client().GetChunk(context.Background(), p.aServ.Listener.Addr().String(), Spec{ID: id, Size: 119}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("长度对不上应该回带 ErrCorrupt 的错误，得到 %v", err)
	}
	// 推过去的内容和编号对不上：422（本机没有这个编号的块，所以会真的校验）
	wrongID := Sum(testData(120))
	if err := p.a.Client().PutChunk(context.Background(), p.aServ.Listener.Addr().String(), Spec{ID: wrongID, Size: 120}, writeTemp(t, testData(120))); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("内容不对应该回带 ErrCorrupt 的错误，得到 %v", err)
	}
	// 没有的块：404 → 客户端拿到普通错误（不是 ErrCorrupt）
	if _, err := p.a.Client().GetChunk(context.Background(), p.aServ.Listener.Addr().String(), Spec{ID: strings.Repeat("ab", 32), Size: 10}); err == nil || errors.Is(err, ErrCorrupt) {
		t.Fatalf("没有的块应该回普通错误，得到 %v", err)
	}
	// 删除：204；再删一次也算成功
	if err := p.a.Client().DeleteChunk(context.Background(), p.aServ.Listener.Addr().String(), id); err != nil {
		t.Fatal(err)
	}
	if p.a.Has(id) {
		t.Fatal("删除之后不应该还有这块")
	}
	if err := p.a.Client().DeleteChunk(context.Background(), p.aServ.Listener.Addr().String(), id); err != nil {
		t.Fatal(err)
	}
}

func writeTemp(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLayoutRejectsBadLists(t *testing.T) {
	full := testData(MaxSize)
	tail := testData(10)
	good := []Spec{{ID: Sum(full), Offset: 0, Size: MaxSize}, {ID: Sum(tail), Offset: MaxSize, Size: 10}}
	if n, err := Layout(good); err != nil || n != MaxSize+10 {
		t.Fatalf("规整的清单应该通过: %d %v", n, err)
	}
	cases := map[string][]Spec{
		"偏移不接":  {{ID: Sum(full), Offset: 0, Size: MaxSize}, {ID: Sum(tail), Offset: MaxSize + 1, Size: 10}},
		"中间没满":  {{ID: Sum(tail), Offset: 0, Size: 10}, {ID: Sum(tail), Offset: 10, Size: 10}},
		"编号不合法": {{ID: "zz", Offset: 0, Size: 10}},
		"空块":    {{ID: Sum(tail), Offset: 0, Size: 0}},
	}
	for name, specs := range cases {
		if _, err := Layout(specs); !errors.Is(err, ErrLayout) {
			t.Fatalf("%s：应该回 ErrLayout，得到 %v", name, err)
		}
	}
	if ContentID(good) != ContentID(append([]Spec(nil), good...)) {
		t.Fatal("同样的清单编号应该一样")
	}
	if ContentID(good) == ContentID(good[:1]) {
		t.Fatal("不同的清单编号应该不同")
	}
}
