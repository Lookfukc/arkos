package store

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/objmeta"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/volume"
)

// traceOn：设了环境变量 ARKOS_TRACE 就把每个对象、每一批落盘的各段用时记进日志（查性能用）。
var traceOn = os.Getenv("ARKOS_TRACE") != ""

func ms(d time.Duration) int64 { return d.Milliseconds() }

// ---- 数据怎么写 ----
//
// 不超过 MaxInlineSize 的对象整个存进元数据：写它只要一轮共识。
// 比它大的按 MaxBlockSize 切开，一块一块追加进卷。本机是卷的主副本时自己写、同时推给其它副本；
// 不是主副本的节点收到的请求直接交给主副本那一端去写（见 routeToPrimary）。
//
// 数据全部写到卷里之后才提交元数据。提交没成功，刚写的那几段没人引用，各节点按作废清单自己清掉。

// received 是刚收完的一份数据。
const readChunk = 1 << 20

var scratchPool = sync.Pool{New: func() any {
	b := make([]byte, readChunk)
	return &b
}}

// digest 边收边算校验值。
type digest struct {
	md5, sha hash.Hash
}

func (d *digest) write(b []byte) {
	_, _ = d.md5.Write(b)
	if d.sha != nil {
		_, _ = d.sha.Write(b)
	}
}

// received 是刚收完的一份数据。
type received struct {
	runs   []model.Run // 进了卷的那几段
	inline []byte      // 没进卷的那一份数据
	size   int64
	etag   string
	wait   time.Duration // 等卷落盘一共花了多久
	readNs int64         // 读请求体花的时间（查性能用，下面几个都是）
	slotNs int64         // 交块的时候等空位花的时间
	tailNs int64         // 收完了等最后几块落盘花的时间
}

// release 通知各节点：这几段数据没人要了。
func (e *Engine) release(runs []model.Run) {
	for _, r := range runs {
		e.endWrite(r.Vol)
	}
	if len(runs) == 0 {
		return
	}
	select {
	case e.voidq <- runs:
	default:
		e.sendVoid(e.ctx, runs) // 队列满了就当场发，不丢
	}
}

// settled 说明这几段的元数据已经提交了：它们所在的卷不再有「写了还没登记」的数据。
func (e *Engine) settled(runs []model.Run) {
	for _, r := range runs {
		e.endWrite(r.Vol)
	}
}

// PutObject 写入一个对象并登记元数据（同名的旧对象被覆盖）。size 是声明的内容长度，未知传 -1；
// o 里的 ContentType 与 Meta 会原样保存，读取时回传。
func (e *Engine) PutObject(ctx context.Context, bucket, key string, r io.Reader, size int64, o Object, chk *Checksum) (Object, error) {
	return e.PutObjectIf(ctx, bucket, key, r, size, o, chk, nil)
}

// PutObjectIf 写入一个对象，cond 是写入条件（If-Match、If-None-Match 的原样内容），nil 表示不设条件。
// 条件在提交元数据的时候判断：条件不成立什么都不写，回 ErrPreconditionFailed 或 ErrConditionalRequestConflict；
// 同名的旧对象原样留着。
func (e *Engine) PutObjectIf(ctx context.Context, bucket, key string, r io.Reader, size int64, o Object, chk *Checksum, cond *WriteCond) (Object, error) {
	if err := e.refuseLeaving(); err != nil {
		return Object{}, err
	}
	ctx = e.Barrier(ctx)
	b, err := e.Meta.GetBucket(ctx, bucket)
	if err != nil {
		return o, err
	}
	if err := ValidateObjectKey(key); err != nil {
		return o, err
	}
	if cond != nil {
		// 先按现在读到的对象看一眼，条件明显不成立就不用白收一遍数据；提交的时候还会再判断一次。
		cur, _, _, _, err := e.Meta.GetObject(ctx, bucket, key)
		if err != nil && !errors.Is(err, ErrNoSuchKey) {
			return o, err
		}
		if err := objmeta.CheckWriteCond(*cond, cur); err != nil {
			return o, err
		}
	}
	if size > MaxObjectSize {
		return o, ErrIncompleteBody
	}
	// 配额在提交元数据时还会再查一次（那里是权威的）。这里先查一遍，是为了明显超了的时候不用白传一遍数据。
	if size >= 0 && b.QuotaBytes > 0 {
		if err := e.checkQuota(ctx, bucket, key, b.QuotaBytes, size); err != nil {
			return o, err
		}
	}
	if size != 0 {
		if err := e.checkDiskRoom(); err != nil {
			return o, err
		}
	}
	owner := volume.Owner{Bucket: bucket, Key: key}
	t0 := time.Now()
	res, err := e.receive(ctx, r, size, chk, owner, true)
	t1 := time.Now()
	if err != nil {
		return o, err
	}
	o.ID = newToken()
	o.Bucket, o.Key, o.Size = bucket, key, res.size
	o.ETag, o.LastModified = res.etag, now()
	if err := e.mayReference(ctx, res.runs); err != nil {
		e.release(res.runs)
		return o, err
	}
	freed, err := e.Meta.PutObject(ctx, bucket, key, o, res.runs, res.inline, cond)
	if err != nil {
		e.release(res.runs) // 没提交上：刚写的这几段没人引用了
		return o, err
	}
	e.settled(res.runs)
	e.release(freed)
	if traceOn {
		e.log.Info("写对象各段用时", "桶", bucket, "对象", key, "字节", res.size, "收数据毫秒", ms(t1.Sub(t0)),
			"读请求体毫秒", res.readNs/1e6, "等空位毫秒", res.slotNs/1e6, "等收尾毫秒", res.tailNs/1e6,
			"其中等卷毫秒", ms(res.wait), "提交毫秒", ms(time.Since(t1)))
	}
	return o, nil
}

// checkQuota 是写入前的配额预检：算上「同名的旧对象会被替换掉」，这个桶会不会超。
func (e *Engine) checkQuota(ctx context.Context, bucket, key string, quota, growth int64) error {
	usage, err := e.Meta.BucketUsage(ctx)
	if err != nil {
		return err
	}
	var old int64
	if prev, _, _, ok, err := e.Meta.GetObject(ctx, bucket, key); err == nil && ok {
		old = prev.Size
	} else if err != nil && !errors.Is(err, ErrNoSuchKey) {
		return err
	}
	if used := usage[bucket].Size; used-old+growth > quota {
		return model.NewQuotaError(used, quota, growth-old)
	}
	return nil
}

// receive 把请求体收完：算校验值、超过内联上限的切块进卷。allowInline 为假时一律进卷（分片就是这样）。
// 一块满了就交给别人写进卷，这边不等它落盘、接着收下一块；收完了再等它们都落盘（见 blockSink）。
func (e *Engine) receive(ctx context.Context, r io.Reader, size int64, chk *Checksum, owner volume.Owner, allowInline bool) (*received, error) {
	res := &received{}
	inlineMax := int64(0)
	if allowInline {
		inlineMax = MaxInlineSize
	}
	dg := &digest{md5: md5.New()}
	if chk != nil && chk.SHA256 != "" {
		dg.sha = sha256.New()
	}
	sp := scratchPool.Get().(*[]byte)
	scratch := *sp
	defer scratchPool.Put(sp)
	// 已知不大的对象用小块缓冲，攒齐了一次写进卷；再大的（或者不知道多大）按 MaxBlock 一块一块来。
	pool := bigBlocks
	if size >= 0 && size <= smallBlock {
		pool = smallBlocks
	}
	cur := pool.get()
	pend := *cur
	sink := &blockSink{ctx: ctx, e: e, owner: owner}
	ok := false
	defer func() {
		if runs, _ := sink.wait(); !ok {
			e.release(runs)
		}
		pool.put(cur)
	}()

	take := func(n int) error {
		pend = append(pend, scratch[:n]...)
		if !sink.started() && (res.size <= inlineMax || pool == smallBlocks) {
			// 还不知道要不要进卷（没过内联上限），或者已知是小对象：先攒着，最后一起定。
			return nil
		}
		for len(pend) >= volume.MaxBlock {
			// 先把多出来的挪到新的一块上，旧的那块才能交出去（交出去之后随时可能被写完还回池子）。
			nx := pool.get()
			*nx = append((*nx)[:0], pend[volume.MaxBlock:]...)
			*cur = pend
			t := time.Now()
			err := sink.add(pool, cur)
			res.slotNs += int64(time.Since(t))
			if err != nil {
				pool.put(nx)
				return err
			}
			cur = nx
			pend = *cur
		}
		return nil
	}
	for {
		want := readChunk
		if size >= 0 {
			if res.size >= size {
				// 声明的长度收满了，还要确认流到此为止：aws-chunked 最后一片的签名排在数据后面，
				// 要再读一下才会去核对（读出来的错误就是签名不对）；读出了别的字节说明请求体比声明的长。
				if _, err := readOnce(r, scratch[:1]); err == nil {
					return nil, ErrIncompleteBody
				} else if !errors.Is(err, io.EOF) {
					return nil, err
				}
				break
			}
			want = int(min(int64(readChunk), size-res.size))
		}
		t := time.Now()
		n, err := readOnce(r, scratch[:want])
		res.readNs += int64(time.Since(t))
		dg.write(scratch[:n])
		res.size += int64(n)
		if err := take(n); err != nil {
			return nil, err
		}
		if err == nil {
			continue
		}
		// 读不下去了。不能只看是不是 EOF：解码器会把最后一段数据和「这一片的签名不对」一起交回来。
		if !errors.Is(err, io.EOF) {
			return nil, err
		}
		if size >= 0 && res.size < size {
			return nil, ErrIncompleteBody
		}
		break
	}
	if err := verifyDigest(dg, chk); err != nil {
		return nil, err
	}
	tw := time.Now()
	runs, err := sink.wait()
	res.tailNs = int64(time.Since(tw))
	if err != nil {
		e.release(runs)
		return nil, err
	}
	res.runs = runs
	if len(res.runs) == 0 && res.size <= inlineMax {
		res.inline = append([]byte(nil), pend...)
	} else if len(pend) > 0 {
		start := time.Now()
		run, err := e.appendBlock(ctx, pend, owner)
		res.wait += time.Since(start)
		if err != nil {
			e.release(res.runs)
			res.runs = nil
			return nil, err
		}
		res.runs = append(res.runs, run)
	}
	res.etag = hex.EncodeToString(dg.md5.Sum(nil))
	ok = true
	return res, nil
}

// smallBlock：已知不超过它的对象用小块缓冲。
const smallBlock = 2 << 20

// blockPool 是一摞一样大的缓冲，进卷的数据从这里拿，写完还回来，不用每个请求都重新开、清零。
type blockPool struct {
	n int
	p sync.Pool
}

func newBlockPool(n int) *blockPool {
	return &blockPool{n: n, p: sync.Pool{New: func() any {
		b := make([]byte, 0, n)
		return &b
	}}}
}

func (p *blockPool) get() *[]byte  { return p.p.Get().(*[]byte) }
func (p *blockPool) put(b *[]byte) { *b = (*b)[:0]; p.p.Put(b) }

var (
	bigBlocks   = newBlockPool(volume.MaxBlock + readChunk)
	smallBlocks = newBlockPool(smallBlock + readChunk)
)

// maxBlocksInFlight 是一个请求最多同时有几块在写进卷。写进卷比收数据慢的时候，收数据的一方在这里等着，
// 这样一个请求占的缓冲有上限。给到四块（32 MiB）是为了让单个大对象的上传也能把一批攒满：
// 只给两块的话，卷里每一批只有一块，一块就得等上一块落完，单个客户端传大对象快不起来。
// （试过 16 块：大对象的吞吐没变，白占四倍的缓冲。）
const maxBlocksInFlight = 4

// blockBudget 是整台机器同时在往卷里写的块数的上限（每块 8 MiB，最多占半 GB 内存）。
// 并发的大对象上传很多的时候，大家在这里排队，谁也不会把内存吃光。
var blockBudget = make(chan struct{}, 64)

// blockSink 替一个请求把满块写进卷：add 一块就起一个协程去写，不等它落盘；wait 等全部落盘，按次序给出落在哪。
type blockSink struct {
	ctx   context.Context
	e     *Engine
	owner volume.Owner
	slots chan struct{} // 同时在写的块数
	wg    sync.WaitGroup
	going []*blockJob // 每块一个，只由收数据的协程往后加，写完之后才读
	done  bool
	runs  []model.Run
	err   error
}

type blockJob struct {
	run model.Run
	err error
}

// started：是不是已经有块在写了（或者已经写完了）。
func (s *blockSink) started() bool { return len(s.going) > 0 }

// take 拿一个名额：先拿全机的，再拿本请求的；拿不到就等，请求取消了就把缓冲还回去报错。
func (s *blockSink) take(pool *blockPool, blk *[]byte) error {
	if s.slots == nil {
		s.slots = make(chan struct{}, maxBlocksInFlight)
	}
	select {
	case blockBudget <- struct{}{}:
	case <-s.ctx.Done():
		pool.put(blk)
		return s.ctx.Err()
	}
	select {
	case s.slots <- struct{}{}:
		return nil
	case <-s.ctx.Done():
		<-blockBudget
		pool.put(blk)
		return s.ctx.Err()
	}
}

// give 归还一个名额。
func (s *blockSink) give() {
	<-s.slots
	<-blockBudget
}

// add 交出一块：blk 指着的那块缓冲归 add，写完自动还回 pool。
func (s *blockSink) add(pool *blockPool, blk *[]byte) error {
	if err := s.take(pool, blk); err != nil {
		return err
	}
	s.going = append(s.going, &blockJob{})
	job := s.going[len(s.going)-1]
	data := (*blk)[:volume.MaxBlock]
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		job.run, job.err = s.e.appendBlock(s.ctx, data, s.owner)
		pool.put(blk)
		s.give()
	}()
	return nil
}

// wait 等交出去的块都落盘，按次序给出落在哪。中途有错的回第一个错，写成了的也一并给出（调用方拿去作废）。
// 调几次都只是第一次在等。
func (s *blockSink) wait() ([]model.Run, error) {
	if s.done {
		return s.runs, s.err
	}
	s.wg.Wait()
	s.done = true
	for _, j := range s.going {
		if j.err != nil && s.err == nil {
			s.err = j.err
		}
		if j.err == nil {
			s.runs = append(s.runs, j.run)
		}
	}
	return s.runs, s.err
}

// readOnce 读一次。有的解码器会先交回 (0, nil)，这种就再要一次，要不到几次当作读不动了。
func readOnce(r io.Reader, p []byte) (int, error) {
	for range 8 {
		n, err := r.Read(p)
		if n > 0 || err != nil {
			return n, err
		}
	}
	return 0, io.ErrNoProgress
}

func verifyDigest(dg *digest, chk *Checksum) error {
	if chk == nil {
		return nil
	}
	if len(chk.MD5) > 0 && !strings.EqualFold(hex.EncodeToString(dg.md5.Sum(nil)), hex.EncodeToString(chk.MD5)) {
		return ErrBadDigest
	}
	if chk.SHA256 != "" && dg.sha != nil && !strings.EqualFold(hex.EncodeToString(dg.sha.Sum(nil)), chk.SHA256) {
		return ErrContentSHA256Mismatch
	}
	if chk.Verify != nil {
		return chk.Verify()
	}
	return nil
}

// ---- 卷 ----

// appendBlock 往一个打开的卷里追加一块。写不进去（副本跟不上、卷写满了）就封掉它换一个。
func (e *Engine) appendBlock(ctx context.Context, data []byte, owner volume.Owner) (model.Run, error) {
	for range 3 {
		v, reps, err := e.writer(ctx)
		if err != nil {
			return model.Run{}, err
		}
		if v.Length() >= VolumeSize {
			e.sealWriter(ctx)
			continue
		}
		ok, err := e.mayAppend(ctx, v.ID())
		if err != nil {
			return model.Run{}, err
		}
		if !ok {
			// 卷表里它已经不是本机在写的卷了：别的节点把它封了口。放下它换一个，不去替别人再封一遍。
			e.dropWriter(v.ID())
			continue
		}
		run, _, err := e.vols.Append(ctx, v.ID(), reps, data)
		if err != nil {
			e.log.Warn("往卷里写失败，换一个卷再试", "vol", v.ID(), "err", err)
			e.sealWriter(ctx)
			continue
		}
		e.noteIndex(v.ID(), run, owner)
		e.beginWrite(v.ID())
		return run, nil
	}
	return model.Run{}, fmt.Errorf("%w: 连续三个卷都写不进去", ErrUnavailable)
}

// writer 给出本机现在往里写的那个卷。没有就新建一个：主副本是本机，副本落在当前在线、卷占空间最少的节点上。
func (e *Engine) writer(ctx context.Context) (*volume.Vol, []string, error) {
	e.wmu.Lock()
	defer e.wmu.Unlock()
	if e.wvol != nil {
		return e.wvol, e.wreps, nil
	}
	nodes, err := e.onlineNodes(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !slices.ContainsFunc(nodes, func(n model.Node) bool { return n.ID == e.id }) {
		return nil, nil, fmt.Errorf("%w: 本机不在名册里", ErrUnavailable)
	}
	picked := make([]model.Node, 0, min(e.Replicas(), len(nodes)))
	picked = append(picked, model.Node{ID: e.id, Addr: e.InternalAddr()})
	picked = append(picked, pickNodes(nodes, []string{e.id}, min(e.Replicas(), len(nodes))-1)...)
	id := volume.NewID(e.id)
	if err := e.vols.Create(id); err != nil {
		return nil, nil, err
	}
	e.log.Info("新建了一个卷", "vol", id, "replicas", strings.Join(idsOf(picked), ","))
	row := model.Volume{ID: id, Primary: e.id, Replicas: idsOf(picked), State: model.VolOpen, Created: now()}
	if err := proposeRoot(ctx, e, root.OpPutVolume, root.VolumeHead{V: row}, nil); err != nil {
		// 没记上不等于没生效：命令可能已经提交、只是回包没等到。名单里确实没有它才删文件，
		// 不然会出现「名单里有这个卷、哪个节点都没有它的文件」。拿不准就留着，巡检会清掉名单外的卷。
		if _, ok, terr := e.volumeInfo(ctx, id); terr == nil && !ok {
			_ = e.vols.Remove(id)
		}
		return nil, nil, err
	}
	v, ok := e.vols.Get(id)
	if !ok {
		return nil, nil, fmt.Errorf("%w: 新建的卷没有打开", ErrUnavailable)
	}
	reps := addrsOf(picked[1:]) // 排头是本机自己，不用再给自己推一遍
	e.wvol, e.wreps = v, reps
	e.noteVolume(row)
	return v, reps, nil
}

func idsOf(ns []model.Node) []string {
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		out = append(out, n.ID)
	}
	return out
}

func addrsOf(ns []model.Node) []string {
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		out = append(out, n.Addr)
	}
	return out
}

// sealWriter 忘掉现在写的这个卷，并把它封口（控制循环会补做，这里先记下来）。
func (e *Engine) sealWriter(ctx context.Context) {
	e.wmu.Lock()
	old := e.wvol
	e.wvol, e.wreps = nil, nil
	e.wmu.Unlock()
	if old != nil {
		e.markSeal(old.ID())
	}
}

// dropWriter 忘掉现在写的这个卷，不去改它的记录：卷表里它已经不是本机在写的卷了，轮不到本机来封口。
func (e *Engine) dropWriter(id string) {
	e.wmu.Lock()
	if e.wvol != nil && e.wvol.ID() == id {
		e.wvol, e.wreps = nil, nil
	}
	e.wmu.Unlock()
}
