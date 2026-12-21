package objmeta

import (
	"gitee.com/xie-fanlei/arkos/internal/model"
	"gitee.com/xie-fanlei/arkos/internal/shard"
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

// SplitPoint 给一个分区找切分点：从头数起、字节数到 target 之后的第一个桶的开头。
//
// 只在桶和桶之间切。一个桶整个待在一个分区里：外面找分区是按桶找的（一个桶的用量记录落在哪个分区，
// 它的对象就都往哪个分区提交），列举和算用量也只问这一个分区。所以一个桶比自己那一半还大的时候，
// 是在它后面的那个桶开头切；数完了还没到别的桶（最大的那个桶排在最后）：就在它前面切。
// 前后都没有别的桶就不切（返回 nil）。
func SplitPoint(r *shard.Reader, target int64) ([]byte, error) {
	var (
		at      []byte
		last    []byte // 最后见到的那个桶的开头
		buckets int    // 见到几个桶
		crossed bool   // 已经数过 target 了，正在找下一个桶的开头
		b       uint64 // 正在数的这个桶
	)
	err := r.Scan(nil, nil, func(k []byte, val func() []byte) (bool, error) {
		e, ok := parseKey(k)
		if !ok {
			return true, nil
		}
		if e.bucket != b || buckets == 0 {
			// 用量记录可能还没建，所以切分点自己拼：这个桶的第一条记录的键。
			start := append([]byte(nil), UsageKey(e.bucket)...)
			if crossed && buckets > 0 {
				at = start
				return false, nil
			}
			if buckets > 0 {
				last = start
			}
			b, buckets = e.bucket, buckets+1
		}
		target -= int64(len(k) + len(val()))
		crossed = target <= 0
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	// 数完了还没到下一个桶的开头：最大的那个桶排在最后，就在它前面切（只有一个桶时 last 是空的，不切）。
	if at == nil {
		at = last
	}
	return at, nil
}
