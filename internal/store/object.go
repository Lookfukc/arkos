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
	"slices"
	"strings"
	"sync"

	"arkos/internal/model"
	"arkos/internal/root"
	"arkos/internal/volume"
)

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
	if size > MaxObjectSize {
		return o, ErrIncompleteBody
	}
	// 配额在提交元数据时还会再查一次（那里是权威的）。这里先查一遍，是为了明显超了的时候不用白传一遍数据。
	if size >= 0 && b.QuotaBytes > 0 {
		if err := e.checkQuota(ctx, bucket, key, b.QuotaBytes, size); err != nil {
			return o, err
		}
	}
	owner := volume.Owner{Bucket: bucket, Key: key}
	res, err := e.receive(ctx, r, size, chk, owner, true)
	if err != nil {
		return o, err
	}
	o.ID = newToken()
	o.Bucket, o.Key, o.Size = bucket, key, res.size
	o.ETag, o.LastModified = res.etag, now()
	freed, err := e.Meta.PutObject(ctx, bucket, key, o, res.runs, res.inline)
	if err != nil {
		e.release(res.runs) // 没提交上：刚写的这几段没人引用了
		return o, err
	}
	e.settled(res.runs)
	e.release(freed)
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
	pend := make([]byte, 0, volume.MaxBlock+readChunk)

	flush := func(block []byte) error {
		if len(block) == 0 {
			return nil
		}
		run, err := e.appendBlock(ctx, block, owner)
		if err != nil {
			e.release(res.runs)
			res.runs = nil
			return err
		}
		res.runs = append(res.runs, run)
		return nil
	}
	// 收下刚读到的 n 个字节：还没进卷就先攒着，攒过内联上限就进卷；进了卷就按块写。
	take := func(n int) error {
		pend = append(pend, scratch[:n]...)
		if len(res.runs) == 0 {
			if res.size <= inlineMax {
				return nil
			}
			if err := flush(pend); err != nil {
				return err
			}
			pend = pend[:0]
			return nil
		}
		for len(pend) >= volume.MaxBlock {
			if err := flush(pend[:volume.MaxBlock]); err != nil {
				return err
			}
			pend = append(pend[:0], pend[volume.MaxBlock:]...)
		}
		return nil
	}
	// done 是流正常读完之后要做的：核对校验值，把剩下的写出去。
	done := func() (*received, error) {
		if err := verifyDigest(dg, chk); err != nil {
			e.release(res.runs)
			return nil, err
		}
		if len(res.runs) == 0 {
			res.inline = append([]byte(nil), pend...)
		} else if err := flush(pend); err != nil {
			return nil, err
		}
		res.etag = hex.EncodeToString(dg.md5.Sum(nil))
		return res, nil
	}
	for {
		want := readChunk
		if size >= 0 {
			if res.size >= size {
				// 声明的长度收满了，还要确认流到此为止：aws-chunked 最后一片的签名排在数据后面，
				// 要再读一下才会去核对（读出来的错误就是签名不对）；读出了别的字节说明请求体比声明的长。
				if _, err := readOnce(r, scratch[:1]); err == nil {
					e.release(res.runs)
					return nil, ErrIncompleteBody
				} else if !errors.Is(err, io.EOF) {
					e.release(res.runs)
					return nil, err
				}
				break
			}
			want = int(min(int64(readChunk), size-res.size))
		}
		n, err := readOnce(r, scratch[:want])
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
			e.release(res.runs)
			return nil, err
		}
		if size >= 0 && res.size < size {
			e.release(res.runs)
			return nil, ErrIncompleteBody
		}
		return done()
	}
	return done()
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
		if st, _ := e.vols.StatsOf(v.ID()); st.Total >= VolumeSize {
			e.sealWriter(ctx)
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
	if err := proposeRoot(ctx, e, root.OpPutVolume, root.VolumeHead{V: model.Volume{
		ID: id, Primary: e.id, Replicas: idsOf(picked), State: model.VolOpen, Created: now(),
	}}, nil); err != nil {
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
