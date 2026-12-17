package objmeta

import (
	"arkos/internal/model"
	"arkos/internal/shard"
)

// ScanFunc 在一个分区里从头到尾扫一遍（本机扫或者请别的节点扫都行），每条记录调一次 fn；fn 返回 false 就停。
type ScanFunc func(fn shard.Visit) error

// RunsIn 走访一个分区里落在某个卷上的全部数据段：每条记录（对象、或者一次上传的一个分片）调一次 fn，
// 给出它是谁的和它在这个卷里的那几段。压实一个卷之前靠它知道哪些数据还活着。fn 返回 false 就停。
func RunsIn(scan ScanFunc, vol string, fn func(ref Ref, runs []model.Run) (bool, error)) error {
	deliver := func(ref Ref, runs []model.Run) (bool, error) {
		mine := make([]model.Run, 0, len(runs))
		for _, run := range runs {
			if run.Vol == vol {
				mine = append(mine, run)
			}
		}
		if len(mine) == 0 {
			return true, nil
		}
		return fn(ref, mine)
	}
	return scan(func(k []byte, val func() []byte) (bool, error) {
		e, ok := parseKey(k)
		if !ok || e.isUse {
			return true, nil
		}
		v := val()
		if e.upload == "" {
			rec, _, err := decodeObject(v)
			if err != nil {
				return false, err
			}
			return deliver(Ref{Bucket: e.bucket, Key: e.name}, rec.Runs)
		}
		if e.part == 0 {
			return true, nil // 上传自己的记录：数据都在分片记录里
		}
		var rec partRec
		if err := decode(v, &rec); err != nil {
			return false, err
		}
		return deliver(Ref{Bucket: e.bucket, Key: e.name, Upload: e.upload, Part: e.part}, rec.Runs)
	})
}

// SplitPoint 给一个分区找切分点：从头数起、字节数到 target 之后的第一个「边界」键。
// 边界是一个桶的第一条记录，或者一个对象自己的记录——对象名里没有 0，所以一个对象的记录在键的顺序上是连着的，
// 从一个对象的记录前面切开，这个对象的东西才不会被分到两个分区里。
// 这个分区里找不到这样的边界（数据太少、或者就是一个很大的对象）时返回 nil。
func SplitPoint(r *shard.Reader, target int64) ([]byte, error) {
	var at []byte
	err := r.Scan(nil, nil, func(k []byte, val func() []byte) (bool, error) {
		if target > 0 {
			target -= int64(len(k) + len(val()))
			if target > 0 {
				return true, nil
			}
		}
		e, ok := parseKey(k)
		if ok && (e.isUse || (e.upload == "" && e.part == 0)) {
			at = append([]byte(nil), k...)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return at, nil
}
