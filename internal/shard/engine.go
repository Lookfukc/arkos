package shard

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"gitee.com/xie-fanlei/arkos/internal/model"

	"github.com/cockroachdb/pebble"
)

// Root 是根分区的编号。根分区只有一个，存用户、密钥、桶目录、分区表、卷表、节点名册。
const Root uint64 = 0

// 引擎里的键按首字节分成三段：
//
//	[0x00, "o")   根分区
//	["o",  0xC0)  对象分区（按「桶编号 + 对象名」的范围再切）
//	[0xC0, …]     各分区的内部记录：0xC0 + 分区编号(8 字节) + 0x00 + 名字
//
// 对象分区的键都以 "o" 开头，切分点只能落在 "o/…" 里面，根分区不会被切到。
const (
	objStart  = "o"
	ctlPrefix = 0xC0
)

// Range 是一个分区在引擎里管的那段键：[Start, End)。
type Range struct {
	ID    uint64 `json:"id"`
	Kind  string `json:"kind"`
	Start []byte `json:"start"`
	End   []byte `json:"end"`
}

// Engine 是本机的一份元数据：所有分区共用一个库，分区只是库里的一段键范围。
type Engine struct {
	db   *pebble.DB
	path string
	log  *slog.Logger
}

// memTableBytes 是元数据库的内存表（写进来的数据先攒在这里，满了才整份落盘）的默认大小。
// 盘慢的机器上小一点更好：实测虚拟盘上从 64 MiB 换成 16 MiB，尾延迟从 9.4 秒降到 3.4 秒、Raft 日志落盘
// 最慢一次从 8.4 秒降到 2.7 秒；因为内存表一大，落盘那一回要写的就多，和卷、日志抢同一块盘的时间就长。
// 代价是落盘更勤、压实更多，空闲时占用多几十 MB。ARKOS_ENGINE_MEMTABLE_MB 可改。
const memTableBytes = 64 << 20

// OpenEngine 打开（或新建）dir 下的元数据库。memTable 为 0 用默认大小。
func OpenEngine(dir string, log *slog.Logger, memTable int64) (*Engine, error) {
	if memTable <= 0 {
		memTable = memTableBytes
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	cache := pebble.NewCache(512 << 20)
	defer cache.Unref() // 库自己留了一份引用，我们这一份交回去
	opts := &pebble.Options{
		Cache:                       cache,
		MemTableSize:                uint64(memTable),
		MemTableStopWritesThreshold: 4,
		L0CompactionThreshold:       4,
		// 后台同时压实的路数。默认按核数给，这里收到 2：压实和前面的写入（卷、日志）抢的是同一块盘，
		// 路数多了写入的尾延迟明显变长，而压实的总字节数并不会因此变少。
		MaxConcurrentCompactions: func() int { return 2 },
		BytesPerSync:             1 << 22,
		Logger:                   pebbleLogger{log: log},
		EventListener: &pebble.EventListener{
			// 写入要等后台腾地方（刷盘、压实跟不上）的时候记一条：这时候所有提交都停着，
			// 对外就是「一批请求一起卡住又一起回」，不留下记录就查不出是谁挡的。
			WriteStallBegin: func(info pebble.WriteStallBeginInfo) {
				log.Warn("元数据库暂停写入，在等后台腾地方", "reason", info.Reason)
			},
			FlushEnd: func(info pebble.FlushInfo) {
				if info.Duration >= verySlow {
					log.Warn("元数据库刷盘很慢", "ms", info.Duration.Milliseconds(), "bytes", info.InputBytes)
				}
			},
			CompactionEnd: func(info pebble.CompactionInfo) {
				if info.Duration >= verySlow {
					log.Warn("元数据库压实很慢", "ms", info.Duration.Milliseconds(), "level", info.Output.Level)
				}
			},
		},
	}
	db, err := pebble.Open(dir, opts)
	if err != nil {
		return nil, fmt.Errorf("打开元数据库失败: %w", err)
	}
	return &Engine{db: db, path: dir, log: log}, nil
}

func (e *Engine) Close() error { return e.db.Close() }

// Ctl 给出一个分区某条内部记录的键。
func Ctl(id uint64, name string) []byte {
	k := make([]byte, 0, 10+len(name))
	k = append(k, ctlPrefix)
	k = model.PutId(k, id)
	k = append(k, 0)
	return append(k, name...)
}

// ctlRange 给出一个分区全部内部记录的键范围。
func ctlRange(id uint64) ([]byte, []byte) {
	lo := append([]byte{ctlPrefix}, model.IdKey(id)...)
	hi := append([]byte{ctlPrefix}, model.IdKey(id+1)...)
	return lo, hi
}

// bounds 给出分区实际管的键范围：根分区是整段 [0x00, "o")，对象分区是 ["o", 0xC0) 里它自己那一段。
func (r Range) bounds() (lo, hi []byte) {
	if r.ID == Root {
		return []byte{0}, []byte(objStart)
	}
	lo = append([]byte{}, r.Start...)
	if bytes.Compare(lo, []byte(objStart)) < 0 {
		lo = []byte(objStart)
	}
	hi = append([]byte{}, r.End...)
	if len(hi) == 0 || hi[0] >= ctlPrefix {
		hi = []byte{ctlPrefix}
	}
	return lo, hi
}

func (r Range) has(key []byte) bool {
	lo, hi := r.bounds()
	return bytes.Compare(key, lo) >= 0 && bytes.Compare(key, hi) < 0
}

// Marker 读出一个分区在本机已经应用到的日志位置。没记过按 0 算。
func (e *Engine) Marker(id uint64) uint64 {
	v, closer, err := e.db.Get(Ctl(id, "a"))
	if err != nil {
		return 0
	}
	defer closer.Close()
	if len(v) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

// SetMarker 在一个批次里记下「应用到了哪」。它和这条日志的数据在同一个批次里：要么一起在，要么一起不在。
func SetMarker(b *pebble.Batch, id, index uint64) error {
	return b.Set(Ctl(id, "a"), model.IdKey(index), nil)
}

// Clear 把一个分区的键全部删掉并落盘。副本发现自己这段范围里的数据不可信时用它。
// pinMarker 把「应用到了哪」记成 index 和现在两者里较大的那个，并且落盘。拍快照之前调一次：
// 这一次落盘把之前所有没落盘的提交都带下去了，收到快照的人才敢按这个位置跳过重放的日志。
func (e *Engine) pinMarker(id, index uint64) error {
	if cur := e.Marker(id); cur >= index {
		index = cur
	}
	b := e.db.NewBatch()
	defer b.Close()
	if err := SetMarker(b, id, index); err != nil {
		return model.Fatal(err)
	}
	return b.Commit(pebble.Sync)
}

func (e *Engine) Clear(rng Range) error {
	lo, hi := rng.bounds()
	if err := e.db.DeleteRange(lo, hi, pebble.Sync); err != nil {
		return model.Fatal(err)
	}
	clo, chi := ctlRange(rng.ID)
	if err := e.db.DeleteRange(clo, chi, pebble.Sync); err != nil {
		return model.Fatal(err)
	}
	return nil
}

// Size 给出库里某个范围的键值总字节数的近似值（去掉前缀长度之后按 1 万个键抽样估计太粗，这里直接数）。
func (e *Engine) Size(rng Range) (bytes_ int64, keys int64, err error) {
	lo, hi := rng.bounds()
	s := e.db.NewSnapshot()
	defer s.Close()
	it, err := s.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: hi})
	if err != nil {
		return 0, 0, model.Fatal(err)
	}
	defer it.Close()
	for valid := it.First(); valid; valid = it.Next() {
		keys++
		bytes_ += int64(len(it.Key()) + len(it.Value()))
	}
	return bytes_, keys, model.Fatal(it.Error())
}

// ApproxSize 粗略给出一段范围占了多少磁盘字节。按文件算：文件跨出这段范围的整个算进去，所以只会多不会少；
// 还没落成文件的（在内存和预写日志里的）另算一份加进去——分不清是哪个分区的，整个库的都算——这样刚写进去的
// 也算数，不然头几十 MB 写进去之后粗估一直是 0。用来先筛一遍，明显不到线的就不用一段一段去数。
func (e *Engine) ApproxSize(rng Range) int64 {
	lo, hi := rng.bounds()
	n, _ := e.db.EstimateDiskUsage(lo, hi)
	if n > 1<<62 {
		n = 0
	}
	if m := e.db.Metrics(); m != nil {
		if extra := m.WAL.Size + m.MemTable.Size; n+extra > n && n+extra <= 1<<62 {
			n += extra
		}
	}
	return int64(n)
}

// ---- 只读视图 ----

// Reader 是一个分区在某一时刻的只读视图。
type Reader struct {
	s  *pebble.Snapshot
	lo []byte
	hi []byte
}

// Snapshot 开一个只读视图；用完要 Close。
func (e *Engine) Snapshot(rng Range) (*Reader, error) {
	lo, hi := rng.bounds()
	return &Reader{s: e.db.NewSnapshot(), lo: lo, hi: hi}, nil
}

func (r *Reader) Close() error { return r.s.Close() }

// Covers 说明这个键是不是落在快照所属分区的范围里。不在的话读出来的「没有」不算数：分区刚分裂过，调用方要重查分区表。
func (r *Reader) Covers(key []byte) bool {
	return bytes.Compare(key, r.lo) >= 0 && bytes.Compare(key, r.hi) < 0
}

// Get 取一个键的值。键在分区范围之外或者不存在，都返回 (nil, false, nil)。
func (r *Reader) Get(key []byte) ([]byte, bool, error) {
	return getFrom(r.s, r.lo, r.hi, key)
}

// Visit 是走访一个键时的回调：key 是拷贝，val 取这个键的值（值只在回调返回之前有效，用之前别挪迭代器）。
// 值按需取：只想看键的走访（比如找进行中的上传）不会把每个对象的值都读出来。
type Visit func(key []byte, val func() []byte) (bool, error)

// Scan 按键从小到大遍历 [lo, hi)。lo 为空表示从分区范围的第一个键开始，hi 为空表示到最后一个。
// fn 返回 false 就停。
func (r *Reader) Scan(lo, hi []byte, fn Visit) error {
	lo, hi, ok := clamp(r.lo, r.hi, lo, hi)
	if !ok {
		return nil
	}
	it, err := r.s.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: hi})
	if err != nil {
		return model.Fatal(err)
	}
	defer it.Close()
	return scanIter(it, false, fn)
}

// Reverse 从大到小遍历 [lo, hi)。
func (r *Reader) Reverse(lo, hi []byte, fn Visit) error {
	lo, hi, ok := clamp(r.lo, r.hi, lo, hi)
	if !ok {
		return nil
	}
	it, err := r.s.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: hi})
	if err != nil {
		return model.Fatal(err)
	}
	defer it.Close()
	return scanIter(it, true, fn)
}

// Prefix 遍历以 p 开头的全部键，fn 拿到的是去掉前缀之后的那一段键。
func (r *Reader) Prefix(p []byte, fn Visit) error {
	return r.Scan(p, prefixEnd(p), func(key []byte, val func() []byte) (bool, error) {
		return fn(key[len(p):], val)
	})
}

// ---- 写事务 ----

// Tx 是状态机应用一条日志期间的读写口：读得到这条日志里前面的命令和这一条命令自己写进去的东西
// （读的就是那个还没提交的批次）。一条命令失败时只撤掉它自己写过的键，撤回的依据是写之前先记下的旧值。
type Tx struct {
	rng  Range
	b    *pebble.Batch
	undo []undoOp
	end  []byte // 分区的新上界：分裂时由状态机设置，提交之后才生效
}

type undoOp struct {
	key []byte
	val []byte
	had bool
}

func (e *Engine) newTx(rng Range) *Tx {
	// 带索引的批次：一条命令里写了什么，后面的命令和撤销（见 save / Rollback）都要按键读回来。
	return &Tx{rng: rng, b: e.db.NewIndexedBatch()}
}

// Begin 开始一条命令：从这以后写的键在 Rollback 时会被撤回。
func (t *Tx) Begin() { t.undo = t.undo[:0] }

// Resize 缩小分区的上界（分裂之后）。状态机在应用分裂那条日志时调用；提交成功才生效。
func (t *Tx) Resize(end []byte) { t.end = append(t.end[:0], end...) }

// Resized 给出这条日志设下的新上界；没有就是 nil。
func (t *Tx) Resized() []byte { return t.end }

// Rollback 撤回这一条命令写过的键。
func (t *Tx) Rollback() {
	for i := len(t.undo) - 1; i >= 0; i-- {
		u := t.undo[i]
		if u.had {
			_ = t.b.Set(u.key, u.val, nil)
		} else {
			_ = t.b.Delete(u.key, nil)
		}
	}
	t.undo = t.undo[:0]
}

// Commit 记下「应用到了哪」并提交整条日志（不单独落盘：日志本体在 Raft 那边已经落了盘，重启后重放得到）。
func (t *Tx) Commit(index uint64) error {
	if err := SetMarker(t.b, t.rng.ID, index); err != nil {
		return model.Fatal(err)
	}
	if err := t.b.Commit(pebble.NoSync); err != nil {
		return model.Fatal(err)
	}
	return nil
}

// Discard 丢掉还没提交的东西，把批次交回池子。
func (t *Tx) Discard() { _ = t.b.Close() }

// Get 取一个键的值。键在分区范围之外或者不存在，都返回 (nil, false, nil)。
func (t *Tx) Get(key []byte) ([]byte, bool, error) {
	lo, hi := t.rng.bounds()
	return getFrom(t.b, lo, hi, key)
}

// Put 写一个键。键必须在分区的范围里：范围之外的键属于别的分区，写了会和那边的数据对不上。
func (t *Tx) Put(key, val []byte) error {
	if !t.rng.has(key) {
		return model.Fatal(fmt.Errorf("状态机要写分区范围之外的键 %x", key))
	}
	if err := t.save(key); err != nil {
		return model.Fatal(err)
	}
	if err := t.b.Set(key, val, nil); err != nil {
		return model.Fatal(err)
	}
	return nil
}

// Del 删一个键。
func (t *Tx) Del(key []byte) error {
	if !t.rng.has(key) {
		return model.Fatal(fmt.Errorf("状态机要删分区范围之外的键 %x", key))
	}
	if err := t.save(key); err != nil {
		return model.Fatal(err)
	}
	if err := t.b.Delete(key, nil); err != nil {
		return model.Fatal(err)
	}
	return nil
}

// save 记下一个键写之前的样子。
func (t *Tx) save(key []byte) error {
	v, closer, err := t.b.Get(key)
	switch {
	case errors.Is(err, pebble.ErrNotFound):
		t.undo = append(t.undo, undoOp{key: append([]byte(nil), key...)})
	case err != nil:
		return err
	default:
		t.undo = append(t.undo, undoOp{key: append([]byte(nil), key...), val: append([]byte(nil), v...), had: true})
		if closer != nil {
			closer.Close()
		}
	}
	return nil
}

// Covers 说明一个键是不是归这个分区管。范围之外的键读出来都是「不存在」，所以状态机动手之前要先问这一句，
// 不然会把「不归我管」当成「没有」。
func (t *Tx) Covers(key []byte) bool { return t.rng.has(key) }

// Bounds 给出分区现在的范围 [lo, hi)。
func (t *Tx) Bounds() (lo, hi []byte) { return t.rng.bounds() }

// Scan 同 Reader.Scan。迭代的时候不要改批次：要删的键先收集起来，扫完再删。
func (t *Tx) Scan(lo, hi []byte, fn Visit) error {
	blo, bhi := t.rng.bounds()
	lo, hi, ok := clamp(blo, bhi, lo, hi)
	if !ok {
		return nil
	}
	it, err := t.b.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: hi})
	if err != nil {
		return model.Fatal(err)
	}
	defer it.Close()
	return scanIter(it, false, fn)
}

// Prefix 同 Reader.Prefix。
func (t *Tx) Prefix(p []byte, fn Visit) error {
	return t.Scan(p, prefixEnd(p), func(key []byte, val func() []byte) (bool, error) {
		return fn(key[len(p):], val)
	})
}

// getFrom 在 [lo, hi) 里取一个键；src 可以是快照，也可以是带索引的批次。
func getFrom(src pebble.Reader, lo, hi, key []byte) ([]byte, bool, error) {
	if bytes.Compare(key, lo) < 0 || bytes.Compare(key, hi) >= 0 {
		return nil, false, nil
	}
	v, closer, err := src.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, model.Fatal(err)
	}
	out := append([]byte(nil), v...)
	if closer != nil {
		closer.Close()
	}
	return out, true, nil
}

// clamp 把 [lo, hi) 和分区的范围取交集；没有交集返回 false。
func clamp(rlo, rhi, lo, hi []byte) ([]byte, []byte, bool) {
	if len(lo) == 0 || bytes.Compare(lo, rlo) < 0 {
		lo = rlo
	}
	if len(hi) == 0 || hi[0] >= ctlPrefix || bytes.Compare(hi, rhi) > 0 {
		hi = rhi
	}
	return lo, hi, bytes.Compare(lo, hi) < 0
}

// prefixEnd 给出「所有以 p 开头的键」的上界。p 全是 0xFF 时没有这样的上界，返回 nil。
func prefixEnd(p []byte) []byte {
	end := append([]byte{}, p...)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 0xFF {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}

func scanIter(it *pebble.Iterator, reverse bool, fn Visit) error {
	more := true
	if reverse {
		for valid := it.Last(); valid && more; valid = it.Prev() {
			var err error
			if more, err = fn(append([]byte(nil), it.Key()...), it.Value); err != nil {
				return err
			}
		}
	} else {
		for valid := it.First(); valid && more; valid = it.Next() {
			var err error
			if more, err = fn(append([]byte(nil), it.Key()...), it.Value); err != nil {
				return err
			}
		}
	}
	if err := it.Error(); err != nil {
		return model.Fatal(err)
	}
	return nil
}

// ---- 快照 ----
//
// 快照是一个顺序流：一段固定长的头，然后一条条记录。
//
//	"ARKSNAP1"   8 字节
//	分区编号     8 字节大端
//	日志位置     8 字节大端（快照里含有的最新一条日志的序号）
//	记录…        键长度(变长) 键 值长度(变长) 值，直到结尾

var snapMagic = []byte("ARKSNAP1")

// Dump 把一个分区范围内的全部键值写成快照流。index 是这份快照对应的日志位置。
// 读的是一个一致的视图：状态机这时候还在往前走，流里的内容不早于这个位置。
func (e *Engine) Dump(rng Range, index uint64, w io.Writer) error {
	lo, hi := rng.bounds()
	clo, chi := ctlRange(rng.ID)
	s := e.db.NewSnapshot()
	defer s.Close()
	bw := bufio.NewWriterSize(w, 1<<20)
	head := make([]byte, 0, 24)
	head = append(head, snapMagic...)
	head = model.PutId(head, rng.ID)
	head = model.PutId(head, index)
	if _, err := bw.Write(head); err != nil {
		return err
	}
	for _, span := range [][2][]byte{{clo, chi}, {lo, hi}} {
		it, err := s.NewIter(&pebble.IterOptions{LowerBound: span[0], UpperBound: span[1]})
		if err != nil {
			return model.Fatal(err)
		}
		err = func() error {
			defer it.Close()
			for valid := it.First(); valid; valid = it.Next() {
				if err := writeEntry(bw, it.Key(), it.Value()); err != nil {
					return err
				}
			}
			return model.Fatal(it.Error())
		}()
		if err != nil {
			return err
		}
	}
	return bw.Flush()
}

func writeEntry(w *bufio.Writer, key, val []byte) error {
	var lb [binary.MaxVarintLen32]byte
	n := binary.PutUvarint(lb[:], uint64(len(key)))
	if _, err := w.Write(lb[:n]); err != nil {
		return err
	}
	if _, err := w.Write(key); err != nil {
		return err
	}
	n = binary.PutUvarint(lb[:], uint64(len(val)))
	if _, err := w.Write(lb[:n]); err != nil {
		return err
	}
	_, err := w.Write(val)
	return err
}

// restoreBatch 是恢复快照时一批写多少：攒到 32 MiB 就交出去，内存里不攒整个分区。
const restoreBatch = 32 << 20

// restoreFlag 是「这个分区有一次恢复做到一半」的标记键。它放在 0xFF 开头的一段，不在任何分区的范围里，
// 所以恢复时清空分区不会把它清掉。动第一行数据之前先把它落盘，全部写完、位置落盘的那一批里再删掉它。
// 中途崩溃重启后只要它还在，就知道引擎里这段范围的数据不可信，要对着快照文件重来一遍。
func restoreFlag(id uint64) []byte { return append([]byte{0xFF}, model.IdKey(id)...) }

// Restoring 给出做到一半的那次恢复对应的日志位置；0 表示没有。
func (e *Engine) Restoring(id uint64) uint64 {
	v, closer, err := e.db.Get(restoreFlag(id))
	if err != nil {
		return 0
	}
	defer closer.Close()
	if len(v) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

// Restore 用一份快照流整体替换一个分区的键值，并把「应用到了哪」对到快照的位置上。
// 快照的位置不比本机记的新时什么都不做，也不读剩下的内容（调用的一方把流关掉就行）。返回本机现在的位置。
func (e *Engine) Restore(rng Range, r io.Reader) (id, index uint64, err error) {
	head := make([]byte, 24)
	if _, err = io.ReadFull(r, head); err != nil {
		return 0, 0, err
	}
	if !bytes.Equal(head[:8], snapMagic) {
		return 0, 0, errors.New("快照的文件头不对")
	}
	id, index = binary.BigEndian.Uint64(head[8:16]), binary.BigEndian.Uint64(head[16:24])
	if id != rng.ID {
		return 0, 0, fmt.Errorf("快照属于分区 %d，这里是分区 %d", id, rng.ID)
	}
	if cur := e.Marker(id); cur >= index {
		// 不读剩下的内容。节点启动的时候 Raft 库总会把最新的一份快照交给这里，哪怕本机早就有比它新的数据；
		// 读完只是白读，而分区大了之后一份快照上 GB（2026-12-20 实测：1.9 GB 的快照读一遍 12 秒，
		// 节点要等这么久才能开始对外服务）。
		return id, cur, nil
	}
	// 先立标记再动数据。
	if err = e.db.Set(restoreFlag(id), model.IdKey(index), pebble.Sync); err != nil {
		return 0, 0, model.Fatal(err)
	}
	br := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(head), r), 1<<20)
	if _, err = io.ReadFull(br, head); err != nil {
		return 0, 0, err
	}
	lo, hi := rng.bounds()
	clo, chi := ctlRange(id)
	if err = e.db.DeleteRange(lo, hi, pebble.NoSync); err != nil {
		return 0, 0, model.Fatal(err)
	}
	if err = e.db.DeleteRange(clo, chi, pebble.NoSync); err != nil {
		return 0, 0, model.Fatal(err)
	}
	b := e.db.NewBatch()
	defer b.Close()
	size := 0
	for {
		key, err := readEntry(br)
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0, err
		}
		val, err := readEntry(br)
		if err != nil {
			return 0, 0, err
		}
		if err := b.Set(key, val, nil); err != nil {
			return 0, 0, model.Fatal(err)
		}
		size += len(key) + len(val)
		if size >= restoreBatch {
			if err := b.Commit(pebble.NoSync); err != nil {
				return 0, 0, model.Fatal(err)
			}
			b.Reset()
			size = 0
		}
	}
	// 位置和「恢复完成」在最后一批里一起落盘。
	if err := b.Delete(restoreFlag(id), nil); err != nil {
		return 0, 0, model.Fatal(err)
	}
	if err := SetMarker(b, id, index); err != nil {
		return 0, 0, model.Fatal(err)
	}
	if err := b.Commit(pebble.Sync); err != nil {
		return 0, 0, model.Fatal(err)
	}
	return id, index, nil
}

// ReadHead 读一个快照流开头的分区编号和日志位置，不消费流。
func ReadHead(r io.Reader) (id, index uint64, err error) {
	head := make([]byte, 24)
	if _, err = io.ReadFull(r, head); err != nil {
		return 0, 0, err
	}
	if !bytes.Equal(head[:8], snapMagic) {
		return 0, 0, errors.New("快照的文件头不对")
	}
	return binary.BigEndian.Uint64(head[8:16]), binary.BigEndian.Uint64(head[16:24]), nil
}

// readEntry 读一条「长度 + 内容」。内容开头没有字节（正好读完一条记录之后）按结尾处理。
func readEntry(r *bufio.Reader) ([]byte, error) {
	n, first := uint64(0), true
	for shift := uint(0); ; shift += 7 {
		c, err := r.ReadByte()
		if err != nil {
			if err == io.EOF && first {
				return nil, io.EOF
			}
			if err == io.EOF {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		first = false
		if shift >= 63 || n > 1<<32 {
			return nil, errors.New("快照里的记录长度不对")
		}
		n |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			break
		}
	}
	if n == 0 || n > 1<<32-1 {
		return nil, errors.New("快照里的记录长度不对")
	}
	buf := make([]byte, int(n))
	if _, err := io.ReadFull(r, buf); err != nil {
		if err == io.EOF {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return buf, nil
}

// pebbleLogger 把 Pebble 自己的日志接到本程序的日志上。它说的都是整理文件这类内部过程，记到 Debug。
type pebbleLogger struct{ log *slog.Logger }

func (l pebbleLogger) Infof(format string, args ...interface{}) {
	l.log.Debug("元数据库: " + fmt.Sprintf(format, args...))
}

func (l pebbleLogger) Errorf(format string, args ...interface{}) {
	l.log.Error("元数据库: " + fmt.Sprintf(format, args...))
}

// Fatalf 是 Pebble 遇到了没法继续的错。它自己不会退回来，这里把进程停掉：带着坏掉的元数据继续跑只会更糟。
func (l pebbleLogger) Fatalf(format string, args ...interface{}) {
	l.log.Error("元数据库: " + fmt.Sprintf(format, args...))
	panic("pebble: " + fmt.Sprintf(format, args...))
}
