// Package volume 管数据卷：只追加的文件，一个集群里有很多个，每个在几个节点上各有一份。
//
// 卷里是一条一条的记录，记完一条接一条，不改也不动：
//
//	[记录头 32 字节][数据]
//
// 元数据里记的是「哪个卷、从哪个字节开始、多长、校验值」，读的时候按位置取、核对校验值。
// 往卷里写只有一个地方：这个卷的主副本（某个节点）。主副本先写自己这一份，同时推给其余副本，
// 每一份都落了盘才算写进去。哪个副本没推成，就把它记下来，不再给它推——之后由控制器把它换掉。
//
// 删对象不动卷里的数据，只是往这个卷的「作废清单」里记一笔哪些位置不要了。
// 一个卷写满了就封口；封口的卷里作废的多了，控制器把还活着的数据搬到新卷，然后整个删掉。
package volume

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"arkos/internal/model"
)

// 记录头 32 字节：魔数 2、版本 1、标志 1、保留 4、数据偏移 8、长度 8、校验值 4、保留 4。
const (
	HeaderSize = 32
	ver        = 1
	// MaxBlock 是一条记录最多装多少数据。
	MaxBlock = 8 << 20
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Crc 算一段数据的校验值。
func Crc(b []byte) uint32 { return crc32.Checksum(b, crcTable) }

var (
	// ErrGone：要读的位置不在卷里（卷被删了或者重新建过）。
	ErrGone = errors.New("volume record is gone")
	// ErrCorrupt：卷里这个位置的数据对不上记录头——盘上的文件坏了。
	ErrCorrupt = errors.New("volume record is corrupt")
	// ErrStale：副本少了一条记录，跟不上主副本了。
	ErrStale = errors.New("volume replica is stale")
)

// Store 是本机的全部数据卷。
type Store struct {
	dir  string // 卷文件都在这里
	node string // 本机节点名
	log  *slog.Logger
	// sign 给发往别的节点的请求签名；nil 表示不签。
	sign func(*http.Request)
	// bad 在某个副本跟不上、坏了的时候调（卷号、节点地址）：这之后不再给它推数据。
	bad func(vol, addr string)

	mu   sync.Mutex
	vols map[string]*Vol

	// self 是本机内部端口的地址：补拷成功之后告诉对方「我跟上了」，对方用它认出是哪一个副本。
	self string
	// behind 记着哪些卷本机这一份中间缺了一段（主副本推过来一条，序号比本机期望的大）。
	// 缺了开头或中间的卷靠推是补不齐的，要整卷重新拷（见 Sync）。
	bmu    sync.Mutex
	behind map[string]bool

	client *http.Client
}

// SetSelf 记下本机内部端口的地址。
func (s *Store) SetSelf(addr string) { s.self = addr }

// Behind 说明本机这一份卷是不是缺了一段、在等整卷重新拷。
func (s *Store) Behind(id string) bool {
	s.bmu.Lock()
	defer s.bmu.Unlock()
	return s.behind[id]
}

func (s *Store) markBehind(id string) {
	s.bmu.Lock()
	s.behind[id] = true
	s.bmu.Unlock()
}

func (s *Store) clearBehind(id string) {
	s.bmu.Lock()
	delete(s.behind, id)
	s.bmu.Unlock()
}

// BadReps 给出主副本这边「跟不上了、不再给它推」的副本地址。
func (s *Store) BadReps(vol string) []string {
	v, ok := s.get(vol)
	if !ok {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]string, 0, len(v.bad))
	for a := range v.bad {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// ForgetBad 把不在 keep 里的那些「跟不上了」的记录去掉：卷的副本名单换了之后调。
func (s *Store) ForgetBad(vol string, keep ...string) {
	v, ok := s.get(vol)
	if !ok {
		return
	}
	v.mu.Lock()
	for a := range v.bad {
		if !slices.Contains(keep, a) {
			delete(v.bad, a)
		}
	}
	v.mu.Unlock()
}

// Open 打开本机的卷目录，把已有的卷一个个检查一遍（末尾写了一半的记录截掉）。
// node 是本机节点名，用来生成新卷的编号。
func Open(dir, node string, log *slog.Logger, sign func(*http.Request), bad func(vol, addr string)) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dir: dir, node: node, log: log.With("component", "volume"), sign: sign, bad: bad,
		vols: map[string]*Vol{}, behind: map[string]bool{},
		client: &http.Client{
			Transport: &http.Transport{MaxIdleConnsPerHost: 16, IdleConnTimeout: 2 * time.Minute, ResponseHeaderTimeout: 60 * time.Second},
		},
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".vol") {
			continue
		}
		id := strings.TrimSuffix(name, ".vol")
		v, err := s.open(id)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("打开卷 %s: %w", id, err)
		}
		if n := v.TruncateTorn(); n > 0 {
			s.log.Warn("卷的末尾有写了一半的记录，已经截掉", "vol", id, "bytes", n)
		}
	}
	return s, nil
}

// Close 关掉全部卷文件。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first error
	for _, v := range s.vols {
		if err := v.f.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (s *Store) path(id string) string { return filepath.Join(s.dir, id+".vol") }

// open 打开（或新建）一个卷，登记进表里。
func (s *Store) open(id string) (*Vol, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.vols[id]; ok {
		return v, nil
	}
	f, err := os.OpenFile(s.path(id), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	v := &Vol{id: id, f: f, void: map[int64]int64{}, bad: map[string]bool{}}
	v.idle.L = &v.mu
	v.order.L = &v.mu
	v.arrive.L = &v.mu
	if err := v.load(); err != nil {
		f.Close()
		return nil, err
	}
	// 上一次没收完留下的残尾现在就截掉，打开着的卷始终是完好的记录。
	v.TruncateTorn()
	s.vols[id] = v
	return v, nil
}

// get 取一个已经打开的卷。
func (s *Store) get(id string) (*Vol, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.vols[id]
	return v, ok
}

// Owner 说明卷里的一条记录是谁的：压实的时候靠它在元数据里查这条记录还活不活着。
type Owner struct {
	Bucket string // 桶名
	Key    string // 对象名
	Upload string // 分片上传号（对象本身的时候是空的）
	Part   int    // 分片号
}

// Vol 是一个卷在本机的那一份。
type Vol struct {
	id string
	f  *os.File

	// wmu 让副本这一头一次只收一批（见 appendStream）；主副本那一头一批一批往外写靠 flushing。
	wmu sync.Mutex
	mu  sync.Mutex
	n   int64           // 文件里完好记录的总长度
	seq uint64          // 下一条记录的序号（第几条），也就是已经有了几条
	bad map[string]bool // 主副本用：哪些副本跟不上了，不再给它们推
	// void 是作废清单：偏移 → 长度。只在本机内存里，启动时从 <卷号>.void 读回来。
	void map[int64]int64
	// starts 是每条记录的记录头在文件里的位置：给缺了的副本补记录时按序号找位置用。
	starts []int64

	// 攒批（主副本那一头）。同时来的写入先排队，由第一个到的协程合成一批写出本机、推给副本，
	// 一批只落一次盘。排队期间位置已经定好了（见 enqueue），落的顺序就是排队的顺序。
	// 排队的 + 正在落的那一批里的，位置都不许撞：enqueue 按下面的仨数顺下来。
	queue    []*pending
	queued   int64 // 还在排队里的记录一共占多少字节（含记录头）
	pend     int64 // 已经拿去落、还没公布的那几批占多少字节（含记录头）
	pendN    int   // 那几批里有几条记录
	dead     error // 本机写坏了：这个卷不再收写入，换一个卷
	flusher  bool  // 有协程在负责从队里拿批次
	inflight int   // 正在落的批数（不超过 maxInFlight）
	// idle：有一批落完了，叫等着的取批协程再看一眼。order：前面那批公布了，叫后面的按次序公布。
	// arrive：又有记录排进队了，叫正在攒批的那一个再看一眼。
	idle, order, arrive sync.Cond
}

// pending 是一条排着队等落盘的记录。done 关闭时 err、failed 已经填好。
type pending struct {
	seq    uint64
	off    int64 // 数据在文件里的位置
	data   []byte
	failed []string
	err    error
	done   chan struct{}
}

// ID 是卷编号。
func (v *Vol) ID() string { return v.id }

// load 量出文件长度、数出记录条数，把作废清单读进来。
func (v *Vol) load() error {
	st, err := v.f.Stat()
	if err != nil {
		return err
	}
	v.n = st.Size()
	v.starts, _, err = scanRecords(v.f, v.n)
	v.seq = uint64(len(v.starts))
	if err != nil {
		return err
	}
	v.void, err = loadVoid(voidPath(v.f.Name()))
	return err
}

// countRecords 从头数一遍记录，返回条数、最后一条完好记录的末尾、遇到的第一个问题。
func countRecords(f *os.File, n int64) (seq uint64, good int64, err error) {
	var starts []int64
	starts, good, err = scanRecords(f, n)
	return uint64(len(starts)), good, err
}

// scanRecords 从头走一遍记录，记下每条记录头的位置，返回最后一条完好记录的末尾、遇到的第一个问题。
// 文件末尾写了一半的记录不算问题：按完好记录的末尾截掉就行。中间坏了才是真坏了。
func scanRecords(f *os.File, n int64) (starts []int64, good int64, err error) {
	var h [HeaderSize]byte
	pos := int64(0)
	for pos < n {
		if n-pos < HeaderSize {
			break
		}
		if _, err := f.ReadAt(h[:], pos); err != nil {
			return starts, pos, err
		}
		l := int64(binary.BigEndian.Uint64(h[16:24]))
		if h[0] != 'A' || h[1] != 'R' || h[2] != ver || int64(binary.BigEndian.Uint64(h[8:16])) != pos+HeaderSize || l <= 0 || l > MaxBlock || pos+HeaderSize+l > n {
			if pos+HeaderSize+l > n && h[0] == 'A' && h[1] == 'R' {
				break // 末尾这条写了一半
			}
			return starts, pos, fmt.Errorf("%w: 记录头对不上（位置 %d）", ErrCorrupt, pos)
		}
		starts = append(starts, pos)
		pos += HeaderSize + l
	}
	return starts, pos, nil
}

// TruncateTorn 把末尾写了一半的记录截掉，返回截掉多少字节。
func (v *Vol) TruncateTorn() int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	starts, good, err := scanRecords(v.f, v.n)
	if err != nil || good >= v.n {
		return 0
	}
	if err := v.f.Truncate(good); err != nil {
		return 0
	}
	n := v.n - good
	v.n, v.starts, v.seq = good, starts, uint64(len(starts))
	return n
}

// Length 是文件现在的长度。
func (v *Vol) Length() int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.n
}

func voidPath(vol string) string { return strings.TrimSuffix(vol, ".vol") + ".void" }

// loadVoid 读作废清单；文件不存在就当空的。
func loadVoid(path string) (map[int64]int64, error) {
	m := map[int64]int64{}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return m, nil
		}
		return nil, err
	}
	for i := 0; i+16 <= len(b); i += 16 {
		m[int64(binary.BigEndian.Uint64(b[i:i+8]))] = int64(binary.BigEndian.Uint64(b[i+8 : i+16]))
	}
	return m, nil
}

// ---- 写 ----

func putHeader(h []byte, off, l int64, crc uint32) {
	for i := range h {
		h[i] = 0
	}
	h[0], h[1], h[2] = 'A', 'R', ver
	binary.BigEndian.PutUint64(h[8:16], uint64(off))
	binary.BigEndian.PutUint64(h[16:24], uint64(l))
	binary.BigEndian.PutUint32(h[24:28], crc)
}

// AppendLocal 往本机这一份里写一条记录。seq 是这条记录的序号；跟本机期望的对不上就什么也不写。
// 这里不落盘：一次推来的整批写完由调用方落一次（见 HandleAppend）。
func (v *Vol) AppendLocal(seq uint64, data []byte) (off int64, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if seq < v.seq {
		return 0, nil // 重发的那条：早写进去了
	}
	if seq > v.seq {
		return 0, ErrStale
	}
	off = v.n + HeaderSize
	var h [HeaderSize]byte
	putHeader(h[:], off, int64(len(data)), Crc(data))
	if _, err = v.f.WriteAt(h[:], v.n); err != nil {
		return 0, err
	}
	if _, err = v.f.WriteAt(data, off); err != nil {
		return 0, err
	}
	v.n += HeaderSize + int64(len(data))
	v.seq++
	return off, nil
}

// SyncFile 把本机这一份里已经写进去的落到盘上。
func (v *Vol) SyncFile() error { return v.f.Sync() }

// Get 给出本机的一个卷；本机没有时 ok 为假。
func (s *Store) Get(id string) (*Vol, bool) { return s.get(id) }

// volTrace：设了环境变量 ARKOS_TRACE 就把每一批落盘的各段用时记进日志（查性能用）。
var volTrace = os.Getenv("ARKOS_TRACE") != ""

// pushTimeout 是一批记录推给副本最多等多久（含对方落盘）。
const pushTimeout = 2 * time.Minute

// Append 往卷里写一条数据（不超过 MaxBlock），返回它在卷里的位置。
// replicas 是其余副本的内部地址（不含本机）。全部副本都落了盘才算写进去；
// 有副本没写成的，返回时一并说出是哪些（这些数据在其余副本上已经有了，位置是有效的）。
//
// 同时来的写入是攒成批落的：先排队的先写，第一个到的协程把当时排着的这一批一起写出本机、
// 只落一次盘，并且整批推给每个副本（副本那边也只落一次盘）。所以同时来的写入越多，每次落盘摊到的写入越多。
// 一直等到这条记录落完才回，ctx 取消了也等：data 在这之前不能让调用方拿回去改。
func (s *Store) Append(_ context.Context, vol string, replicas []string, data []byte) (model.Run, []string, error) {
	if len(data) == 0 || len(data) > MaxBlock {
		return model.Run{}, nil, fmt.Errorf("一条记录的长度要在 1 到 %d 之间（现在是 %d）", MaxBlock, len(data))
	}
	v, ok := s.get(vol)
	if !ok {
		return model.Run{}, nil, fmt.Errorf("%w: 卷 %s 不在本机", ErrGone, vol)
	}
	p := v.enqueue(data)
	// 第一个到的负责落盘，其余的只等结果。
	if v.takeFlush() {
		s.flushAll(v, replicas)
	}
	<-p.done
	if p.err != nil {
		return model.Run{}, nil, p.err
	}
	return model.Run{Vol: vol, Off: p.off, Len: int64(len(p.data)), Crc: Crc(p.data)}, p.failed, nil
}

// enqueue 把一条记录排进队，定下它的序号和位置：接在「已经落下的 + 正在落的那一批 + 排在前面的」后面。
// 落盘的顺序就是排队的顺序，所以推给每个副本的次序和本机写进去的次序一样。
func (v *Vol) enqueue(data []byte) *pending {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.dead != nil {
		return &pending{err: v.dead, done: closedCh}
	}
	p := &pending{
		seq:  v.seq + uint64(v.pendN) + uint64(len(v.queue)),
		off:  v.n + v.pend + v.queued + HeaderSize,
		data: data,
		done: make(chan struct{}),
	}
	v.queue = append(v.queue, p)
	v.queued += HeaderSize + int64(len(data))
	v.arrive.Signal()
	return p
}

var closedCh = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// takeFlush 试着当「落盘的那一个」：已经有协程在落就返回假（它落完手上这批，会把后来排进来的接着落）。
func (v *Vol) takeFlush() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.flusher {
		return false
	}
	v.flusher = true
	return true
}

// flushAll 一批一批地落，最多同时落 maxInFlight 批：把排着的这批拿去落（另起协程），再看有没有新排进来的，
// 直到队空。同时落着的到了上限就先等，这时候排进来的攒在队里，留给下一批。
// 前面已经有几批在落的时候，新拿的这批不够大就稍微等一下（最多 gatherWait），把正在路上的攒进同一批：
// 一次落盘摊到的数据越多越好（这台机器上落一次盘要二十来毫秒，一批 1 MiB 和一批 6 MiB 花的时间差不多）。
// 前面没有在落的就不等，来一条落一条。
// 有一批本机没写成：这个卷就不能再写了，后面排着的都回错（它们的位置排在没写成的那一批后面，已经对不上）。
func (s *Store) flushAll(v *Vol, replicas []string) {
	for {
		v.mu.Lock()
		for v.inflight >= maxInFlight {
			v.idle.Wait()
		}
		if len(v.queue) == 0 {
			v.flusher = false
			v.mu.Unlock()
			return
		}
		if v.dead != nil {
			batch := v.queue
			v.queue, v.queued = nil, 0
			v.mu.Unlock()
			failAll(batch, v.dead)
			continue
		}
		if v.inflight > 0 && v.queued < targetBatch {
			timer := time.AfterFunc(gatherWait, func() {
				v.mu.Lock()
				v.arrive.Broadcast()
				v.mu.Unlock()
			})
			for v.inflight > 0 && v.queued < targetBatch && v.dead == nil && len(timer.C) == 0 {
				v.arrive.Wait()
			}
			timer.Stop()
			if v.dead != nil {
				batch := v.queue
				v.queue, v.queued = nil, 0
				v.mu.Unlock()
				failAll(batch, v.dead)
				continue
			}
		}
		batch := v.queue
		v.queue, v.queued = nil, 0
		bytes := v.pendAdd(batch)
		var healthy []string
		for _, a := range replicas {
			if !v.bad[a] {
				healthy = append(healthy, a)
			}
		}
		v.mu.Unlock()
		go s.flushOne(v, batch, bytes, healthy)
	}
}

// pendAdd 把一批记成「拿去落了」：占的位置从此算在 pend 里，后面排进来的接在它后面。
func (v *Vol) pendAdd(batch []*pending) int64 {
	var bytes int64
	for _, p := range batch {
		bytes += HeaderSize + int64(len(p.data))
	}
	v.pend += bytes
	v.pendN += len(batch)
	v.inflight++
	return bytes
}

func failAll(batch []*pending, err error) {
	for _, p := range batch {
		p.err = err
		close(p.done)
	}
}

// maxInFlight 是一个卷同时最多有几批在落。留几批并行，是为了一批在落盘的时候，后面排进来的能接着写，
// 不用干等它落完；到了上限就先等，这时候排进来的攒在队里，留给下一批。
const maxInFlight = 4

// targetBatch 是攒批的目标大小：前面已经有几批在落的时候，队里攒到这么多就立刻拿去落。
// gatherWait 是这时候最多等多久：落一次盘的时间是毫秒到二十几毫秒，等一小会儿就能把正在路上的几条并进同一次落盘。
const (
	targetBatch = 8 << 20
	gatherWait  = 8 * time.Millisecond
)

// flushOne 把一批记录写出本机、推给各个副本，都回来了再公布新的长度、叫醒等结果的。
// 几批是并行落的，公布按排队的次序来：前面那批没写成，后面这批也不算（它的位置排在后面，已经对不上）。
func (s *Store) flushOne(v *Vol, batch []*pending, bytes int64, healthy []string) {
	ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
	defer cancel()
	t0 := time.Now()
	errs := make(chan string, len(healthy)+1)
	var wg sync.WaitGroup
	var localErr error
	var wrote, synced time.Duration
	wg.Add(1)
	go func() {
		defer wg.Done()
		tw, ts, err := v.writeLocal(batch)
		wrote, synced = tw, ts
		if err != nil {
			s.log.Error("卷写不进去", "vol", v.id, "records", len(batch), "err", err)
			localErr = err
			errs <- s.node
		}
	}()
	stream := newRecordStream(batch)
	pushMs := make([]int64, len(healthy))
	for i, addr := range healthy {
		wg.Add(1)
		go func(i int, addr string) {
			defer wg.Done()
			start := time.Now()
			err := s.pushStream(ctx, addr, v.id, stream.clone(), stream.size())
			if err != nil {
				// 副本回「我少了几条」：上一批推给它的时候没送到，就会这样。把它缺的那一段补上，再推这一批。
				var st *staleErr
				if errors.As(err, &st) && batch[0].seq > st.at && batch[0].seq-st.at <= maxFill {
					if ferr := s.fill(ctx, addr, v.id, st.at, batch[0].seq); ferr == nil {
						err = s.pushStream(ctx, addr, v.id, stream.clone(), stream.size())
					} else {
						err = ferr
					}
				}
			}
			pushMs[i] = time.Since(start).Milliseconds()
			if err == nil {
				return
			}
			s.log.Warn("推给副本没成功", "vol", v.id, "node", addr, "records", len(batch), "err", err)
			v.markBad(addr)
			if s.bad != nil {
				s.bad(v.id, addr)
			}
			errs <- addr
		}(i, addr)
	}
	wg.Wait()
	close(errs)
	var failed []string
	for a := range errs {
		failed = append(failed, a)
	}
	sort.Strings(failed)
	last := batch[len(batch)-1]
	v.mu.Lock()
	for localErr == nil && v.dead == nil && batch[0].seq != v.seq {
		v.order.Wait()
	}
	v.pend -= bytes
	v.pendN -= len(batch)
	if localErr == nil && v.dead == nil {
		for _, p := range batch {
			v.starts = append(v.starts, p.off-HeaderSize)
		}
		v.n = last.off + int64(len(last.data))
		v.seq = last.seq + 1
	} else {
		if localErr == nil {
			localErr = v.dead
		}
		// 本机没写进去：这个卷不能再写了（副本上可能已经有了这一批，把它们都标成跟不上了，之后整卷重新同步）。
		v.dead = localErr
		if v.bad == nil {
			v.bad = map[string]bool{}
		}
		for _, a := range healthy {
			v.bad[a] = true
		}
	}
	v.inflight--
	v.idle.Signal()
	v.order.Broadcast()
	v.arrive.Broadcast()
	v.mu.Unlock()
	for _, p := range batch {
		p.err, p.failed = localErr, failed
		close(p.done)
	}
	if volTrace {
		s.log.Info("一批落盘", "卷", v.id, "条数", len(batch), "MiB", bytes>>20, "本机写毫秒", wrote.Milliseconds(),
			"本机落盘毫秒", synced.Milliseconds(), "推副本毫秒", pushMs, "一共毫秒", time.Since(t0).Milliseconds())
	}
}

func (v *Vol) markBad(addr string) {
	v.mu.Lock()
	if v.bad == nil {
		v.bad = map[string]bool{}
	}
	v.bad[addr] = true
	v.mu.Unlock()
}

// writeLocal 把一批记录按各自定好的位置写进本机文件，落一次盘。返回写用了多久、落盘用了多久。
// 没写完就出错不回退：这个卷从此不再写（见 flushOne），文件尾部留下的东西下次打开时当残尾截掉。
func (v *Vol) writeLocal(batch []*pending) (wrote, synced time.Duration, err error) {
	t0 := time.Now()
	var h [HeaderSize]byte
	for _, p := range batch {
		putHeader(h[:], p.off, int64(len(p.data)), Crc(p.data))
		if _, err := v.f.WriteAt(h[:], p.off-HeaderSize); err != nil {
			return time.Since(t0), 0, err
		}
		if _, err := v.f.WriteAt(p.data, p.off); err != nil {
			return time.Since(t0), 0, err
		}
	}
	// 这里不按这一批的末尾截文件：几批是并行写的，后面那批可能已经写到了更后面，截了会把它抹掉。
	// 上一次没写成留下的残尾只在打开的时候截（见 open）。
	wrote = time.Since(t0)
	t1 := time.Now()
	err = v.f.Sync() // 先落盘、再算用了多久（不能写进 return 的参数表里：那样算的是落盘之前的时间）
	return wrote, time.Since(t1), err
}

// recordStream 把一批记录变成一串字节（记录头 + 数据，一条接一条），推给副本时当请求体，不另拷一份。
type recordStream struct {
	batch []*pending
	i     int // 读到第几条
	sent  int // 这一条已经交出去多少字节（含记录头）
	hdr   [HeaderSize]byte
	hdrOn bool
	total int64
}

func newRecordStream(batch []*pending) *recordStream {
	r := &recordStream{batch: batch}
	for _, p := range batch {
		r.total += HeaderSize + int64(len(p.data))
	}
	return r
}

// clone 复制一个从头读的。
func (r *recordStream) clone() *recordStream {
	c := *r
	c.i, c.sent, c.hdrOn = 0, 0, false
	return &c
}

func (r *recordStream) size() int64 { return r.total }

func (r *recordStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.i < len(r.batch) {
		cur := r.batch[r.i]
		if !r.hdrOn {
			putHeader(r.hdr[:], cur.off, int64(len(cur.data)), Crc(cur.data))
			r.hdrOn = true
		}
		var n int
		if r.sent < HeaderSize {
			n = copy(p, r.hdr[r.sent:])
		} else {
			n = copy(p, cur.data[r.sent-HeaderSize:])
		}
		r.sent += n
		if r.sent == HeaderSize+len(cur.data) {
			r.i++
			r.sent, r.hdrOn = 0, false
		}
		return n, nil
	}
	return 0, io.EOF
}

var copyPool = sync.Pool{New: func() any {
	b := make([]byte, 256<<10)
	return &b
}}

// atWriter 往文件里的某个位置起写，顺手算校验值。
type atWriter struct {
	f   *os.File
	off int64
	sum hash.Hash32
}

func (w *atWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	_, _ = w.sum.Write(p[:n])
	return n, err
}

// copyN 从 r 读 n 个字节写进 w。读不够也算错。
func copyN(w *atWriter, r io.Reader, n int64) error {
	sp := copyPool.Get().(*[]byte)
	buf := *sp
	defer func() {
		*sp = buf
		copyPool.Put(sp)
	}()
	for n > 0 {
		m := int(min(int64(len(buf)), n))
		k, err := r.Read(buf[:m])
		if k > 0 {
			if _, werr := w.Write(buf[:k]); werr != nil {
				return werr
			}
			n -= int64(k)
		}
		if err != nil {
			if errors.Is(err, io.EOF) && n == 0 {
				return nil
			}
			return err
		}
	}
	return nil
}

// appendStream 收下一串记录（记录头 + 数据，一条接一条，见 recordStream），接在本机这一份的后面。
// 开头几条本机已经有了的（重发的）跳过；收完把新的长度算数，落盘由调用方做（整批落一次）。
// 传送中间断了、数据对不上：把文件退回原来的长度，什么都不留。
// 本机缺了中间的（推来的第一条不是本机等着的那一条）回 ErrStale，等主副本把缺的补来。
func (v *Vol) appendStream(body io.Reader) (int, error) {
	v.mu.Lock()
	have := v.n
	v.mu.Unlock()
	ok := false
	defer func() {
		if !ok {
			_ = v.f.Truncate(have)
		}
	}()
	var h [HeaderSize]byte
	var starts []int64
	for {
		if _, err := io.ReadFull(body, h[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break // 传送的正常结束（一条都没接上也算：对方重发的本机早都有了）
			}
			return 0, err
		}
		off := int64(binary.BigEndian.Uint64(h[8:16]))
		l := int64(binary.BigEndian.Uint64(h[16:24]))
		if h[0] != 'A' || h[1] != 'R' || l <= 0 || l > MaxBlock {
			return 0, fmt.Errorf("%w: 推来的记录头对不上", ErrCorrupt)
		}
		pos := off - HeaderSize
		switch {
		case pos == have:
		case pos+HeaderSize+l <= have:
			// 这一条本机早有了（重发的）：把数据读掉，不写。
			if _, err := io.CopyN(io.Discard, body, l); err != nil {
				return 0, err
			}
			continue
		case pos > have:
			return 0, ErrStale
		default:
			return 0, fmt.Errorf("%w: 推来的记录和本机的对不齐（本机到 %d，这一条从 %d 起）", ErrCorrupt, have, pos)
		}
		if _, err := v.f.WriteAt(h[:], pos); err != nil {
			return 0, err
		}
		w := &atWriter{f: v.f, off: off, sum: crc32.New(crcTable)}
		if err := copyN(w, body, l); err != nil {
			return 0, err
		}
		if w.sum.Sum32() != binary.BigEndian.Uint32(h[24:28]) {
			return 0, fmt.Errorf("%w: 推来的数据校验值不对", ErrCorrupt)
		}
		have = off + l
		starts = append(starts, pos)
	}
	if len(starts) == 0 {
		ok = true
		return 0, nil
	}
	// 上一次没收完留下的残尾可能比这一回的长：按这一回的末尾截齐。
	if err := v.f.Truncate(have); err != nil {
		return 0, err
	}
	// 这里不落盘：整批收完由调用方落一次，落盘的时候不占着 wmu（见 HandleAppend）。
	v.mu.Lock()
	v.starts = append(v.starts, starts...)
	v.n = have
	v.seq += uint64(len(starts))
	v.mu.Unlock()
	ok = true
	return len(starts), nil
}

func (v *Vol) nextSeq() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.seq
}
