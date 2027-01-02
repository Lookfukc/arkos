package store

import (
	"context"
	"io"

	"github.com/Lookfukc/arkos/internal/volume"
)

// ---- 删除 ----
//
// 删一个对象只是元数据里的一步（一条日志）；它原来占着的数据段由收到这条日志的节点各自作废。
// 发起删除的那个节点在这里补发一次作废通知，别的节点哪怕当时没在线，事后核对存活时也会发现。

// DeleteObject 删除一个对象。对象本来就不在也算成功。
func (e *Engine) DeleteObject(ctx context.Context, bucket, key string) error {
	ctx = e.Barrier(ctx)
	if err := ValidateObjectKey(key); err != nil {
		return err
	}
	freed, _, err := e.Meta.DeleteObject(ctx, bucket, key)
	e.release(freed)
	return err
}

// deleteBatch 是一次提交里最多删多少个对象。
const deleteBatch = 200

// DeleteObjects 删除一批对象（对象不在的跳过），返回删掉的个数。整批一次提交，比逐个删快得多。
// 中途出错时返回已经删掉的个数和错误，剩下的由调用方决定怎么办。
func (e *Engine) DeleteObjects(ctx context.Context, bucket string, keys []string) (int, error) {
	ctx = e.Barrier(ctx)
	total := 0
	for len(keys) > total {
		end := min(len(keys), total+deleteBatch)
		n, freed, err := e.Meta.DeleteObjects(ctx, bucket, keys[total:end])
		e.release(freed)
		total += n
		if err != nil {
			return total, err
		}
		if end == len(keys) {
			break
		}
	}
	return total, nil
}

// DeletePrefix 删除一个前缀下的全部对象，返回删掉的个数。
func (e *Engine) DeletePrefix(ctx context.Context, bucket, prefix string) (int, error) {
	ctx = e.Barrier(ctx)
	total := 0
	token := ""
	for {
		res, err := e.Meta.ListObjects(ctx, bucket, prefix, "", "", token, 500)
		if err != nil {
			return total, err
		}
		names := make([]string, len(res.Objects))
		for i := range res.Objects {
			names[i] = res.Objects[i].Key
		}
		n, err := e.DeleteObjects(ctx, bucket, names)
		total += n
		if err != nil {
			return total, err
		}
		if !res.Truncated {
			return total, nil
		}
		if n == 0 {
			// 一页都没删掉（列出来的东西删不动），再翻页也是原地打转
			return total, nil
		}
		token = res.NextToken
	}
}

// DeleteBucketForce 把一个桶连同里面的东西一起删掉。
func (e *Engine) DeleteBucketForce(ctx context.Context, bucket string) error {
	ctx = e.Barrier(ctx)
	if _, err := e.Meta.GetBucket(ctx, bucket); err != nil {
		return err
	}
	for {
		uploads, err := e.Meta.ListUploads(ctx, bucket, "")
		if err != nil {
			return err
		}
		for i := range uploads {
			if _, err := e.Meta.AbortUpload(ctx, uploads[i]); err != nil {
				return err
			}
		}
		if _, err := e.DeletePrefix(ctx, bucket, ""); err != nil {
			return err
		}
		// 翻页列目录的时候可能还有新东西写进来：确认空了才删桶
		res, err := e.Meta.ListObjects(ctx, bucket, "", "", "", "", 1)
		if err != nil {
			return err
		}
		if len(res.Objects) == 0 {
			break
		}
	}
	return e.Meta.DeleteBucket(ctx, bucket)
}

// CopyObject 复制一个对象：数据真的再写一份。replace 非空时用它给的内容类型和元数据，否则照抄源对象。
func (e *Engine) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, replace *Object) (Object, error) {
	return e.CopyObjectIf(ctx, srcBucket, srcKey, dstBucket, dstKey, replace, nil)
}

// CopyObjectIf 复制一个对象，cond 是目标位置上的写入条件，含义同 PutObjectIf。
func (e *Engine) CopyObjectIf(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, replace *Object, cond *WriteCond) (Object, error) {
	ctx = e.Barrier(ctx)
	src, data, err := e.GetObject(ctx, srcBucket, srcKey)
	if err != nil {
		return Object{}, err
	}
	defer data.Close()
	o := Object{ContentType: src.ContentType, Meta: src.Meta}
	if replace != nil {
		o.ContentType, o.Meta = replace.ContentType, replace.Meta
	}
	if o.Meta == nil {
		o.Meta = map[string]string{}
	}
	return e.PutObjectIf(ctx, dstBucket, dstKey, data, src.Size, o, nil, cond)
}

// ---- 分片上传 ----
//
// 分片的数据一律进卷（每个分片是它自己的几段）。合并的时候元数据里把各分片的段接起来就是对象，不用搬数据。

// NewMultipartUpload 开始一次分片上传，返回上传号。
func (e *Engine) NewMultipartUpload(ctx context.Context, bucket, key, contentType string, meta map[string]string) (string, error) {
	ctx = e.Barrier(ctx)
	if _, err := e.Meta.GetBucket(ctx, bucket); err != nil {
		return "", err
	}
	if err := ValidateObjectKey(key); err != nil {
		return "", err
	}
	id := newToken()
	u, err := e.Meta.NewUpload(ctx, Upload{ID: id, Bucket: bucket, Key: key, ContentType: contentType, Meta: meta, Initiated: now(), Touched: now()})
	return u.ID, err
}

// PutPart 上传一个分片。
func (e *Engine) PutPart(ctx context.Context, uploadID string, n int, r io.Reader, size int64, chk *Checksum) (Part, error) {
	if err := e.refuseLeaving(); err != nil {
		return Part{}, err
	}
	ctx = e.Barrier(ctx)
	if n < 1 || n > MaxParts {
		return Part{}, ErrInvalidArgument
	}
	if size > MaxObjectSize {
		return Part{}, ErrIncompleteBody
	}
	u, err := e.Meta.GetUpload(ctx, uploadID)
	if err != nil {
		return Part{}, err
	}
	if size != 0 {
		if err := e.checkDiskRoom(); err != nil {
			return Part{}, err
		}
	}
	owner := volume.Owner{Bucket: u.Bucket, Key: u.Key, Upload: u.ID, Part: n}
	res, err := e.receive(ctx, r, size, chk, owner, false)
	if err != nil {
		return Part{}, err
	}
	p := Part{UploadID: uploadID, PartNumber: n, Size: res.size, ETag: res.etag, LastModified: now()}
	if err := e.mayReference(ctx, res.runs); err != nil {
		e.release(res.runs)
		return Part{}, err
	}
	saved, freed, err := e.Meta.PutPart(ctx, u, n, p.Size, p.ETag, res.runs, nil)
	if err != nil {
		e.release(res.runs)
		return Part{}, err
	}
	e.settled(res.runs)
	e.release(freed)
	return saved, nil
}

// ListParts 列出一次上传已经传好的分片（按分片号排）。
func (e *Engine) ListParts(ctx context.Context, uploadID string) ([]Part, error) {
	ctx = e.Barrier(ctx)
	u, err := e.Meta.GetUpload(ctx, uploadID)
	if err != nil {
		return nil, err
	}
	parts, _, err := e.Meta.ListParts(ctx, u)
	return parts, err
}

// AbortMultipartUpload 放弃一次分片上传。上传已经不在也算成功。
func (e *Engine) AbortMultipartUpload(ctx context.Context, uploadID string) error {
	ctx = e.Barrier(ctx)
	u, err := e.Meta.GetUpload(ctx, uploadID)
	if err != nil {
		return err
	}
	freed, err := e.Meta.AbortUpload(ctx, u)
	e.release(freed)
	return err
}

// CompleteMultipartUpload 把分片合成一个对象。numbers 是要用的分片号，必须从小到大。
// 除了最后一片，每一片至少 MinPartSize。
func (e *Engine) CompleteMultipartUpload(ctx context.Context, uploadID string, numbers []int) (Object, error) {
	ctx = e.Barrier(ctx)
	if len(numbers) == 0 || len(numbers) > MaxParts {
		return Object{}, ErrInvalidArgument
	}
	u, err := e.Meta.GetUpload(ctx, uploadID)
	if err != nil {
		return Object{}, err
	}
	stored, partRuns, err := e.Meta.ListParts(ctx, u)
	if err != nil {
		return Object{}, err
	}
	have := make(map[int]Part, len(stored))
	for _, p := range stored {
		have[p.PartNumber] = p
	}
	chosen := make([]Part, 0, len(numbers))
	for i, n := range numbers {
		switch {
		case n < 1 || n > MaxParts:
			return Object{}, ErrInvalidArgument
		case i > 0 && n <= numbers[i-1]:
			return Object{}, ErrInvalidPartOrder
		}
		p, ok := have[n]
		if !ok {
			return Object{}, ErrInvalidPart
		}
		chosen = append(chosen, p)
	}
	// 各分片的数据段是早先写下的：它们所在的卷这会儿可能已经在压实，合并出来的对象不能再指着它。
	if err := e.mayReference(ctx, partRuns); err != nil {
		return Object{}, err
	}
	o, freed, err := e.Meta.CompleteUpload(ctx, u, chosen, "", nil)
	e.release(freed)
	return o, err
}

// volumeReplicas 给出一个卷除本机以外的副本地址（读数据的时候本机没有就从这些节点读）。
// 在线的排前面：刚掉线的节点可能还在名单里，先问它会白等一次连接超时。卷查不到就给空的。
func (e *Engine) volumeReplicas(ctx context.Context, vol string) ([]string, error) {
	nodes, err := e.nodeTable(ctx)
	if err != nil {
		return nil, err
	}
	v, ok, err := e.volumeInfo(ctx, vol)
	if err != nil || !ok {
		return nil, err
	}
	var out, late []string
	for _, id := range v.Replicas {
		n, known := nodes[id]
		if !known || id == e.id || n.Addr == "" {
			continue
		}
		if e.alive(n) {
			out = append(out, n.Addr)
		} else {
			late = append(late, n.Addr)
		}
	}
	return append(out, late...), nil
}
