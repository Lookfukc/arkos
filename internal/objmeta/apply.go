package objmeta

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/shard"
)

// 操作码。一个对象分区就是一台只认这些命令的状态机，每个副本照同样的顺序执行一遍。
const (
	OpCreateBucket   = model.OpObjectBase + iota // 建桶：写一条用量记录
	OpSetQuota                                   // 改配额
	OpDeleteBucket                               // 删桶（桶不空时要带 Delete 才删）
	OpPutObject                                  // 放一个对象（内联数据跟在命令里，或者数据在卷里）
	OpDeleteObject                               // 删一个对象
	OpDeleteObjects                              // 删一批对象
	OpDeletePrefix                               // 删一个前缀下的对象，最多 limit 个
	OpNewUpload                                  // 开始一次分片上传
	OpPutPart                                    // 上传一个分片
	OpCompleteUpload                             // 合并分片，生成对象
	OpAbortUpload                                // 放弃一次分片上传
	OpAbortExpired                               // 放弃太久没有动静的上传
	OpRetarget                                   // 卷压实了：把数据位置改成新的
	OpSplit                                      // 分区从 At 处分开，右边归新分区
)

// ---- 命令头 ----

type BucketHead struct {
	B      uint64 `json:"b"`
	Quota  int64  `json:"q,omitempty"`
	Delete bool   `json:"d,omitempty"`
}

type KeyHead struct {
	B   uint64 `json:"b"`
	Key string `json:"k"`
}

type KeysHead struct {
	B    uint64   `json:"b"`
	Keys []string `json:"k"`
}

// PutHead 是「放一个对象」。Size 不超过 InlineMax 时数据跟在命令里（Runs 为空），否则数据在卷里（Runs）。
type PutHead struct {
	B    uint64       `json:"b"`
	Obj  model.Object `json:"o"`
	Runs []model.Run  `json:"r,omitempty"`
	// Cond 是写入条件；不设条件时不带。
	Cond *WriteCond `json:"c,omitempty"`
}

type NewUploadHead struct {
	B  uint64       `json:"b"`
	Up model.Upload `json:"u"`
}

type PutPartHead struct {
	B      uint64      `json:"b"`
	Key    string      `json:"k"`
	Upload string      `json:"u"`
	Part   model.Part  `json:"p"`
	Runs   []model.Run `json:"r,omitempty"`
}

type PartRef struct {
	Number int    `json:"n"`
	ETag   string `json:"e"`
}

type CompleteHead struct {
	B           uint64            `json:"b"`
	Key         string            `json:"k"`
	Upload      string            `json:"u"`
	Parts       []PartRef         `json:"p"`
	ContentType string            `json:"c,omitempty"`
	Meta        map[string]string `json:"m,omitempty"`
	ID          string            `json:"id,omitempty"`
}

type UploadHead struct {
	B      uint64 `json:"b"`
	Key    string `json:"k"`
	Upload string `json:"u"`
}

type AbortExpiredHead struct {
	Before time.Time `json:"before"`
	Limit  int       `json:"limit"`
}

type DeletePrefixHead struct {
	B      uint64    `json:"b"`
	Prefix string    `json:"p"`
	Before time.Time `json:"before"`
	Limit  int       `json:"limit"`
}

// Move 是一次数据搬家：一条记录里的一段数据从卷里的 Old 挪到了 New。
type Move struct {
	B      uint64    `json:"b"`
	Key    string    `json:"k"`
	Upload string    `json:"u,omitempty"` // 非空：这是某次上传的分片
	Part   int       `json:"n,omitempty"`
	Old    model.Run `json:"old"`
	New    model.Run `json:"new"`
}

type RetargetHead struct {
	Moves []Move `json:"m"`
}

type SplitHead struct {
	NewID uint64 `json:"new"`
	At    []byte `json:"at"`
	// End 是分开之前这个分区的上界：右边那半个分区是 [At, End)，到头的那个分区这里是空的。
	End []byte `json:"end,omitempty"`
}

// ---- 返回值 ----

// PutResult 是可能让一批数据不再有人要的命令的返回值：Release 是这些数据在卷里的位置，
// 各节点提交之后到卷里标掉（各节点各删自己那一份）。
type PutResult struct {
	Release []model.Run `json:"rel,omitempty"`
}

type Deleted struct {
	Deleted bool        `json:"deleted"`
	Release []model.Run `json:"rel,omitempty"`
}

type DeletedN struct {
	N       int         `json:"n"`
	More    bool        `json:"more,omitempty"`
	Release []model.Run `json:"rel,omitempty"`
}

type CompleteResult struct {
	Object  model.Object `json:"o"`
	Release []model.Run  `json:"rel,omitempty"`
}

// RetargetResult 是一批搬家的结果：Done[i] 说明第 i 条搬没搬成（记录已经不在了就是没搬）。
// 搬成的那几条，旧位置的数据没人要了；没搬成的，搬到一半的新数据没人要了。两样都由发起的人去作废。
type RetargetResult struct {
	Done []bool `json:"d"`
}

// Applier 是对象分区的状态机。所有对象分区共用一个，各在自己的应用线程上跑，所以它里面不留任何随命令变的状态。
type Applier struct {
	// Split 在一条分裂命令生效之后调：右边那半个分区是 [At, End)。重放日志再遇到这条命令时也调，
	// 所以它做的事必须是重复做也没有关系的。
	Split func(newID uint64, at, end []byte)
}

func NewApplier(_ *slog.Logger) *Applier { return &Applier{} }

func head[T any](cmd model.Command) (T, error) {
	var h T
	err := cmd.HeadJSON(&h)
	return h, err
}

// Apply 执行一条命令。返回的 error 是「这件事办不成」的业务结果；库坏了才返回带 model.Fatal 的错误。
func (a *Applier) Apply(tx *shard.Tx, _ uint64, cmd model.Command) (any, error) {
	switch cmd.Op {
	case OpCreateBucket:
		h, err := head[BucketHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		k := UsageKey(h.B)
		if !tx.Covers(k) {
			return nil, model.ErrMoved
		}
		if _, ok, err := tx.Get(k); err != nil {
			return nil, err
		} else if ok {
			return nil, model.ErrBucketAlreadyOwned
		}
		return nil, putJSON(tx, k, BucketInfo{Quota: h.Quota})

	case OpSetQuota:
		h, err := head[BucketHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		if !tx.Covers(UsageKey(h.B)) {
			return nil, model.ErrMoved
		}
		info, err := getUsage(tx, h.B)
		if err != nil {
			return nil, err
		}
		info.Quota = h.Quota
		return nil, putJSON(tx, UsageKey(h.B), info)

	case OpDeleteBucket:
		h, err := head[BucketHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		if !tx.Covers(UsageKey(h.B)) {
			return nil, model.ErrMoved
		}
		info, err := getUsage(tx, h.B)
		if err != nil {
			return nil, err
		}
		if !h.Delete && info.Usage.Objects > 0 {
			return nil, model.ErrBucketNotEmpty
		}
		// 桶里一个对象都没有了（或者连对象一起删）：它名下进行中的上传跟着作废。
		rel, err := deleteAll(tx, h.B)
		if err != nil {
			return nil, err
		}
		if err := tx.Del(UsageKey(h.B)); err != nil {
			return nil, err
		}
		return PutResult{Release: rel}, nil

	case OpPutObject:
		return putObject(tx, cmd)

	case OpDeleteObject:
		h, err := head[KeyHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		if !tx.Covers(ObjKey(h.B, h.Key)) {
			return nil, model.ErrMoved
		}
		info, err := getUsage(tx, h.B)
		if err != nil {
			return nil, err
		}
		d := &deleter{tx: tx}
		found, err := d.drop(h.B, h.Key)
		if err == nil {
			err = d.apply()
		}
		if err != nil {
			return nil, err
		}
		if found {
			info.Usage.Objects--
			info.Usage.Size -= d.size
			if err := putJSON(tx, UsageKey(h.B), info); err != nil {
				return nil, err
			}
		}
		return Deleted{Deleted: found, Release: d.rel}, nil

	case OpDeleteObjects:
		h, err := head[KeysHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		// 先确认整批都归这个分区管，再动手：不能删了一半才发现要转给别的分区。
		for _, key := range h.Keys {
			if !tx.Covers(ObjKey(h.B, key)) {
				return nil, model.ErrMoved
			}
		}
		info, err := getUsage(tx, h.B)
		if err != nil {
			return nil, err
		}
		d := &deleter{tx: tx}
		n := 0
		// 同一个对象名在一批里出现两次只算一次：每个对象名在这一次提交里都还在，不记着的话用量会扣两遍。
		seen := make(map[string]struct{}, len(h.Keys))
		for _, key := range h.Keys {
			if _, again := seen[key]; again {
				continue
			}
			seen[key] = struct{}{}
			found, err := d.drop(h.B, key)
			if err != nil {
				return nil, err
			}
			if found {
				n++
			}
		}
		if err := d.apply(); err != nil {
			return nil, err
		}
		if n > 0 {
			info.Usage.Objects -= int64(n)
			info.Usage.Size -= d.size
			if err := putJSON(tx, UsageKey(h.B), info); err != nil {
				return nil, err
			}
		}
		return DeletedN{N: n, Release: d.rel}, nil

	case OpDeletePrefix:
		return deletePrefix(tx, cmd)

	case OpNewUpload:
		h, err := head[NewUploadHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		uk := uploadKey(h.B, h.Up.Key, h.Up.ID)
		if !tx.Covers(uk) {
			return nil, model.ErrMoved
		}
		if _, err := getUsage(tx, h.B); err != nil {
			return nil, err
		}
		if _, ok, err := tx.Get(uk); err != nil {
			return nil, err
		} else if ok {
			return nil, model.ErrNoSuchUpload // 上传号重复了
		}
		up := h.Up
		up.Initiated, up.Touched = cmd.At, cmd.At
		return nil, putJSON(tx, uk, up)

	case OpPutPart:
		h, err := head[PutPartHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		uk := uploadKey(h.B, h.Key, h.Upload)
		if !tx.Covers(uk) {
			return nil, model.ErrMoved
		}
		up, err := getUpload(tx, h.B, h.Key, h.Upload)
		if err != nil {
			return nil, err
		}
		if h.Part.PartNumber < 1 || h.Part.PartNumber > model.MaxParts {
			return nil, model.ErrInvalidArgument
		}
		// 分片的数据一律在卷里（哪怕最后一片很小）：合并的时候只是把各片的段接起来，不用搬数据。
		if len(cmd.Data) != 0 {
			return nil, model.ErrInvalidArgument
		}
		var sum int64
		for _, r := range h.Runs {
			if r.Len <= 0 || r.Vol == "" {
				return nil, model.ErrInvalidArgument
			}
			sum += r.Len
		}
		if sum != h.Part.Size || (h.Part.Size > 0 && len(h.Runs) == 0) {
			return nil, model.ErrInvalidArgument
		}
		pk := partKey(h.B, h.Key, h.Upload, h.Part.PartNumber)
		var release []model.Run
		if old, ok, err := getPart(tx, h.B, h.Key, h.Upload, h.Part.PartNumber); err != nil {
			return nil, err
		} else if ok {
			release = old.Runs // 同一个分片号又传了一遍：原来那次的不要了
		}
		part := h.Part
		part.UploadID, part.LastModified = h.Upload, cmd.At
		if err := putJSON(tx, pk, partRec{Part: part, Runs: h.Runs}); err != nil {
			return nil, err
		}
		up.Touched = cmd.At
		if err := putJSON(tx, uk, up); err != nil {
			return nil, err
		}
		return PutResult{Release: release}, nil

	case OpCompleteUpload:
		return complete(tx, cmd)

	case OpAbortUpload:
		h, err := head[UploadHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		uk := uploadKey(h.B, h.Key, h.Upload)
		if !tx.Covers(uk) {
			return nil, model.ErrMoved
		}
		d := &deleter{tx: tx}
		// 上传已经不在了也算成功：调用方要的结果（这次上传不存在）已经达成。
		if err := d.uploadOnly(h.B, h.Key, h.Upload); err != nil {
			return nil, err
		}
		if err := d.apply(); err != nil {
			return nil, err
		}
		return PutResult{Release: d.rel}, nil

	case OpAbortExpired:
		return abortExpired(tx, cmd)

	case OpRetarget:
		h, err := head[RetargetHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		done := make([]bool, len(h.Moves))
		for i, mv := range h.Moves {
			ok, err := retarget(tx, mv)
			if err != nil {
				return nil, err
			}
			done[i] = ok
		}
		return RetargetResult{Done: done}, nil

	case OpSplit:
		h, err := head[SplitHead](cmd)
		if err != nil {
			return nil, model.Fatal(err)
		}
		lo, hi := tx.Bounds()
		// 同一条分裂命令又来了一遍（切分点已经是上界了），或者切分点不在这个分区里：不动。
		// 不能把它缩到别的位置：那样会和一个已经在用的分区重叠。
		if bytes.Compare(h.At, lo) <= 0 || bytes.Compare(h.At, hi) >= 0 {
			return nil, nil
		}
		tx.Resize(h.At)
		return nil, nil
	}
	return nil, model.Fatal(unknownOp(cmd.Op))
}

func unknownOp(op uint32) error { return fmt.Errorf("对象分区不认识这个操作码：%d", op) }

// AfterCommit：分裂命令提交之后，把右边那半个分区的范围交给 Split。上界取自命令本身（见 SplitHead.End）。
func (a *Applier) AfterCommit(_ uint64, _ int, cmd model.Command) {
	if cmd.Op != OpSplit || a.Split == nil {
		return
	}
	h, err := head[SplitHead](cmd)
	if err != nil {
		return
	}
	a.Split(h.NewID, append([]byte(nil), h.At...), append([]byte(nil), h.End...))
}

func putJSON(tx *shard.Tx, key []byte, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return model.Fatal(err)
	}
	return tx.Put(key, b)
}

// getUsage 取一个桶的用量记录。桶在不在由根分区说了算：这里还没有它的记录（桶刚建、用量记录还没同步到，
// 或者桶里一直是空的）就当作「空的、不限额」。调用前先确认这个键归本分区管。
func getUsage(tx *shard.Tx, b uint64) (BucketInfo, error) {
	v, ok, err := tx.Get(UsageKey(b))
	if err != nil {
		return BucketInfo{}, err
	}
	if !ok {
		return BucketInfo{}, nil
	}
	var info BucketInfo
	if err := json.Unmarshal(v, &info); err != nil {
		return BucketInfo{}, model.Fatal(err)
	}
	return info, nil
}

// loadObject 取一个对象记录；不存在时返回的记录里 Obj.Key 是空的。
func loadObject(tx *shard.Tx, b uint64, key string) (objRec, []byte, error) {
	v, ok, err := tx.Get(ObjKey(b, key))
	if err != nil || !ok {
		return objRec{}, nil, err
	}
	rec, inline, err := decodeObject(v)
	if err != nil {
		return objRec{}, nil, model.Fatal(err)
	}
	return rec, inline, nil
}

func getUpload(tx *shard.Tx, b uint64, key, upload string) (model.Upload, error) {
	v, ok, err := tx.Get(uploadKey(b, key, upload))
	if err != nil {
		return model.Upload{}, err
	}
	if !ok {
		return model.Upload{}, model.ErrNoSuchUpload
	}
	var up model.Upload
	if err := json.Unmarshal(v, &up); err != nil {
		return model.Upload{}, model.Fatal(err)
	}
	return up, nil
}

func getPart(tx *shard.Tx, b uint64, key, upload string, n int) (partRec, bool, error) {
	v, ok, err := tx.Get(partKey(b, key, upload, n))
	if err != nil || !ok {
		return partRec{}, false, err
	}
	var rec partRec
	if err := json.Unmarshal(v, &rec); err != nil {
		return partRec{}, false, model.Fatal(err)
	}
	return rec, true, nil
}

func putObject(tx *shard.Tx, cmd model.Command) (any, error) {
	h, err := head[PutHead](cmd)
	if err != nil {
		return nil, model.Fatal(err)
	}
	if err := model.ValidateObjectKey(h.Obj.Key); err != nil {
		return nil, err
	}
	k := ObjKey(h.B, h.Obj.Key)
	if !tx.Covers(k) {
		return nil, model.ErrMoved
	}
	if err := checkRuns(h.Obj.Size, h.Runs, cmd.Data); err != nil {
		return nil, err
	}
	info, err := getUsage(tx, h.B)
	if err != nil {
		return nil, err
	}
	old, _, err := loadObject(tx, h.B, h.Obj.Key)
	if err != nil {
		return nil, err
	}
	if h.Cond != nil {
		if err := CheckWriteCond(*h.Cond, old.Obj); err != nil {
			return nil, err
		}
	}
	replaced := old.Obj.Key != ""
	growth := h.Obj.Size
	if replaced {
		growth -= old.Obj.Size
	}
	if info.Quota > 0 && growth > 0 && info.Usage.Size+growth > info.Quota {
		return nil, model.NewQuotaError(info.Usage.Size, info.Quota, growth)
	}
	obj := h.Obj
	obj.LastModified = cmd.At
	var inline []byte
	if obj.Size <= InlineMax {
		inline = cmd.Data
	}
	v, err := encodeObject(&objRec{Obj: obj, Runs: h.Runs}, inline)
	if err != nil {
		return nil, model.Fatal(err)
	}
	if err := tx.Put(k, v); err != nil {
		return nil, err
	}
	if !replaced {
		info.Usage.Objects++
	}
	info.Usage.Size += growth
	if err := putJSON(tx, UsageKey(h.B), info); err != nil {
		return nil, err
	}
	if replaced && len(old.Runs) > 0 {
		return PutResult{Release: old.Runs}, nil
	}
	return nil, nil
}

// checkRuns 核对一个对象（或分片）的声明：内联的数据长度要对得上，进卷的总长度要对得上。
func checkRuns(size int64, runs []model.Run, data []byte) error {
	if size < 0 {
		return model.ErrInvalidArgument
	}
	if size <= InlineMax {
		if int64(len(data)) != size || len(runs) != 0 {
			return model.ErrInvalidArgument
		}
		return nil
	}
	if len(data) != 0 {
		return model.ErrInvalidArgument
	}
	var sum int64
	for _, r := range runs {
		if r.Len <= 0 || r.Off < 0 || r.Vol == "" {
			return model.ErrInvalidArgument
		}
		sum += r.Len
	}
	if sum != size {
		return model.ErrInvalidArgument
	}
	return nil
}

// deleter 收集一次操作里不再需要的键和数据位置。迭代器还在走的时候只收集，走完再删（见 shard.Tx.Scan）。
type deleter struct {
	tx    *shard.Tx
	rel   []model.Run
	keys  [][]byte
	size  int64 // 删掉的对象一共占多少
	count int   // 删掉的对象个数
}

// drop 收下一个对象和它名下的全部上传记录，返回这个对象原来存不存在。
func (d *deleter) drop(b uint64, key string) (bool, error) {
	old, _, err := loadObject(d.tx, b, key)
	if err != nil {
		return false, err
	}
	found := old.Obj.Key != ""
	if found {
		d.rel = append(d.rel, old.Runs...)
		d.keys = append(d.keys, ObjKey(b, key))
		d.size += old.Obj.Size
		d.count++
	}
	return found, d.uploadOnly(b, key, "")
}

// uploadOnly 收下 key 名下的上传记录要删的键和不再需要的数据（upload 为空表示这个名字下全部的上传）。
func (d *deleter) uploadOnly(b uint64, key, upload string) error {
	lo := append(ObjKey(b, key), 0)
	if upload != "" {
		lo = uploadKey(b, key, upload)
	}
	return d.tx.Scan(lo, prefixEndBytes(lo), func(k []byte, val func() []byte) (bool, error) {
		e, ok := parseKey(k)
		if !ok || e.upload == "" {
			return true, nil
		}
		if upload != "" && e.upload != upload {
			return false, nil
		}
		if e.part > 0 {
			var rec partRec
			if err := json.Unmarshal(val(), &rec); err != nil {
				return false, model.Fatal(err)
			}
			d.rel = append(d.rel, rec.Runs...)
		}
		d.keys = append(d.keys, append([]byte(nil), k...))
		return true, nil
	})
}

// apply 真正删掉收集到的键。
func (d *deleter) apply() error {
	for _, k := range d.keys {
		if err := d.tx.Del(k); err != nil {
			return err
		}
	}
	return nil
}

// deleteAll 删掉一个桶里的全部对象和上传记录（用量记录留给调用方），返回不再需要的数据。
func deleteAll(tx *shard.Tx, b uint64) ([]model.Run, error) {
	d := &deleter{tx: tx}
	lo, hi := bucketRange(b)
	err := tx.Scan(lo, hi, func(k []byte, val func() []byte) (bool, error) {
		e, ok := parseKey(k)
		if !ok || e.isUse {
			return true, nil
		}
		if e.upload == "" {
			rec, _, err := decodeObject(val())
			if err != nil {
				return false, err
			}
			d.rel = append(d.rel, rec.Runs...)
		} else if e.part > 0 {
			var rec partRec
			if err := json.Unmarshal(val(), &rec); err != nil {
				return false, model.Fatal(err)
			}
			d.rel = append(d.rel, rec.Runs...)
		}
		d.keys = append(d.keys, append([]byte(nil), k...))
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return d.rel, d.apply()
}

// deletePrefix 删一个前缀下最后修改时间不晚于 Before 的对象，最多 Limit 个。
func deletePrefix(tx *shard.Tx, cmd model.Command) (any, error) {
	h, err := head[DeletePrefixHead](cmd)
	if err != nil {
		return nil, model.Fatal(err)
	}
	if h.Limit <= 0 {
		return nil, model.ErrInvalidArgument
	}
	if !tx.Covers(ObjKey(h.B, h.Prefix)) {
		return nil, model.ErrMoved
	}
	info, err := getUsage(tx, h.B)
	if err != nil {
		return nil, err
	}
	var victims []objRec
	// 多收一个：拿到 Limit+1 个说明后面还有。
	err = scanObjectsTx(tx, h.B, h.Prefix, func(rec objRec) (bool, error) {
		if !rec.Obj.LastModified.After(h.Before) {
			victims = append(victims, rec)
		}
		return len(victims) <= h.Limit, nil
	})
	if err != nil {
		return nil, err
	}
	more := len(victims) > h.Limit
	if more {
		victims = victims[:h.Limit]
	}
	d := &deleter{tx: tx}
	for _, v := range victims {
		d.rel = append(d.rel, v.Runs...)
		d.keys = append(d.keys, ObjKey(h.B, v.Obj.Key))
	}
	if err := d.apply(); err != nil {
		return nil, err
	}
	info.Usage.Objects -= int64(len(victims))
	for _, v := range victims {
		info.Usage.Size -= v.Obj.Size
	}
	if err := putJSON(tx, UsageKey(h.B), info); err != nil {
		return nil, err
	}
	return DeletedN{N: len(victims), More: more, Release: d.rel}, nil
}

// scanObjectsTx 按名字顺序走访一个前缀下的对象；fn 返回 false 就停。
func scanObjectsTx(tx *shard.Tx, b uint64, prefix string, fn func(objRec) (bool, error)) error {
	lo := ObjKey(b, prefix)
	var hi []byte
	if end := prefixEnd(prefix); end != "" {
		hi = ObjKey(b, end)
	} else {
		_, hi = bucketRange(b)
	}
	return tx.Scan(lo, hi, func(k []byte, val func() []byte) (bool, error) {
		e, ok := parseKey(k)
		if !ok || e.isUse || e.upload != "" || !bytes.HasPrefix(k, lo) {
			return true, nil
		}
		rec, _, err := decodeObject(val())
		if err != nil {
			return false, err
		}
		return fn(rec)
	})
}

// abortExpired 放弃 Touched 早于 Before 的上传，最多 Limit 个。
func abortExpired(tx *shard.Tx, cmd model.Command) (any, error) {
	h, err := head[AbortExpiredHead](cmd)
	if err != nil {
		return nil, model.Fatal(err)
	}
	if h.Limit <= 0 {
		return nil, model.ErrInvalidArgument
	}
	start, end := tx.Bounds()
	var victims []doomed
	// 只看键：上传记录的键一眼认得出来，不用把每个对象的值都读出来。
	err = tx.Scan(start, end, func(k []byte, val func() []byte) (bool, error) {
		e, ok := parseKey(k)
		if !ok || e.upload == "" || e.part != 0 {
			return true, nil
		}
		var up model.Upload
		if err := json.Unmarshal(val(), &up); err != nil {
			return false, model.Fatal(err)
		}
		if up.Touched.Before(h.Before) {
			victims = append(victims, doomed{e.bucket, e.name, e.upload})
		}
		return len(victims) < h.Limit, nil
	})
	if err != nil {
		return nil, err
	}
	d := &deleter{tx: tx}
	for _, v := range victims {
		if err := d.uploadOnly(v.b, v.key, v.id); err != nil {
			return nil, err
		}
	}
	if err := d.apply(); err != nil {
		return nil, err
	}
	res := AbortedResult{Release: d.rel}
	for _, v := range victims {
		res.Uploads = append(res.Uploads, v.id)
	}
	return res, nil
}

// AbortedResult 是「放弃了一批上传」：被放弃的上传号（门面据此删掉根分区里的上传号索引）和不再需要的数据。
type AbortedResult struct {
	Uploads []string    `json:"ids,omitempty"`
	Release []model.Run `json:"rel,omitempty"`
}
type doomed struct {
	b   uint64
	key string
	id  string
}

// complete 把一次上传的分片合成一个对象。
func complete(tx *shard.Tx, cmd model.Command) (any, error) {
	h, err := head[CompleteHead](cmd)
	if err != nil {
		return nil, model.Fatal(err)
	}
	uk := uploadKey(h.B, h.Key, h.Upload)
	if !tx.Covers(uk) {
		return nil, model.ErrMoved
	}
	up, err := getUpload(tx, h.B, h.Key, h.Upload)
	if err != nil {
		return nil, err
	}
	parts, err := listPartsTx(tx, h.B, h.Key, h.Upload)
	if err != nil {
		return nil, err
	}
	if len(parts) != len(h.Parts) {
		return nil, model.ErrInvalidPart
	}
	var size int64
	for i, p := range parts {
		if h.Parts[i].Number != p.Part.PartNumber || !sameETag(h.Parts[i].ETag, p.Part.ETag) {
			return nil, model.ErrInvalidPart
		}
		if i < len(parts)-1 && p.Part.Size < model.MinPartSize {
			return nil, model.ErrEntityTooSmall
		}
		size += p.Part.Size
	}
	info, err := getUsage(tx, h.B)
	if err != nil {
		return nil, err
	}
	old, _, err := loadObject(tx, h.B, h.Key)
	if err != nil {
		return nil, err
	}
	replaced := old.Obj.Key != ""
	growth := size
	if replaced {
		growth -= old.Obj.Size
	}
	if info.Quota > 0 && growth > 0 && info.Usage.Size+growth > info.Quota {
		return nil, model.NewQuotaError(info.Usage.Size, info.Quota, growth)
	}
	d := &deleter{tx: tx}
	if err := d.uploadOnly(h.B, h.Key, h.Upload); err != nil {
		return nil, err
	}
	if err := d.apply(); err != nil {
		return nil, err
	}
	// 分片的数据直接归对象：上面收集的「不再需要」其实还要用，撤回。
	release := old.Runs
	var runs []model.Run
	for _, p := range parts {
		runs = append(runs, p.Runs...)
	}
	// 合并的时候没另外指定，就沿用发起上传时给的类型和元数据。
	contentType, meta := h.ContentType, h.Meta
	if contentType == "" {
		contentType = up.ContentType
	}
	if len(meta) == 0 {
		meta = up.Meta
	}
	obj := model.Object{ID: h.ID, Bucket: up.Bucket, Key: up.Key, Size: size, ETag: completeETag(parts), ContentType: contentType, Meta: meta, LastModified: cmd.At}
	v, err := encodeObject(&objRec{Obj: obj, Runs: runs}, nil)
	if err != nil {
		return nil, model.Fatal(err)
	}
	if err := tx.Put(ObjKey(h.B, h.Key), v); err != nil {
		return nil, err
	}
	if !replaced {
		info.Usage.Objects++
	}
	info.Usage.Size += growth
	if err := putJSON(tx, UsageKey(h.B), info); err != nil {
		return nil, err
	}
	if !replaced {
		release = nil
	}
	return CompleteResult{Object: obj, Release: release}, nil
}

func listPartsTx(tx *shard.Tx, b uint64, key, upload string) ([]partRec, error) {
	base := uploadKey(b, key, upload)
	lo := append(append([]byte(nil), base...), 0, 'p')
	hi := append(append([]byte(nil), base...), 0, 'q') // 'q' 紧跟在 'p' 后面
	var parts []partRec
	err := tx.Scan(lo, hi, func(k []byte, val func() []byte) (bool, error) {
		var rec partRec
		if err := json.Unmarshal(val(), &rec); err != nil {
			return false, model.Fatal(err)
		}
		parts = append(parts, rec)
		return true, nil
	})
	return parts, err
}

// completeETag 算合并后对象的 ETag：各分片 ETag 的 MD5，后面带上分片数（S3 的写法是「MD5-分片数」）。
func completeETag(parts []partRec) string {
	sum := md5.New()
	for _, p := range parts {
		raw, err := hex.DecodeString(strings.Trim(p.Part.ETag, `"`))
		if err != nil || len(raw) != md5.Size {
			raw = []byte(p.Part.ETag) // 分片的 ETag 不是原样的 MD5：合成的 ETag 只保证唯一
		}
		sum.Write(raw)
	}
	return fmt.Sprintf("%s-%d", hex.EncodeToString(sum.Sum(nil)), len(parts))
}

func sameETag(want, have string) bool {
	return strings.EqualFold(strings.Trim(want, `"`), strings.Trim(have, `"`))
}

// retarget 把一条记录里的 Old 换成 New。记录已经不在了、或者里面已经没有 Old，就不动，返回 false。
func retarget(tx *shard.Tx, mv Move) (bool, error) {
	var key []byte
	if mv.Upload == "" {
		key = ObjKey(mv.B, mv.Key)
	} else {
		key = partKey(mv.B, mv.Key, mv.Upload, mv.Part)
	}
	if !tx.Covers(key) {
		return false, nil // 这一段已经跟着别的对象走了（比如刚分裂过）：新分区的控制器会再压一遍
	}
	v, ok, err := tx.Get(key)
	if err != nil || !ok {
		return false, err
	}
	if mv.Upload == "" {
		rec, inline, err := decodeObject(v)
		if err != nil {
			return false, model.Fatal(err)
		}
		if !swapRun(rec.Runs, mv.Old, mv.New) {
			return false, nil
		}
		out, err := encodeObject(&rec, inline)
		if err != nil {
			return false, model.Fatal(err)
		}
		return true, tx.Put(key, out)
	}
	var rec partRec
	if err := json.Unmarshal(v, &rec); err != nil {
		return false, model.Fatal(err)
	}
	if !swapRun(rec.Runs, mv.Old, mv.New) {
		return false, nil
	}
	return true, putJSON(tx, key, rec)
}

// swapRun 把 runs 里等于 old 的那一段换成 new。
func swapRun(runs []model.Run, old, new model.Run) bool {
	for i := range runs {
		if runs[i] == old {
			runs[i] = new
			return true
		}
	}
	return false
}

// prefixEndBytes 给出严格大于「所有以 b 开头的键」的最小键；b 全是 0xFF 时不存在，返回 nil（等于没有上界）。
func prefixEndBytes(b []byte) []byte {
	out := append([]byte(nil), b...)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i] != 0xFF {
			out[i]++
			return out[:i+1]
		}
	}
	return nil
}
