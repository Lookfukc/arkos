package store

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/objmeta"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
)

// 这个文件里的数据在对象分区上：桶的配额和用量、对象、分片上传。桶本身（名字、公开读）在根分区。

// BucketArgs 是对象分区上读操作的参数：桶编号，加上各个操作各自要用的那几项。
type BucketArgs struct {
	B         uint64 `json:"b"`
	Key       string `json:"k,omitempty"`
	Prefix    string `json:"p,omitempty"`
	Delimiter string `json:"d,omitempty"`
	After     string `json:"a,omitempty"`
	Token     string `json:"t,omitempty"`
	Limit     int    `json:"n,omitempty"`
	Upload    string `json:"u,omitempty"`
	Prefixes  string `json:"ps,omitempty"` // 若干个前缀，用 0 隔开（对象名里没有 0）
}

// objView 是一个对象读出来的样子。
type objView struct {
	Object model.Object `json:"o"`
	Runs   []model.Run  `json:"r,omitempty"`
	Inline []byte       `json:"d,omitempty"`
}

// objReader 登记一个对象分区上的读：这个桶要落在被读的那个分区的范围里才读；
// 不在（刚分裂过、调用方手里的分区表还是旧的）就回 ErrMoved，让它重查分区表再来。
func objReader[R any](op string, fn func(*shard.Reader, *BucketArgs) (R, bool, error)) {
	readers[op] = func(r *shard.Reader, raw json.RawMessage) (any, bool, error) {
		var a BucketArgs
		if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &a) != nil {
			return nil, false, model.ErrInvalidArgument
		}
		if !r.Covers(objmeta.UsageKey(a.B)) {
			return nil, false, model.ErrMoved
		}
		return fn(r, &a)
	}
}

// queryObject 在管着这个桶的对象分区上读。分区表过期（ErrMoved）就重查再来，和写入那边一样：
// 最多等 movedWait，还是归别的分区管就回 ErrSplitting（503）。
func queryObject[R any](ctx context.Context, e *Engine, bid uint64, op string, args *BucketArgs) (R, bool, error) {
	var zero R
	var v R
	var ok bool
	var err error
	deadline := time.Now().Add(e.movedWait)
	for {
		var s model.Shard
		if s, err = e.bucketShardWait(ctx, bid); err != nil {
			return zero, false, err
		}
		v, ok, err = query[BucketArgs, R](ctx, e, shardID(s), op, args)
		if !errors.Is(err, model.ErrMoved) {
			return v, ok, err
		}
		e.forgetShards()
		if err = e.waitForMove(ctx, deadline); err != nil {
			return zero, false, err
		}
	}
}

// bucketRef 是「一个桶在哪个对象分区上」，一次查好，后面读写都用它。
type bucketRef struct {
	b   model.Bucket
	sid uint64
}

func (m *meta) bucket(ctx context.Context, name string) (bucketRef, error) {
	var ref bucketRef
	b, err := get[NameArgs, model.Bucket](ctx, m.e, "GetBucket", &NameArgs{ID: name})
	if err != nil {
		return ref, err
	}
	ref.b = b
	s, err := m.e.bucketShardWait(ctx, b.ID)
	if err != nil {
		return ref, err
	}
	ref.sid = shardID(s)
	return ref, nil
}

// write 往这个桶所在的对象分区提交一条命令，等到它生效。「状态机说不行」也当作错误返回。
func (m *meta) write(ctx context.Context, ref bucketRef, op uint32, head any, data []byte) (*model.Outcome, error) {
	out, err := m.e.objectOp(ctx, ref.b.ID, func(uint64) (model.Command, error) { return newCommand(op, head, data) })
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, model.ErrUnavailable
	}
	return out, out.ToError()
}

func value[T any](out *model.Outcome, v *T) {
	if out != nil {
		_ = out.Value(v)
	}
}

// ---- 桶 ----

func (m *meta) InsertBucket(ctx context.Context, b Bucket) error {
	// 桶编号用随机的 48 位数：对象分区按桶编号分范围，编号分散，桶才不会都挤在同一个分区里。
	var pick error
	for range 8 {
		var buf [8]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return err
		}
		b.ID = binary.LittleEndian.Uint64(buf[:]) & ((1 << 48) - 1)
		_, taken, err := query[IDArgs, model.Bucket](ctx, m.e, shard.Root, "FindBucket", &IDArgs{ID: int64(b.ID)})
		pick = err
		if err != nil {
			break
		}
		if !taken {
			pick = nil
			break
		}
	}
	if pick != nil {
		return pick
	}
	if err := proposeRoot(ctx, m.e, root.OpCreateBucket, root.BucketHead{B: b}, nil); err != nil {
		return err
	}
	// 对象分区那边的用量记录也建起来。没建上也不要紧：桶在不在由根分区说了算，对象分区那边缺这条记录时
	// 按空的、不限额处理，下一次设配额或者压实的时候再补。
	s, err := m.e.bucketShardWait(ctx, b.ID)
	if err != nil {
		return nil
	}
	cmd, err := newCommand(objmeta.OpCreateBucket, objmeta.BucketHead{B: b.ID, Quota: b.QuotaBytes}, nil)
	if err != nil {
		return nil
	}
	if _, err := m.e.m.Propose(ctx, shardID(s), cmd); err != nil {
		m.e.log.Warn("对象分区的用量记录没建上", "bucket", b.ID, "shard", shardID(s), "err", err)
	}
	return nil
}

func (m *meta) GetBucket(ctx context.Context, name string) (Bucket, error) {
	b, err := get[NameArgs, model.Bucket](ctx, m.e, "GetBucket", &NameArgs{ID: name})
	if errors.Is(err, model.ErrNotFound) {
		// 对外面说清楚是「没有这个桶」：S3 据此回 NoSuchBucket（404），管理口给对应的提示。
		return b, model.ErrNoSuchBucket
	}
	if err != nil {
		return b, err
	}
	// 配额记在对象分区上（和用量放在一起，检查配额只用读一条记录）。
	info, _, err := queryObject[objmeta.BucketInfo](ctx, m.e, b.ID, "ObjInfo", &BucketArgs{B: b.ID})
	if err == nil {
		b.QuotaBytes = info.Quota
	} else if !errors.Is(err, model.ErrUnavailable) && !errors.Is(err, model.ErrNotReady) {
		return b, err
	}
	return b, nil
}

func (m *meta) ListBuckets(ctx context.Context) ([]Bucket, error) {
	return queryRoot[struct{}, []model.Bucket](ctx, m.e, "ListBuckets", &struct{}{})
}

func (m *meta) SetBucketPublic(ctx context.Context, name string, public bool) error {
	b, err := get[NameArgs, model.Bucket](ctx, m.e, "GetBucket", &NameArgs{ID: name})
	if err != nil {
		return err
	}
	b.PublicRead = public
	return proposeRoot(ctx, m.e, root.OpUpdateBucket, root.BucketHead{B: b}, nil)
}

func (m *meta) SetBucketQuota(ctx context.Context, name string, quotaBytes int64) error {
	ref, err := m.bucket(ctx, name)
	if err != nil {
		return err
	}
	_, err = m.write(ctx, ref, objmeta.OpSetQuota, objmeta.BucketHead{B: ref.b.ID, Quota: quotaBytes}, nil)
	return err
}

// DeleteBucket 删一个空桶：先删对象分区那边的记录（桶不空就到这里为止），再删根分区里的桶。
func (m *meta) DeleteBucket(ctx context.Context, name string) error {
	ref, err := m.bucket(ctx, name)
	if err != nil {
		return err
	}
	if _, err = m.write(ctx, ref, objmeta.OpDeleteBucket, objmeta.BucketHead{B: ref.b.ID}, nil); err != nil {
		return err
	}
	var res root.Res
	if err := proposeRoot(ctx, m.e, root.OpDeleteBucket, root.NameHead{Name: name}, &res); err != nil {
		return err
	}
	if !res.Deleted {
		return model.ErrNoSuchBucket
	}
	return nil
}

func (m *meta) BucketUsage(ctx context.Context) (map[string]BucketStat, error) {
	byID := map[string]BucketStat{}
	shards, err := m.e.objectShards(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range shards {
		usage, _, err := query[struct{}, map[string]BucketStat](ctx, m.e, shardID(s), "ObjUsage", &struct{}{})
		if err != nil {
			if errors.Is(err, model.ErrUnavailable) || errors.Is(err, shard.ErrNotReady) {
				continue // 这个分区暂时读不了：它的用量先不计
			}
			return nil, err
		}
		for id, u := range usage {
			byID[id] = u
		}
	}
	buckets, err := m.ListBuckets(ctx)
	if err != nil {
		return nil, err
	}
	// 没有用量记录的桶算 0。
	out := make(map[string]BucketStat, len(buckets))
	for _, b := range buckets {
		out[b.Name] = byID[strconv.FormatUint(b.ID, 10)]
	}
	return out, nil
}

func (m *meta) PrefixUsage(ctx context.Context, bucket string, prefixes []string) (Usage, error) {
	ref, err := m.bucket(ctx, bucket)
	if err != nil {
		return Usage{}, err
	}
	u, _, err := queryObject[model.Usage](ctx, m.e, ref.b.ID, "ObjPrefixUsage", &BucketArgs{B: ref.b.ID, Prefixes: join0(prefixes)})
	return u, err
}

func (m *meta) CountObjects(ctx context.Context, bucket, prefix string) (int64, error) {
	ref, err := m.bucket(ctx, bucket)
	if err != nil {
		return 0, err
	}
	n, _, err := queryObject[int64](ctx, m.e, ref.b.ID, "ObjCount", &BucketArgs{B: ref.b.ID, Prefix: prefix})
	return n, err
}

// join0 把若干个前缀拼成一个字符串，中间用 0 隔开。
func join0(ps []string) string {
	out := make([]byte, 0, len(ps)*8)
	for i, p := range ps {
		if i > 0 {
			out = append(out, 0)
		}
		out = append(out, p...)
	}
	return string(out)
}

func split0(s string) []string {
	if s == "" {
		return nil
	}
	ps := []string{}
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			ps = append(ps, s[start:i])
			start = i + 1
		}
	}
	return append(ps, s[start:])
}

// ---- 对象 ----

// PutObject 提交一个对象。内联的数据跟在命令里，其余的按数据段的位置（已经写进卷了）。
// cond 不为 nil 时先按它核对同一个位置上现在的对象，条件不成立回 ErrPreconditionFailed 或 ErrConditionalRequestConflict。
// 返回被替换掉的旧对象的数据段：它们没人要了，调用方去作废。
func (m *meta) PutObject(ctx context.Context, bucket, key string, o Object, runs []model.Run, inline []byte, cond *WriteCond) ([]model.Run, error) {
	ref, err := m.bucket(ctx, bucket)
	if err != nil {
		return nil, err
	}
	o.Bucket, o.Key = bucket, key
	out, err := m.write(ctx, ref, objmeta.OpPutObject, objmeta.PutHead{B: ref.b.ID, Obj: o, Runs: runs, Cond: cond}, inline)
	if err != nil {
		return nil, err
	}
	var res objmeta.PutResult
	value(out, &res)
	return res.Release, nil
}

// GetObject 取一个对象：元数据、数据位置、内联数据。没找到时第四个返回值为假。
func (m *meta) GetObject(ctx context.Context, bucket, key string) (Object, []model.Run, []byte, bool, error) {
	ref, err := m.bucket(ctx, bucket)
	if err != nil {
		return Object{}, nil, nil, false, err
	}
	v, ok, err := queryObject[objView](ctx, m.e, ref.b.ID, "ObjGet", &BucketArgs{B: ref.b.ID, Key: key})
	if err != nil || !ok {
		return Object{}, nil, nil, false, err
	}
	return v.Object, v.Runs, v.Inline, true, nil
}

func (m *meta) DeleteObject(ctx context.Context, bucket, key string) ([]model.Run, bool, error) {
	ref, err := m.bucket(ctx, bucket)
	if err != nil {
		return nil, false, err
	}
	out, err := m.write(ctx, ref, objmeta.OpDeleteObject, objmeta.KeyHead{B: ref.b.ID, Key: key}, nil)
	if err != nil {
		return nil, false, err
	}
	var res objmeta.Deleted
	value(out, &res)
	return res.Release, res.Deleted, nil
}

func (m *meta) DeleteObjects(ctx context.Context, bucket string, keys []string) (int, []model.Run, error) {
	if len(keys) == 0 {
		return 0, nil, nil
	}
	ref, err := m.bucket(ctx, bucket)
	if err != nil {
		return 0, nil, err
	}
	out, err := m.write(ctx, ref, objmeta.OpDeleteObjects, objmeta.KeysHead{B: ref.b.ID, Keys: keys}, nil)
	if err != nil {
		return 0, nil, err
	}
	var res objmeta.DeletedN
	value(out, &res)
	return res.N, res.Release, nil
}

func (m *meta) ListObjects(ctx context.Context, bucket, prefix, delimiter, after, token string, maxKeys int) (*ListResult, error) {
	ref, err := m.bucket(ctx, bucket)
	if err != nil {
		return nil, err
	}
	res, _, err := queryObject[*model.ListResult](ctx, m.e, ref.b.ID, "ObjList", &BucketArgs{
		B: ref.b.ID, Prefix: prefix, Delimiter: delimiter, After: after, Token: token, Limit: maxKeys,
	})
	return res, err
}

// ---- 分片上传 ----

// NewUpload 开始一次分片上传。上传号是随机生成的；「上传号 → 桶编号 + 对象名」记在根分区，之后只凭上传号就能找到它。
func (m *meta) NewUpload(ctx context.Context, u Upload) (Upload, error) {
	ref, err := m.bucket(ctx, u.Bucket)
	if err != nil {
		return u, err
	}
	u.ID = randomToken(16)
	if err := proposeRoot(ctx, m.e, root.OpPutUploadIndex, root.UploadIndexHead{ID: u.ID, B: ref.b.ID, Key: u.Key}, nil); err != nil {
		return u, err
	}
	// 对象分区那边没成的话，根分区里会留下一条指向不存在上传的索引：没人找得到它，启动不了也删不掉，
	// 等于无害的垃圾。所以不回滚（回滚本身也可能失败），只是报错。
	if _, err = m.write(ctx, ref, objmeta.OpNewUpload, objmeta.NewUploadHead{B: ref.b.ID, Up: u}, nil); err != nil {
		return u, err
	}
	u.Initiated = now()
	return u, nil
}

func (m *meta) GetUpload(ctx context.Context, id string) (Upload, error) {
	idx, err := get[NameArgs, root.UploadIndex](ctx, m.e, "GetUploadIndex", &NameArgs{ID: id})
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return Upload{}, model.ErrNoSuchUpload
		}
		return Upload{}, err
	}
	u, ok, err := queryObject[model.Upload](ctx, m.e, idx.B, "ObjGetUpload", &BucketArgs{B: idx.B, Key: idx.Key, Upload: id})
	if err != nil {
		return Upload{}, err
	}
	if !ok {
		return Upload{}, model.ErrNoSuchUpload
	}
	return u, nil
}

func (m *meta) ListUploads(ctx context.Context, bucket, prefix string) ([]Upload, error) {
	ref, err := m.bucket(ctx, bucket)
	if err != nil {
		return nil, err
	}
	ups, _, err := queryObject[[]model.Upload](ctx, m.e, ref.b.ID, "ObjListUploads", &BucketArgs{B: ref.b.ID, Prefix: prefix})
	return ups, err
}

// PutPart 记下一个已经收好的分片。返回被它顶掉的那一份（同一个分片号之前传过）的数据段。
func (m *meta) PutPart(ctx context.Context, u Upload, n int, size int64, etag string, runs []model.Run, inline []byte) (Part, []model.Run, error) {
	ref, err := m.bucket(ctx, u.Bucket)
	if err != nil {
		return Part{}, nil, err
	}
	p := Part{UploadID: u.ID, PartNumber: n, Size: size, ETag: etag, LastModified: now()}
	out, err := m.write(ctx, ref, objmeta.OpPutPart, objmeta.PutPartHead{B: ref.b.ID, Key: u.Key, Upload: u.ID, Part: p, Runs: runs}, inline)
	if err != nil {
		return Part{}, nil, err
	}
	var res objmeta.PutResult
	value(out, &res)
	return p, res.Release, nil
}

func (m *meta) ListParts(ctx context.Context, u Upload) ([]Part, []model.Run, error) {
	ref, err := m.bucket(ctx, u.Bucket)
	if err != nil {
		return nil, nil, err
	}
	recs, _, err := queryObject[[]objmeta.PartRec](ctx, m.e, ref.b.ID, "ObjListParts", &BucketArgs{B: ref.b.ID, Key: u.Key, Upload: u.ID})
	if err != nil {
		return nil, nil, err
	}
	parts := make([]Part, 0, len(recs))
	var all []model.Run
	for _, r := range recs {
		parts = append(parts, r.Part)
		all = append(all, r.Runs...)
	}
	return parts, all, nil
}

// CompleteUpload 合并分片生成对象。
func (m *meta) CompleteUpload(ctx context.Context, u Upload, parts []Part, contentType string, meta map[string]string) (Object, []model.Run, error) {
	ref, err := m.bucket(ctx, u.Bucket)
	if err != nil {
		return Object{}, nil, err
	}
	refs := make([]objmeta.PartRef, 0, len(parts))
	for _, p := range parts {
		refs = append(refs, objmeta.PartRef{Number: p.PartNumber, ETag: p.ETag})
	}
	out, err := m.write(ctx, ref, objmeta.OpCompleteUpload, objmeta.CompleteHead{
		B: ref.b.ID, Key: u.Key, Upload: u.ID, Parts: refs, ContentType: contentType, Meta: meta, ID: randomToken(12),
	}, nil)
	if err != nil {
		return Object{}, nil, err
	}
	var res objmeta.CompleteResult
	value(out, &res)
	return res.Object, res.Release, nil
}

// AbortUpload 放弃一次上传，返回它的分片占着的数据段。上传已经不在了也算成功。
func (m *meta) AbortUpload(ctx context.Context, u Upload) ([]model.Run, error) {
	ref, err := m.bucket(ctx, u.Bucket)
	if err != nil {
		return nil, err
	}
	var rel []model.Run
	out, err := m.write(ctx, ref, objmeta.OpAbortUpload, objmeta.UploadHead{B: ref.b.ID, Key: u.Key, Upload: u.ID}, nil)
	if err != nil && !errors.Is(err, model.ErrNoSuchUpload) {
		return nil, err
	}
	var res objmeta.PutResult
	value(out, &res)
	rel = res.Release
	if err := proposeRoot(ctx, m.e, root.OpDelUploadIndex, root.UploadIndexesHead{IDs: []string{u.ID}}, nil); err != nil {
		return nil, err
	}
	return rel, nil
}

func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

func init() {
	objReader("ObjInfo", func(r *shard.Reader, a *BucketArgs) (objmeta.BucketInfo, bool, error) {
		return objmeta.GetBucketInfo(r, a.B)
	})
	objReader("ObjGet", func(r *shard.Reader, a *BucketArgs) (objView, bool, error) {
		o, runs, inline, ok, err := objmeta.GetObject(r, a.B, a.Key)
		return objView{Object: o, Runs: runs, Inline: inline}, ok, err
	})
	objReader("ObjList", func(r *shard.Reader, a *BucketArgs) (*model.ListResult, bool, error) {
		res, err := objmeta.ListObjects(r, a.B, a.Prefix, a.Delimiter, a.After, a.Token, a.Limit)
		return res, true, err
	})
	objReader("ObjCount", func(r *shard.Reader, a *BucketArgs) (int64, bool, error) {
		n, err := objmeta.CountObjects(r, a.B, a.Prefix)
		return n, true, err
	})
	objReader("ObjPrefixUsage", func(r *shard.Reader, a *BucketArgs) (model.Usage, bool, error) {
		u, err := objmeta.PrefixUsage(r, a.B, split0(a.Prefixes))
		return u, true, err
	})
	objReader("ObjGetUpload", func(r *shard.Reader, a *BucketArgs) (model.Upload, bool, error) {
		return objmeta.GetUpload(r, a.B, a.Key, a.Upload)
	})
	objReader("ObjListUploads", func(r *shard.Reader, a *BucketArgs) ([]model.Upload, bool, error) {
		list, err := objmeta.ListUploads(r, a.B, a.Prefix)
		return list, true, err
	})
	objReader("ObjListParts", func(r *shard.Reader, a *BucketArgs) ([]objmeta.PartRec, bool, error) {
		parts, err := objmeta.ListParts(r, a.B, a.Key, a.Upload)
		return parts, true, err
	})
	register("ObjUsage", func(r *shard.Reader, _ *struct{}) (map[string]BucketStat, bool, error) {
		out := map[string]BucketStat{}
		err := objmeta.EachBucket(r, func(id uint64, info objmeta.BucketInfo) (bool, error) {
			out[strconv.FormatUint(id, 10)] = BucketStat{Usage: info.Usage, QuotaBytes: info.Quota}
			return true, nil
		})
		return out, true, err
	})
}
