package store

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"arkos/internal/chunk"
)

// Checksum 是写入内容时可选的完整性校验：对应请求里的 Content-MD5 与 x-amz-content-sha256。
type Checksum struct {
	MD5    []byte // Content-MD5 头 base64 解码后的 16 字节
	SHA256 string // x-amz-content-sha256 头的明文十六进制（不是 UNSIGNED-PAYLOAD / STREAMING-*）
}

// PutObject 写入一个对象并登记元数据（同名的旧对象被覆盖）。size 是声明的内容长度，未知传 -1；
// o 里的 ContentType 与 Meta 会原样保存，读取时回传。
//
// 数据先落到本机临时文件并切块，副本写够之后才提交元数据：提交失败时元数据一点没动，
// 刚写的块没人引用，各节点的巡检会清掉。同一份数据之前有人传过、并且每一块都还有活着的副本时，
// 不再写盘，直接引用。
func (e *Engine) PutObject(ctx context.Context, bucket, key string, r io.Reader, size int64, o Object, chk *Checksum) (Object, error) {
	ctx = e.alignOnce(ctx)
	b, err := e.Meta.GetBucket(ctx, bucket)
	if err != nil {
		return o, err
	}
	if err := ValidateObjectKey(key); err != nil {
		return o, err
	}
	// 配额在提交元数据时还会再查一次（那里是权威的）。这里先查一遍，是为了明显超了的时候不用白传一遍数据。
	if size >= 0 && b.QuotaBytes > 0 {
		if err := e.checkQuota(ctx, bucket, key, b.QuotaBytes, size); err != nil {
			return o, err
		}
	}
	res, err := e.receive(ctx, r, size, chk)
	if err != nil {
		return o, err
	}
	o.ID, err = ContentID(specsOf(res))
	if err != nil {
		drop(res)
		return o, err
	}
	o.Bucket, o.Key, o.Size = bucket, key, res.Size
	o.ETag, o.LastModified = hex.EncodeToString(res.MD5), now()
	err = e.commitContent(ctx, res, func(c NewContent) error {
		freed, err := e.Meta.PutObject(ctx, o, c)
		e.enqueueFree(freed)
		return err
	})
	return o, err
}

// checkQuota 是写入前的配额预检：算上「同名的旧对象会被替换掉」，这个桶会不会超。
func (e *Engine) checkQuota(ctx context.Context, bucket, key string, quota, growth int64) error {
	usage, err := e.Meta.BucketUsage(ctx)
	if err != nil {
		return err
	}
	var old int64
	if prev, err := e.Meta.GetObject(ctx, bucket, key); err == nil {
		old = prev.Size
	} else if !errors.Is(err, ErrNoSuchKey) {
		return err
	}
	if used := usage[bucket].Size; used-old+growth > quota {
		return newQuotaError(used, quota, growth-old)
	}
	return nil
}

// GetObject 取对象元数据和数据。返回的读取器由调用方关闭：它按块清单逐块读，
// 本机有副本就读本机，没有（或坏了）就从别的节点拉。
func (e *Engine) GetObject(ctx context.Context, bucket, key string) (Object, *chunk.Reader, error) {
	// 块清单里每一块的副本位置都是单独查的，只在开头对齐这一次
	ctx = e.alignOnce(ctx)
	o, err := e.Meta.GetObject(ctx, bucket, key)
	if err != nil {
		return o, nil, err
	}
	r, err := e.contentReader(ctx, o.ID)
	if err != nil {
		return o, nil, err
	}
	return o, r, nil
}

// contentReader 给一份内容开一个读取器。
func (e *Engine) contentReader(ctx context.Context, content string) (*chunk.Reader, error) {
	refs, err := e.Meta.ContentRef(ctx, content, e.id)
	if err != nil {
		return nil, err
	}
	specs := make([]chunk.Spec, len(refs))
	for i, c := range refs {
		specs[i] = chunk.Spec{ID: c.ID, Offset: c.Offset, Size: c.Size}
	}
	nodes, err := e.Meta.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	addr := make(map[string]string, len(nodes))
	for _, n := range nodes {
		addr[n.ID] = n.Addr
	}
	// 每换一块都重新查副本清单：上一块还在这台机器上，这一块可能刚被控制器挪走了。
	lookup := func(spec chunk.Spec) []chunk.Node {
		ids, err := e.Meta.ChunkNodes(ctx, spec.ID, e.id)
		if err != nil {
			return nil
		}
		out := make([]chunk.Node, 0, len(ids))
		for _, id := range ids {
			if a := addr[id]; a != "" {
				out = append(out, chunk.Node{ID: id, Addr: a})
			}
		}
		return out
	}
	return e.ch.NewReader(ctx, specs, lookup, e.badChunk), nil
}

// badChunk 是读取器的回调：某个副本读不出来或校验不过。把这个副本从名册里摘掉，控制器会从别的副本补回来。
// 同一个「块/节点」三十秒内只处理一次：一次读盘抖动不该变成一次又一次的摘除。
// 万一摘错了也不丢数据——本机那份文件还在，巡检时校验得过会重新登记上。
func (e *Engine) badChunk(id, node string) {
	key := id + "/" + node
	if last, ok := e.bad.Load(key); ok && time.Since(last.(time.Time)) < 30*time.Second {
		return
	}
	e.bad.Store(key, time.Now())
	e.log.Warn("读到一个坏副本，已从名册摘掉，等控制器补回", "chunk", id, "node", node)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.ctx), 5*time.Second)
	defer cancel()
	_ = e.Meta.UnplaceChunk(ctx, id, node)
}

// DeleteObject 删除对象；对象不存在时也返回成功（与 S3 一致）。
func (e *Engine) DeleteObject(ctx context.Context, bucket, key string) error {
	freed, _, err := e.Meta.DeleteObject(ctx, bucket, key)
	e.enqueueFree(freed)
	return err
}

// deleteBatch 是一次提交里最多带几个对象名。S3 的批量删除一次最多一千个，这里分成几次提交，
// 日志的大小和事务的时长都有上限；比起一个对象提交一次，一千个也只要五次往返。
const deleteBatch = 200

// DeleteObjects 批量删除，返回实际删掉的个数。出错时返回出错之前已经删掉的个数。
func (e *Engine) DeleteObjects(ctx context.Context, bucket string, keys []string) (int, error) {
	total := 0
	for len(keys) > 0 {
		n := min(len(keys), deleteBatch)
		c, err := e.Meta.DeleteObjects(ctx, bucket, keys[:n])
		if err != nil {
			return total, err
		}
		total += c
		keys = keys[n:]
	}
	return total, nil
}

// DeletePrefix 递归删除某个前缀下的全部对象（控制台删「目录」用），返回删掉的个数。
func (e *Engine) DeletePrefix(ctx context.Context, bucket, prefix string) (int, error) {
	hi := prefixEnd(prefix)
	total := 0
	for {
		batch, err := e.Meta.ListObjects(ctx, bucket, prefix, true, hi, 500)
		if err != nil {
			return total, err
		}
		if len(batch) == 0 {
			return total, nil
		}
		names := make([]string, len(batch))
		for i, o := range batch {
			names[i] = o.Key
		}
		n, err := e.DeleteObjects(ctx, bucket, names)
		total += n
		if err != nil {
			return total, err
		}
	}
}

// CopyObject 复制对象：只让目标对象引用同一份内容，不搬数据。
// replace 非 nil 时用它的 ContentType 与 Meta 替换原值，否则沿用源对象。
func (e *Engine) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, replace *Object) (Object, error) {
	ctx = e.alignOnce(ctx)
	src, err := e.Meta.GetObject(ctx, srcBucket, srcKey)
	if err != nil {
		return Object{}, err
	}
	if _, err := e.Meta.GetBucket(ctx, dstBucket); err != nil {
		return Object{}, err
	}
	o := Object{
		ID: src.ID, Bucket: dstBucket, Key: dstKey, Size: src.Size, ETag: src.ETag,
		ContentType: src.ContentType, Meta: src.Meta, LastModified: now(),
	}
	if replace != nil {
		o.ContentType, o.Meta = replace.ContentType, replace.Meta
	}
	freed, err := e.Meta.PutObject(ctx, o, NewContent{Reuse: true})
	e.enqueueFree(freed)
	return o, err
}

// ---- 收数据与登记 ----

// receive 把 r 收成切好块的一份数据，顺带核对声明的长度与校验值。任何一项核对不过都删掉临时文件。
func (e *Engine) receive(ctx context.Context, r io.Reader, size int64, chk *Checksum) (chunk.Result, error) {
	w := e.ch.NewWriter(chk != nil && chk.SHA256 != "")
	// 边收边推：收数据的同时把每一块推给副本节点，本机收完时副本也差不多到了，不用先落本机再整份推一遍
	w.ReplicateTo(e.pushTargets(ctx))
	if err := w.Stream(ctx, r, size); err != nil {
		if errors.Is(err, chunk.ErrIncompleteBody) {
			return chunk.Result{}, ErrIncompleteBody
		}
		return chunk.Result{}, err
	}
	res, err := w.Finish()
	if err != nil {
		return chunk.Result{}, err
	}
	if err := verify(res, size, chk); err != nil {
		drop(res)
		return chunk.Result{}, err
	}
	return res, nil
}

// pushTargets 挑出这次上传边收边推的目标：和 placeContent 选节点是同一套规则（按剩余空间排，取够副本数），
// 去掉本机。选不出来（比如元数据集群暂时读不了）就返回空，收完以后由 Place 照常把份数补够。
func (e *Engine) pushTargets(ctx context.Context) []chunk.Node {
	nodes, err := e.pickNodes(ctx)
	if err != nil {
		return nil
	}
	want := min(e.Replicas(), len(nodes))
	out := make([]chunk.Node, 0, want)
	for _, n := range nodes[:want] {
		if n.ID != e.id && n.Addr != "" {
			out = append(out, n)
		}
	}
	return out
}

// verify 核对一份刚收好的数据：声明了长度就要相等，声明了校验值就要对得上。
func verify(res chunk.Result, size int64, chk *Checksum) error {
	if size >= 0 && res.Size != size {
		return ErrIncompleteBody
	}
	if chk == nil {
		return nil
	}
	if len(chk.MD5) > 0 && !bytes.Equal(res.MD5, chk.MD5) {
		return ErrBadDigest
	}
	if chk.SHA256 != "" && !strings.EqualFold(res.SHA256, chk.SHA256) {
		return ErrContentSHA256Mismatch
	}
	return nil
}

// commitContent 把刚收好的一份数据登记进库。
// 去重命中时临时文件先留着：提交的那一刻库里那份恰好被删掉的话（状态机回 ErrContentMismatch），
// 还要靠它们真写一遍再提交一次。
func (e *Engine) commitContent(ctx context.Context, res chunk.Result, save func(NewContent) error) error {
	c, err := e.placeContent(ctx, res, false)
	if err != nil {
		drop(res)
		return err
	}
	err = save(c)
	if errors.Is(err, ErrContentMismatch) && c.Reuse {
		if c, err = e.placeContent(ctx, res, true); err == nil {
			err = save(c)
		}
	}
	drop(res)
	return err
}

// placeContent 决定这份数据怎么进库：库里已经有完好的同一份内容就只引用（Reuse，不写盘），
// 否则把块写到足够的节点上。提交元数据失败时不删刚写的块——
// 可能有同一份数据的另一次上传正在提交、沿用的就是这些文件；没人要的留给巡检清。
func (e *Engine) placeContent(ctx context.Context, res chunk.Result, force bool) (NewContent, error) {
	c := NewContent{Chunks: specsOf(res)}
	if len(c.Chunks) == 0 {
		return c, nil // 空内容没有块
	}
	if !force {
		alive, err := e.contentAlive(ctx, c.Chunks)
		if err != nil {
			return c, err
		}
		if alive {
			c.Reuse = true
			return c, nil
		}
	}
	nodes, err := e.pickNodes(ctx)
	if err != nil {
		return c, err
	}
	want := min(e.Replicas(), len(nodes))
	c.Nodes, err = e.ch.Place(ctx, res, nodes, want)
	if err != nil {
		return c, err
	}
	e.notePlaced(c.Nodes, res.Size)
	c.Nodes = slices.Clone(c.Nodes)
	return c, nil
}

// contentAlive 判断库里那份内容是不是还能直接引用：内容在库里，并且每一块都至少有一个活着的副本。
func (e *Engine) contentAlive(ctx context.Context, cs []ChunkSpec) (bool, error) {
	ids := make([]string, len(cs))
	for i, c := range cs {
		ids[i] = c.ID
	}
	exists, err := e.Meta.ContentExists(ctx, contentHash(ids))
	if err != nil || !exists {
		return false, err
	}
	nodes, err := e.Meta.ListNodes(ctx)
	if err != nil {
		return false, err
	}
	for _, c := range cs {
		placed, err := e.Meta.ChunkNodes(ctx, c.ID, e.id)
		if err != nil {
			return false, err
		}
		if slices.Contains(placed, e.id) && e.ch.Verify(c.ID, c.Size) {
			continue
		}
		if !slices.ContainsFunc(placed, func(id string) bool {
			return slices.ContainsFunc(nodes, func(n Node) bool { return n.ID == id && nodeIsLive(n) })
		}) {
			return false, nil
		}
	}
	return true, nil
}

// specsOf 把数据块清单换成元数据这边的写法。
func specsOf(res chunk.Result) []ChunkSpec {
	cs := make([]ChunkSpec, len(res.Specs))
	for i, s := range res.Specs {
		cs[i] = ChunkSpec{ID: s.ID, Offset: s.Offset, Size: s.Size}
	}
	return cs
}

// drop 删掉一份还没登记的数据的临时文件（核对没过、提交前出错时用）。已经不存在的略过。
func drop(res chunk.Result) {
	for _, p := range res.Paths {
		_ = os.Remove(p)
	}
}
