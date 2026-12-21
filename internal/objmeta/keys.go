package objmeta

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"sort"
	"strings"

	"gitee.com/xie-fanlei/arkos/internal/model"
	"gitee.com/xie-fanlei/arkos/internal/shard"
)

// 对象分区里的记录长这样（键都以 o/ 开头，后面是 8 字节的桶编号，再跟一个 0）：
//
//	o/<桶>0                          这个桶的用量和配额；有这条才算桶存在
//	o/<桶>0<对象名>                   一个对象：对象和数据位置（JSON）+ 内联数据
//	o/<桶>0<对象名>0u<上传号>          一次进行中的分片上传
//	o/<桶>0<对象名>0u<上传号>0p<分片号>  已上传的一个分片：分片信息和数据位置
//
// 对象名里不会有 0（S3 不允许），所以桶和桶之间、对象和它的上传记录之间都不会串。

// InlineMax 是直接存进元数据的对象上限；比它大的进卷。
const InlineMax = 64 << 10

const sep byte = 0

func bucketKey(id uint64) []byte {
	return model.PutId([]byte{'o', '/'}, id)
}

// UsageKey 是一个桶的用量记录的键。
func UsageKey(id uint64) []byte { return append(bucketKey(id), sep) }

// ObjKey 是一个对象的键。
func ObjKey(id uint64, key string) []byte { return append(UsageKey(id), key...) }

func uploadKey(id uint64, key, upload string) []byte {
	k := append(ObjKey(id, key), sep, 'u')
	return append(k, upload...)
}

func partKey(id uint64, key, upload string, n int) []byte {
	k := append(uploadKey(id, key, upload), sep, 'p')
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(n))
	return append(k, b[:]...)
}

// bucketRange 给出一个桶全部记录的范围。
func bucketRange(id uint64) (lo, hi []byte) {
	lo = UsageKey(id)
	return lo, append(bucketKey(id), 1)
}

// BucketInfo 是一个桶在对象分区里的那一条：配额和用量。
type BucketInfo struct {
	Quota int64       `json:"quota"`
	Usage model.Usage `json:"usage"`
}

// objRec 是一条对象记录。内联数据不在这里，跟在 JSON 后面。
type objRec struct {
	Obj  model.Object `json:"o"`
	Runs []model.Run  `json:"r,omitempty"`
}

// partRec 是一条分片记录。
type partRec struct {
	Part model.Part  `json:"p"`
	Runs []model.Run `json:"r,omitempty"`
}

// entry 是一条记录键拆开之后的样子。
type entry struct {
	bucket uint64
	name   string // 对象名
	upload string // 非空表示这条属于一次分片上传
	part   int    // 分片号；0 表示不是分片记录
	isUse  bool   // 是这个桶的用量记录
}

func parseKey(k []byte) (e entry, ok bool) {
	if len(k) < 11 || k[0] != 'o' || k[1] != '/' || k[10] != sep {
		return e, false
	}
	e.bucket = binary.BigEndian.Uint64(k[2:10])
	rest := k[11:]
	if len(rest) == 0 {
		e.isUse = true
		return e, true
	}
	i := bytes.IndexByte(rest, sep)
	if i < 0 {
		e.name = string(rest)
		return e, true
	}
	e.name = string(rest[:i])
	tail := rest[i+1:]
	if len(tail) < 2 || tail[0] != 'u' {
		return e, false
	}
	j := bytes.IndexByte(tail, sep)
	if j < 0 {
		e.upload = string(tail[1:])
		return e, true
	}
	e.upload = string(tail[1:j])
	last := tail[j+1:]
	if len(last) != 5 || last[0] != 'p' {
		return e, false
	}
	e.part = int(binary.BigEndian.Uint32(last[1:]))
	return e, true
}

// ---- 值的编码 ----

// encodeObject 把对象记录和内联数据拼成一条值：JSON 的长度、JSON、内联数据。
func encodeObject(rec *objRec, inline []byte) ([]byte, error) {
	js, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	v := model.AppendUvarint(make([]byte, 0, 8+len(js)+len(inline)), uint64(len(js)))
	v = append(v, js...)
	return append(v, inline...), nil
}

// decodeObject 把一条值拆回对象记录和内联数据。内联那一段直接指向 v，用之前别改 v。
func decodeObject(v []byte) (rec objRec, inline []byte, err error) {
	n, used := binary.Uvarint(v)
	if used <= 0 || int(n) > len(v)-used {
		return rec, nil, errBadRecord
	}
	js := v[used : used+int(n)]
	if err := json.Unmarshal(js, &rec); err != nil {
		return rec, nil, err
	}
	return rec, v[used+int(n):], nil
}

var errBadRecord = model.Fatal(errCorrupt)

// errCorrupt 是「存量数据解不开」：正常情况下不可能出现，出现了说明库坏了。
var errCorrupt = &corruptError{}

type corruptError struct{}

func (*corruptError) Error() string { return "对象分区里有一条记录解不开" }

// decode 把一段 JSON 解到 v 里；解不开算库坏了。
func decode(raw []byte, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return model.Fatal(err)
	}
	return nil
}

// ---- 读 ----

// PartRec 是一条分片记录：分片信息和它的数据位置。
type PartRec = partRec

// EachBucket 走访一个分区里全部桶的用量记录。
// Reader.Prefix 交给回调的键是去掉前缀之后的那一段，所以这里拼回去再解析。
func EachBucket(r *shard.Reader, fn func(id uint64, info BucketInfo) (bool, error)) error {
	head := []byte{'o', '/'}
	return r.Prefix(head, func(k []byte, v func() []byte) (bool, error) {
		e, ok := parseKey(append(append([]byte(nil), head...), k...))
		if !ok || !e.isUse {
			return true, nil
		}
		var info BucketInfo
		if err := decode(v(), &info); err != nil {
			return false, err
		}
		return fn(e.bucket, info)
	})
}

// GetBucketInfo 取一个桶的配额和用量。第二个返回值说明桶存不存在。
func GetBucketInfo(r *shard.Reader, id uint64) (BucketInfo, bool, error) {
	v, ok, err := r.Get(UsageKey(id))
	if err != nil || !ok {
		return BucketInfo{}, false, err
	}
	var info BucketInfo
	return info, true, decode(v, &info)
}

// GetObject 取一个对象：元数据、数据位置和内联数据。第二个返回值说明对象存不存在。
func GetObject(r *shard.Reader, id uint64, key string) (model.Object, []model.Run, []byte, bool, error) {
	v, ok, err := r.Get(ObjKey(id, key))
	if err != nil || !ok {
		return model.Object{}, nil, nil, false, err
	}
	rec, inline, err := decodeObject(v)
	if err != nil {
		return model.Object{}, nil, nil, false, err
	}
	return rec.Obj, rec.Runs, inline, true, nil
}

// GetUpload 取一次进行中的上传。上传记录按「桶 + 对象名 + 上传号」定位。
func GetUpload(r *shard.Reader, id uint64, key, upload string) (model.Upload, bool, error) {
	v, ok, err := r.Get(uploadKey(id, key, upload))
	if err != nil || !ok {
		return model.Upload{}, false, err
	}
	var up model.Upload
	return up, true, decode(v, &up)
}

// ListParts 列出一次上传已经收到的分片（带各自的数据位置），按分片号从小到大。
func ListParts(r *shard.Reader, id uint64, key, upload string) ([]partRec, error) {
	base := uploadKey(id, key, upload)
	lo := append(append([]byte(nil), base...), sep, 'p')
	hi := append(append([]byte(nil), base...), sep, 'q') // 'q' 紧跟在 'p' 后面
	var parts []partRec
	err := r.Scan(lo, hi, func(_ []byte, val func() []byte) (bool, error) {
		var rec partRec
		if err := decode(val(), &rec); err != nil {
			return false, err
		}
		parts = append(parts, rec)
		return true, nil
	})
	return parts, err
}

// ListUploads 列出一个桶里进行中的上传，只取对象名以 prefix 开头的。
func ListUploads(r *shard.Reader, id uint64, prefix string) ([]model.Upload, error) {
	lo := ObjKey(id, prefix)
	_, hi := bucketRange(id)
	var ups []model.Upload
	err := r.Scan(lo, hi, func(k []byte, val func() []byte) (bool, error) {
		e, ok := parseKey(k)
		if !ok || e.isUse || e.part != 0 {
			return true, nil
		}
		if !strings.HasPrefix(e.name, prefix) {
			return false, nil
		}
		if e.upload == "" {
			return true, nil // 对象本身
		}
		var up model.Upload
		if err := decode(val(), &up); err != nil {
			return false, err
		}
		ups = append(ups, up)
		return true, nil
	})
	return ups, err
}

// CountObjects 数一个桶（或其中某个前缀下）有多少个对象。
func CountObjects(r *shard.Reader, id uint64, prefix string) (int64, error) {
	var n int64
	err := eachObject(r, id, prefix, func(model.Object) (bool, error) {
		n++
		return true, nil
	})
	return n, err
}

// PrefixUsage 统计若干个前缀下的用量。前缀之间有重叠时，同一个对象只算进最靠前的那个。
func PrefixUsage(r *shard.Reader, id uint64, prefixes []string) (model.Usage, error) {
	var usage model.Usage
	if len(prefixes) == 0 {
		return usage, nil
	}
	sorted := append([]string(nil), prefixes...)
	sort.Strings(sorted)
	scan := sorted[0]
	for _, p := range sorted[1:] {
		scan = commonPrefixOf(scan, p)
	}
	err := eachObject(r, id, scan, func(o model.Object) (bool, error) {
		for _, p := range sorted {
			if strings.HasPrefix(o.Key, p) {
				usage.Objects++
				usage.Size += o.Size
				break
			}
		}
		return true, nil
	})
	return usage, err
}

func commonPrefixOf(a, b string) string {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return a[:n]
}

// Ref 是卷里的一条数据记录：属于哪个桶的哪个对象（或哪次上传的哪个分片）、数据在卷里的偏移。
type Ref struct {
	Bucket uint64
	Key    string
	Upload string // 非空：这是某次上传的一个分片
	Part   int    // 分片号
	Off    int64  // 数据在卷里的偏移
}

// Live 逐条回答：这些数据记录还被人引用着吗。压实、退役一个卷之前问一遍。
func Live(r *shard.Reader, refs []Ref) ([]bool, error) {
	out := make([]bool, len(refs))
	for i, ref := range refs {
		var runs []model.Run
		if ref.Upload == "" {
			if _, rs, _, ok, err := GetObject(r, ref.Bucket, ref.Key); err != nil {
				return nil, err
			} else if ok {
				runs = rs
			}
		} else {
			parts, err := ListParts(r, ref.Bucket, ref.Key, ref.Upload)
			if err != nil {
				return nil, err
			}
			for _, p := range parts {
				if p.Part.PartNumber == ref.Part {
					runs = p.Runs
				}
			}
		}
		for _, run := range runs {
			if run.Off == ref.Off {
				out[i] = true
				break
			}
		}
	}
	return out, nil
}

// ---- 列举 ----

// eachObject 按名字顺序走访一个前缀下的对象。fn 返回 false 就停。
func eachObject(r *shard.Reader, id uint64, prefix string, fn func(model.Object) (bool, error)) error {
	lo := ObjKey(id, prefix)
	var hi []byte
	if end := prefixEnd(prefix); end != "" {
		hi = ObjKey(id, end)
	} else {
		_, hi = bucketRange(id) // 前缀以 0xFF 结尾：没有可表达的上界，逐个比对前缀
	}
	return r.Scan(lo, hi, func(k []byte, val func() []byte) (bool, error) {
		e, ok := parseKey(k)
		if !ok || e.isUse || e.upload != "" {
			return true, nil
		}
		if !strings.HasPrefix(e.name, prefix) {
			return false, nil
		}
		rec, _, err := decodeObject(val())
		if err != nil {
			return false, err
		}
		return fn(rec.Obj)
	})
}

// ScanObjects 取名字大于 lo（inclusive 时含 lo）的对象，最多 limit 个，到 hi（不含）为止；
// hi 为空表示到这个桶的末尾（调用方自己比对前缀）。
func ScanObjects(r *shard.Reader, id uint64, lo string, inclusive bool, hi string, limit int) ([]model.Object, error) {
	from := ObjKey(id, lo)
	if !inclusive {
		from = append(from, 0) // 排在它后面的第一个键：lo 自己的上传记录，或者名字比 lo 大的对象
	}
	to := ObjKey(id, hi)
	if hi == "" {
		_, to = bucketRange(id)
	}
	objs := make([]model.Object, 0, 64)
	err := r.Scan(from, to, func(k []byte, val func() []byte) (bool, error) {
		if len(objs) >= limit {
			return false, nil
		}
		e, ok := parseKey(k)
		if !ok || e.isUse || e.upload != "" {
			return true, nil
		}
		rec, _, err := decodeObject(val())
		if err != nil {
			return false, err
		}
		objs = append(objs, rec.Obj)
		return true, nil
	})
	return objs, err
}

// prefixEnd 给出严格大于「所有以 s 开头的名字」的最小键；没有（s 全是 0xFF）就返回空串。
func prefixEnd(s string) string {
	b := []byte(s)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] != 0xFF {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}

// ---- 列举 ----

const scanBatch = 1000

var errStopScan = errStopped{}

type errStopped struct{}

func (errStopped) Error() string { return "stop scan" }

// scanRange 从游标处扫至多 limit 个对象交给 fn。hi 为空表示前缀的区间没有可表达的上界
// （前缀以 0xFF 字节结尾），这时逐个比对前缀，越界即停。fn 返回 errStopScan 时提前结束且不算错误。
func scanRange(r *shard.Reader, id uint64, cur listCursor, hi, prefix string, limit int, fn func(model.Object) error) error {
	lo, incl := cur.key, cur.inclusive
	if lo == "" {
		incl = true
	}
	objs, err := ScanObjects(r, id, lo, incl, hi, limit)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if hi == "" && !strings.HasPrefix(o.Key, prefix) {
			break
		}
		if err := fn(o); err != nil {
			if _, stop := err.(errStopped); stop {
				return nil
			}
			return err
		}
	}
	return nil
}

// ListObjects 按键序列举一个桶里某个前缀下的对象（S3 ListObjectsV1/V2 与控制台文件列表共用）。
//
//	prefix     只列以它开头的键
//	delimiter  非空时，键在 prefix 之后第一次出现它的位置把后续内容折成一个「目录」
//	after      只列严格大于它的键（start-after），只影响第一页
//	token      上一页给出的 NextToken
//	maxKeys    本页最多返回的条目数（对象与目录合计）
//
// 结果满一页时，只有后面确实还有条目才置 Truncated。
func ListObjects(r *shard.Reader, id uint64, prefix, delimiter, after, token string, maxKeys int) (*model.ListResult, error) {
	res := &model.ListResult{}
	if maxKeys <= 0 {
		return res, nil
	}
	cur := listCursor{key: prefix, inclusive: true}
	if token != "" {
		var err error
		if cur, err = decodeCursor(token); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(cur.key, prefix) {
			return nil, model.ErrInvalidArgument
		}
	}
	hi := prefixEnd(prefix)
	full := func() bool { return len(res.Objects)+len(res.Prefixes) >= maxKeys }
	// beyond 非空表示已经折出一个目录：落在它之前的键都属于那个目录，跳过不数。
	beyond := ""

scan:
	for {
		skipAfter := after
		scanned, exhausted := 0, false
		err := scanRange(r, id, cur, hi, prefix, scanBatch, func(o model.Object) error {
			if full() {
				return errStopScan
			}
			scanned++
			// start-after：越过它之后不再比较。比的是「条目」——折出来的目录也算一个条目，
			// 否则上一页已经回过的目录，这一页会再回一遍。
			if skipAfter != "" {
				if cp := commonPrefix(o.Key, prefix, delimiter); cp != "" && cp <= skipAfter {
					end := prefixEnd(cp)
					if end == "" {
						exhausted = true
						return errStopScan
					}
					cur = listCursor{key: end, inclusive: true}
					return nil
				}
				if o.Key <= skipAfter {
					cur = listCursor{key: o.Key}
					return nil
				}
				skipAfter = ""
			}
			if beyond != "" && o.Key < beyond {
				return nil
			}
			beyond = ""
			if cp := commonPrefix(o.Key, prefix, delimiter); cp != "" {
				res.Prefixes = append(res.Prefixes, cp)
				end := prefixEnd(cp)
				if end == "" {
					exhausted = true
					return errStopScan
				}
				// 游标直接跳到这个目录之后，目录里剩下的键不用数。
				// 「含」：名字正好等于 end 的对象也是下一页的第一条。
				cur, beyond = listCursor{key: end, inclusive: true}, end
				return nil
			}
			res.Objects = append(res.Objects, o)
			cur = listCursor{key: o.Key}
			return nil
		})
		if err != nil {
			return nil, err
		}
		switch {
		case exhausted:
			return res, nil // 折叠出一个目录后区间就到头了
		case full():
			break scan // 本页凑满，去探测后面还有没有
		case scanned < scanBatch:
			return res, nil // 扫到了区间末尾
		}
		// 这一批扫满了但本页还没凑满（都被 start-after 跳过或折进了目录），接着扫。
	}

	// 本页已满：从游标处再看一眼，确有下一条才标记截断。
	more := false
	err := scanRange(r, id, cur, hi, prefix, 1, func(model.Object) error {
		more = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Truncated = more
	res.NextToken = encodeCursor(cur)
	return res, nil
}

// listCursor 记录扫描位置：key 之后的条目，inclusive 为真时从 key 自身算起。
type listCursor struct {
	key       string
	inclusive bool
}

// 列举游标的编码：1 个标志字节（o=不含，i=含）+ 键本身。
func encodeCursor(c listCursor) string {
	flag := "o"
	if c.inclusive {
		flag = "i"
	}
	return base64.RawURLEncoding.EncodeToString([]byte(flag + c.key))
}

func decodeCursor(s string) (listCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) == 0 {
		return listCursor{}, model.ErrInvalidArgument
	}
	c := listCursor{key: string(raw[1:])}
	switch raw[0] {
	case 'o':
	case 'i':
		c.inclusive = true
	default:
		return listCursor{}, model.ErrInvalidArgument
	}
	return c, nil
}

// commonPrefix 返回 key 折叠出的目录（从桶根算起、含分隔符）；不折叠时返回空串。
func commonPrefix(key, prefix, delimiter string) string {
	if delimiter == "" || !strings.HasPrefix(key, prefix) {
		return ""
	}
	rest := key[len(prefix):]
	i := strings.Index(rest, delimiter)
	if i < 0 {
		return ""
	}
	return key[:len(prefix)+i+len(delimiter)]
}
