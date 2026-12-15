package chunk

import (
	"bufio"
	"context"
	"crypto/md5" //nolint:gosec // MD5 是 S3 协议规定的完整性校验，不用于安全用途
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"
)

// ErrIncompleteBody 表示上传的数据比声明的短或长，这份内容不完整。
var ErrIncompleteBody = errors.New("上传的数据不完整")

// Result 是 Writer 收完一个对象后的产出。
type Result struct {
	Specs  []Spec   // 块清单
	Paths  []string // 每块在本机的临时文件，顺序与 Specs 一致
	Size   int64    // 对象的总长度
	MD5    []byte   // 整个对象的 MD5（原始 16 字节），S3 用它当 ETag
	SHA256 string   // 整个对象的 SHA-256（十六进制）；没要求算时为空

	// Pushed 是收数据的同时已经在往那儿推的节点。Place 等它们确认，不够的份数再用收完再推的办法补。
	Pushed []*PushState
}

// PushState 记着一个节点收这份数据收到哪了。Writer 收数据的同时把每一块推给它；
// 每一块都对端都确认落盘了 err 才是 nil，那时 done 也关上了。Place 只看这两样。
type PushState struct {
	node    Node
	live    *Stream // 当前这一块正在推的流；这一块封口之后转成「等确认」
	wait    *Stream // 最近一块封口后等确认的那条流
	pending int     // 已经封口、还在等对端确认的块数
	err     error
	done    chan struct{}
	closed  bool
}

// ReplicateTo 让这个写入器在收数据的同时，把每一块推给 nodes 里的节点（本机会被跳过）。要在第一次 Write 之前调。
//
// 以前是「先在本机收完，再把整份数据推给副本节点」，两段传输一前一后；现在副本节点在本机收的同时也在收，
// 本机收完时它们也差不多收完了。哪个节点没收成不影响收数据：Place 会改用收完再推的办法把份数补够。
func (w *Writer) ReplicateTo(nodes []Node) {
	for _, n := range nodes {
		if n.ID == w.s.self || n.Addr == "" {
			continue
		}
		w.push = append(w.push, &PushState{node: n, done: make(chan struct{})})
	}
	if len(w.push) > 0 {
		w.watch = make(chan struct{})
	}
}

// ContentID 返回这份数据的内容编号。
func (r Result) ContentID() string { return ContentID(r.Specs) }

// Writer 一边收字节流一边切块：每收满一块就落成一个临时文件并算出这一块的编号，
// 同时对整个对象算 MD5（以及可选的 SHA-256）。收完之后用 Finish 取结果。
type Writer struct {
	s   *Store
	md5 hash.Hash
	sha hash.Hash
	// 整个对象的 md5 和 sha256 各由一个后台协程算（第一次 Write 时才开），和算这一块的编号、写文件同时进行。
	// 三个校验值串着算是单线程上传最花时间的一步（64 MiB 约 250 毫秒），摊到几个核上就只剩最慢的那个 md5。
	// Write 返回之前一定等到协程算完这一段，所以调用方拿回缓冲区继续用不会出错，Finish 取结果时也不用再等。
	hashers  []hasher
	stopped  bool
	ctx      context.Context // Stream 传进来的，推给副本节点的流要跟着这次上传一起取消
	push     []*PushState    // 边收边推的节点（见 ReplicateTo）
	mu       sync.Mutex      // 管着 push 里各节点的进度：收数据的协程、等确认的协程、看门狗都会碰
	watching bool            // 看门狗起来了没有
	watch    chan struct{}   // 关上它看门狗就退出
	stop     sync.Once       // watch 只关一次
	specs    []Spec
	paths    []string
	size     int64
	cur      *os.File
	curSum   hash.Hash
	sink     io.Writer
	curLen   int64
	done     bool
}

// hasher 是一个在后台替 Writer 算整对象校验值的协程。in 收到的每一段依次喂给哈希，算完往 done 回一个信号。
type hasher struct {
	h    hash.Hash
	in   chan []byte
	done chan struct{}
}

func newHasher(h hash.Hash) hasher {
	hs := hasher{h: h, in: make(chan []byte), done: make(chan struct{}, 1)}
	go func() {
		for p := range hs.in {
			_, _ = hs.h.Write(p)
			hs.done <- struct{}{}
		}
	}()
	return hs
}

// startHashers 在第一次 Write 时开协程。没有 sha256 可算时只开一个。
func (w *Writer) startHashers() {
	if len(w.hashers) > 0 {
		return
	}
	w.hashers = []hasher{newHasher(w.md5)}
	if w.sha != nil {
		w.hashers = append(w.hashers, newHasher(w.sha))
	}
}

// stopHashers 让协程退出。只有确定没有 Write 在进行时才能调（Finish 和 Abort 都满足）：
// 协程如果还在算最后一段，算完会把信号放进带缓冲的 done，然后看到 in 关了就退出，不会卡住。
func (w *Writer) stopHashers() {
	if w.stopped {
		return
	}
	w.stopped = true
	for _, h := range w.hashers {
		close(h.in)
	}
}

// readBuf 是 Writer 每次从请求体里读多少。默认的 32 KiB 太碎：每读一段都要在协程之间交接一次，
// 一次读大一些，交接的次数就少。
const readBuf = 256 << 10

// bufPool 攒着读缓冲。小对象一个接一个来的时候，每次都新申请 256 KiB 会让垃圾回收忙不过来。
var bufPool = sync.Pool{New: func() any {
	b := make([]byte, readBuf)
	return &b
}}

// NewWriter 开一个写入器。withSHA 为 true 时同时算整个对象的 SHA-256（请求头里带了 x-amz-content-sha256 才需要）。
func (s *Store) NewWriter(withSHA bool) *Writer {
	w := &Writer{s: s, md5: md5.New()}
	if withSHA {
		w.sha = sha256.New()
	}
	return w
}

// Stream 把 r 整个读完并切块。size 是声明的长度，负数表示不知道；声明了就必须不多不少，否则回 ErrIncompleteBody。
// 出错时 Writer 会自己清掉已经写的临时文件。
func (w *Writer) Stream(ctx context.Context, r io.Reader, size int64) (err error) {
	defer func() {
		if err != nil {
			w.Abort()
		}
	}()
	w.ctx = ctx
	src := bufio.NewReaderSize(ctxReader{ctx: ctx, r: r}, readBuf)
	if size < 0 {
		if _, err = io.Copy(w, src); err != nil {
			return incomplete(err)
		}
		return nil
	}
	// 相当于 io.CopyN，只是每次读 readBuf 那么多，而不是默认的 32 KiB。
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp
	for size > 0 {
		n, rerr := src.Read(buf[:min(int64(len(buf)), size)])
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return incomplete(werr)
			}
			size -= int64(n)
		}
		if rerr == io.EOF {
			return ErrIncompleteBody
		}
		if rerr != nil {
			return incomplete(rerr)
		}
	}
	// 声明的长度收满了，再读到字节说明对方多送了（可能多送的字节已经被 src 预读进缓冲，所以从 src 读）。
	// 这一下读不到字节也可能是请求体在收尾时报错（aws-chunked 的尾部签名没带或对不上，就是在最后一片数据之后才发现的），
	// 要原样交出去。
	var probe [1]byte
	if n, perr := src.Read(probe[:]); n > 0 {
		return ErrIncompleteBody
	} else if perr != nil && !errors.Is(perr, io.EOF) {
		return perr
	}
	return nil
}

// ctxReader 每次 Read 之前先看请求是不是已经取消或超时。
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// CallerError 由「已经定好该怎么回给客户端」的错误实现：请求体那一层核验签名、解析分片格式时报的错就是这种。
// Stream 读到这类错误时原样返回，不改写成「数据不完整」。
type CallerError interface{ CallerError() }

// incomplete 把读数据时的错误归类：请求被取消或超时就原样返回（调用方要按这个判断）；
// 请求体自己报的、已经定好该怎么回的错误也原样返回；其余（连接断了之类）一律算数据不完整。
func incomplete(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ce CallerError
	if errors.As(err, &ce) {
		return err
	}
	return ErrIncompleteBody
}

// Write 实现 io.Writer：p 要么全部收下，要么出错。出错之后 Writer 不能再用。
func (w *Writer) Write(p []byte) (int, error) {
	if w.done {
		return 0, errors.New("写入器已经结束")
	}
	total := len(p)
	w.startHashers()
	for _, h := range w.hashers {
		h.in <- p
	}
	// 这一段的缓冲马上要还给调用方，正常也好出错也好，都等协程用完再走。
	defer w.waitHashers()
	for len(p) > 0 {
		if w.cur == nil {
			if err := w.openPart(); err != nil {
				w.done = true
				return 0, err
			}
		}
		n := len(p)
		if room := int64(MaxSize) - w.curLen; int64(n) > room {
			n = int(room)
		}
		if _, err := w.sink.Write(p[:n]); err != nil {
			w.done = true
			return 0, err
		}
		w.pushTo(p[:n])
		w.curLen += int64(n)
		w.size += int64(n)
		p = p[n:]
		if w.curLen == MaxSize {
			if err := w.seal(); err != nil {
				w.done = true
				return 0, err
			}
		}
	}
	return total, nil
}

func (w *Writer) waitHashers() {
	for _, h := range w.hashers {
		<-h.done
	}
}

// openPart 开一个新的临时文件准备收下一块。
func (w *Writer) openPart() error {
	path := filepath.Join(w.s.tmp, "part-"+newName())
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	w.cur = f
	w.curSum = sha256.New()
	w.sink = io.MultiWriter(f, w.curSum)
	w.paths = append(w.paths, path)
	if w.ctx != nil && len(w.push) > 0 {
		w.mu.Lock()
		w.startPushLocked()
		w.mu.Unlock()
	}
	return nil
}

// seal 把写满（或写完）的当前这一块封口：关掉文件、算出编号、记进清单，并告诉副本节点这一块的编号。
// 这一步不落盘。这一块最后是不是留在本机，要到 Place 才知道：留在本机的那时再刷（见 persist），
// 要推给别的节点的，由收的一方落盘——谁都没用上的临时文件就不用白刷一次。
func (w *Writer) seal() error {
	id := hex.EncodeToString(w.curSum.Sum(nil))
	size := w.curLen
	err := w.cur.Close()
	w.cur = nil
	if err != nil {
		return err
	}
	w.specs = append(w.specs, Spec{ID: id, Offset: w.size - size, Size: size})
	w.curLen = 0
	w.finishPush(id, size)
	return nil
}

// Finish 结束写入并交出结果。之后临时文件归调用方处置：Place 会把它们搬进块目录，不要了就 Abort。
func (w *Writer) Finish() (Result, error) {
	if w.done {
		return Result{}, errors.New("写入器已经结束")
	}
	if w.cur != nil && w.curLen > 0 {
		if err := w.seal(); err != nil {
			w.Abort()
			return Result{}, err
		}
	}
	if w.cur != nil {
		// 开了文件但一个字节都没写（只在空内容的边界情况下出现）
		path := w.paths[len(w.paths)-1]
		_ = w.cur.Close()
		_ = os.Remove(path)
		w.paths = w.paths[:len(w.paths)-1]
		w.cur = nil
	}
	w.done = true
	w.stopHashers()
	w.closePush()
	res := Result{Specs: w.specs, Paths: w.paths, Size: w.size, MD5: w.md5.Sum(nil), Pushed: w.push}
	if w.sha != nil {
		res.SHA256 = hex.EncodeToString(w.sha.Sum(nil))
	}
	return res, nil
}

// Abort 放弃这次写入：关掉文件、删掉已经写的临时文件。Finish 或 Stream 出错之后它会自动调用。
func (w *Writer) Abort() {
	w.done = true
	w.stopHashers()
	w.closePush()
	if w.cur != nil {
		_ = w.cur.Close()
		w.cur = nil
	}
	for _, p := range w.paths {
		_ = os.Remove(p)
	}
	w.paths, w.specs = nil, nil
}

// startPush 给还没出错的每个节点开一条流，准备推接下来的一块。要在拿住 w.mu 之后调。
func (w *Writer) startPushLocked() {
	for _, ps := range w.push {
		if ps.err != nil || ps.live != nil {
			continue
		}
		ps.live = w.s.client.OpenStream(w.ctx, ps.node.Addr)
	}
	if !w.watching {
		w.watching = true
		go w.watchdog()
	}
}

// pushTo 把当前这一块刚写的几个字节推给各副本节点。哪个节点写不进去，就把它记成没收成，后面不再推给它。
func (w *Writer) pushTo(p []byte) {
	if len(w.push) == 0 {
		return
	}
	for _, ps := range w.push {
		w.mu.Lock()
		st := ps.live
		w.mu.Unlock()
		if st == nil {
			continue
		}
		if _, err := st.Write(p); err != nil {
			w.failPush(ps, st, err)
		}
	}
}

// failPush 把一个节点记成没收成，并放弃正在推的那条流。
// 这条流如果已经封口、转去等确认了，结果由那边记，这里不动。
func (w *Writer) failPush(ps *PushState, st *Stream, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ps.live != st {
		return
	}
	st.Abort()
	ps.live = nil
	w.failLocked(ps, err)
	w.settleLocked(ps)
}

// failLocked 记下第一次出错的原因。要在拿住 w.mu 之后调。
func (w *Writer) failLocked(ps *PushState, err error) {
	if err == nil || ps.err != nil {
		return
	}
	ps.err = err
	if w.ctx.Err() == nil { // 这次上传本身已经被取消的话，各条流跟着断是正常的，不用记
		w.s.log.Warn("边收边推失败，收完以后改用整块推", "node", ps.node.ID, "err", err)
	}
}

// settleLocked 在这个节点每一块都有了结果时关上 done，等结果的那边才好接着走。
// 所有节点都有了结果，看门狗也就不用再看下去了。要在拿住 w.mu 之后调。
func (w *Writer) settleLocked(ps *PushState) {
	if !ps.closed && ps.live == nil && ps.pending == 0 {
		ps.closed = true
		close(ps.done)
	}
	if !ps.closed {
		return
	}
	for _, o := range w.push {
		if !o.closed {
			return
		}
	}
	w.stop.Do(func() { close(w.watch) })
}

// finishPush 告诉各副本节点这一块完了：报出编号和长度，等它们确认落盘。
// 确认在后台等，这边不等它，接着收下一块。
func (w *Writer) finishPush(id string, size int64) {
	for _, ps := range w.push {
		w.mu.Lock()
		st := ps.live
		if st != nil {
			ps.live = nil
			ps.wait = st
			ps.pending++
		}
		w.mu.Unlock()
		if st == nil {
			continue
		}
		go func() {
			err := st.Finish(id, size)
			w.mu.Lock()
			defer w.mu.Unlock()
			ps.pending--
			if err != nil {
				w.failLocked(ps, err)
			}
			w.settleLocked(ps)
		}()
	}
}

// closePush 是收完（或者不要了）时调的：还在推的流放弃掉，没推过的节点也把结果定下来。
// 已经封口、在等确认的那些流自己会等到一个结果，closePush 不动它们。
func (w *Writer) closePush() {
	if len(w.push) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, ps := range w.push {
		if ps.live != nil {
			ps.live.Abort()
			ps.live = nil
		}
		w.settleLocked(ps)
	}
}

// pushStall 是副本节点多久没有动静（不再收数据，或者报了编号之后迟迟不确认）就不再等它。
// 默认值给正常的大块留足了余量；测试会把它调小。
var (
	pushStall = 30 * time.Second
	watchTick = 5 * time.Second
)

// watchdog 隔一会儿看一眼各条流：对端太久没有动静的，就当它收不下，
// 免得一次上传被一个卡住的节点拖到底——连已经封口、在等确认的流也一样掐掉，不等它的回应。
func (w *Writer) watchdog() {
	t := time.NewTicker(watchTick)
	defer t.Stop()
	for {
		select {
		case <-w.watch:
			return
		case <-t.C:
			for _, ps := range w.push {
				w.mu.Lock()
				if ps.err == nil {
					switch {
					case ps.live != nil && ps.live.idle() > pushStall:
						ps.live.Cancel()
						ps.live = nil
						w.failLocked(ps, errStalled)
						w.settleLocked(ps)
					case ps.pending > 0 && ps.wait.idle() > pushStall:
						// 掐掉这一条；它等的那次请求会带回一个失败，块数会在那边减掉
						ps.wait.Cancel()
						w.failLocked(ps, errStalled)
					}
				}
				w.mu.Unlock()
			}
		}
	}
}

// Place 把刚写好的一份数据存到 nodes 里排在前面的节点上，直到存够 want 份（至少 1 份）。
// 本机排在最前面时优先写本机（临时文件直接改名进块目录，不占第二份空间）；某个节点写失败就换下一个，
// 还差的份数由几个节点同时写、谁先写完算谁。存活节点不够 want 个时，写出几份算几份，一份都没写出来才报错。
// 返回真正存下了这份数据的节点名（按 nodes 里的先后排）；临时文件要么已被搬走，要么已被删除。
//
// 落盘分两步：本机那份先改名进块目录（这时还没落盘），再和推远端同时落盘——本机刷文件，远端收到后自己刷。
// 以前是「本机落完盘 → 再推远端」，两个落盘等待一前一后串着；现在远端在收的时候本机也在刷。
func (s *Store) Place(ctx context.Context, res Result, nodes []Node, want int) ([]string, error) {
	defer func() {
		for _, p := range res.Paths {
			_ = os.Remove(p)
		}
	}()
	if len(res.Specs) == 0 {
		return nil, nil
	}
	if want < 1 {
		want = 1
	}
	moved := make([]bool, len(res.Specs)) // 第 i 块是否已经进了本机块目录
	placed := make([]string, 0, want)
	var lastErr error
	local := false // 本机这一份已经改名落位，只差落盘
	cands := slices.Clone(nodes)
	if len(cands) > 0 && cands[0].ID == s.self {
		// 本机这一份先改名落位。改名失败不算数：各块还在临时目录里，后面的远端照样能推。
		if err := s.moveLocal(res, moved); err != nil {
			lastErr = err
		} else {
			local = true
		}
		cands = cands[1:]
	}

	// attempt 是一个节点写完之后交回来的结果。
	type attempt struct {
		id  string
		err error
	}
	// 边收边推过的节点已经占着名额：每一块都对端确认落盘了才算写好，不用从头再推一遍。
	// 哪个没收成，排到候选名单末尾，用整块推的办法再试一次。
	live := make(map[string]*PushState, len(res.Pushed))
	retried := make(map[string]bool, len(res.Pushed))
	results := make(chan attempt, 2*len(nodes)+2)
	inflight := 0 // 还在写的节点数
	for _, ps := range res.Pushed {
		live[ps.node.ID] = ps
		inflight++
		go func() {
			<-ps.done
			results <- attempt{ps.node.ID, ps.err}
		}()
	}
	cands = slices.DeleteFunc(cands, func(n Node) bool {
		_, ok := live[n.ID]
		return ok
	})
	if local {
		inflight++
		go func() {
			results <- attempt{s.self, s.persist(res, moved)}
		}()
	}
	// 「正在写的 + 已经写好的」占着 want 个名额：有一个写失败了，才轮到下一个候选节点，
	// 所以写出来的份数不会超过 want。
	for next := 0; len(placed) < want; {
		for next < len(cands) && len(placed)+inflight < want {
			n := cands[next]
			next++
			if n.ID == s.self || n.Addr == "" {
				continue
			}
			inflight++
			go func() { results <- attempt{n.ID, s.putOn(ctx, n, res, moved)} }()
		}
		if inflight == 0 {
			break
		}
		a := <-results
		inflight--
		if a.err != nil {
			lastErr = a.err
			if ps, ok := live[a.id]; ok && !retried[a.id] {
				retried[a.id] = true
				cands = append(cands, ps.node)
			}
			continue
		}
		placed = append(placed, a.id)
	}
	if len(placed) == 0 {
		if lastErr == nil {
			lastErr = errors.New("没有可用的节点")
		}
		if ctx.Err() != nil {
			lastErr = ctx.Err()
		}
		return nil, fmt.Errorf("数据块写入失败: %w", lastErr)
	}
	// 谁先写完和谁是候选的先后是两回事：交回去的名单按 nodes 里的顺序排，结果才是确定的
	rank := make(map[string]int, len(nodes))
	for i, n := range nodes {
		rank[n.ID] = i
	}
	sort.Slice(placed, func(a, b int) bool { return rank[placed[a]] < rank[placed[b]] })
	return placed, nil
}

// moveLocal 把各块的临时文件改名进本机块目录（不落盘）。有一块改不了就算失败，前面已经改了名的留着等巡检清。
func (s *Store) moveLocal(res Result, moved []bool) error {
	for i, spec := range res.Specs {
		if _, err := s.Replace(res.Paths[i], spec); err != nil {
			s.log.Warn("写数据块失败", "node", s.self, "chunk", spec.ID, "err", err)
			return err
		}
		moved[i] = true
	}
	return nil
}

// persist 把本机刚落位的各块刷到盘上：先刷文件，再刷所在目录——文件落盘不等于改名这件事也落盘了。
// 各块同时刷，谁也不用等谁。
func (s *Store) persist(res Result, moved []bool) error {
	dirs := make([]string, 0, len(res.Specs))
	seen := make(map[string]bool, len(res.Specs))
	var wg sync.WaitGroup
	errs := make([]error, len(res.Specs))
	for i, spec := range res.Specs {
		if !moved[i] {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = syncFile(s.Path(spec.ID))
		}()
		dir := filepath.Dir(s.Path(spec.ID))
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			s.log.Warn("数据块落盘失败", "node", s.self, "err", err)
			return err
		}
	}
	for _, dir := range dirs {
		if err := syncDir(dir); err != nil {
			s.log.Warn("块目录落盘失败", "dir", dir, "err", err)
			return err
		}
	}
	return nil
}

// putOn 把各块推给另一个节点 n。全部成功才返回 nil。本机那份不归它管（见 moveLocal）。
func (s *Store) putOn(ctx context.Context, n Node, res Result, moved []bool) error {
	// 各块互不相干，同时推：一次上传摊到多条连接上，不用等上一块传完再传下一块。
	// 同时推的块数有上限，免得一个很大的文件（几百块）把连接和磁盘读写一下子占满。
	var wg sync.WaitGroup
	errs := make([]error, len(res.Specs))
	sem := make(chan struct{}, pushParallel)
	for i, spec := range res.Specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = s.client.PutChunk(ctx, n.Addr, spec, s.source(res, i, moved[i]))
			if errs[i] != nil {
				// 客户端已经不等了（取消或断开）的时候，这次上传本来就不会成功，不算故障。
				if ctx.Err() != nil {
					s.log.Debug("写数据块没做完，请求已取消", "node", n.ID, "chunk", spec.ID, "err", errs[i])
				} else {
					s.log.Warn("写数据块失败", "node", n.ID, "chunk", spec.ID, "err", errs[i])
				}
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// source 返回推给别的节点时第 i 块的读出位置：本机已经存下了就读块目录里的正式文件，否则读临时文件。
func (s *Store) source(res Result, i int, moved bool) string {
	if moved {
		return s.Path(res.Specs[i].ID)
	}
	return res.Paths[i]
}
