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
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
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
	// scheme 是访问别的节点内部端口用的协议：UseTLS 之后是 https，之前是 http（测试里挂在普通的 HTTP 服务上）。
	scheme string

	// unreachable 记着最近连不上的节点地址和时间：读数据时把它们排到最后，一台刚掉的节点不会拖慢每一次读。
	umu         sync.Mutex
	unreachable map[string]time.Time
	// suspectAt 记着上一次报「这一份有位置的内容不对」是什么时候（按卷，见 noteSuspect）。
	suspectAt map[string]time.Time
}

// SetSelf 记下本机内部端口的地址。
func (s *Store) SetSelf(addr string) { s.self = addr }

// UseTLS 让发往别的节点的请求走 TLS：内部端口只收 TLS 连接。要在开始对外发请求之前调。
func (s *Store) UseTLS(cfg *tls.Config) {
	if cfg == nil {
		return
	}
	s.scheme = "https"
	s.client.Transport.(*http.Transport).TLSClientConfig = cfg
}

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

// ClearBehind 把「本机这一份缺了一段」的记号去掉（比如发现本机其实是这个卷的主副本）。
func (s *Store) ClearBehind(id string) { s.clearBehind(id) }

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

// Owns 说明本机是不是往这个卷里写过，也就是把自己当它的主副本（见 HandleAppend）。
func (s *Store) Owns(id string) bool {
	v, ok := s.get(id)
	return ok && v.owner.Load()
}

// Relinquish 让本机不再把这个卷当成自己主副本的：之后不再往里写（新写入换一个卷），别人推来的记录照收。
// 卷表里写着别的节点才是主副本、本机却也在往里写的时候用（见 control.go 的 localDuties）。
func (s *Store) Relinquish(id string, why error) {
	v, ok := s.get(id)
	if !ok {
		return
	}
	v.mu.Lock()
	if v.dead == nil {
		v.dead = why
	}
	v.mu.Unlock()
	v.owner.Store(false)
}

// MarkBad 把 addr 记成「跟不上了、不再给它推」（ForgetBad 的反面）。卷不是本机主副本写的就没有意义。
func (s *Store) MarkBad(vol, addr string) {
	if v, ok := s.get(vol); ok {
		v.markBad(addr)
	}
}

// Open 打开本机的卷目录，把已有的卷一个个检查一遍（末尾写了一半的记录截掉）。
// node 是本机节点名，用来生成新卷的编号。
func Open(dir, node string, log *slog.Logger, sign func(*http.Request), bad func(vol, addr string)) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dir: dir, node: node, log: log.With("component", "volume"), sign: sign, bad: bad, scheme: "http",
		vols: map[string]*Vol{}, behind: map[string]bool{}, unreachable: map[string]time.Time{},
		client: &http.Client{
			Transport: &http.Transport{
				// 连接限时：节点掉线之后它的地址可能还在副本名单里，不能让每一次读都等到系统默认的十几秒。
				DialContext:           (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
				MaxIdleConnsPerHost:   16,
				IdleConnTimeout:       2 * time.Minute,
				ResponseHeaderTimeout: 60 * time.Second,
			},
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

	// wmu 让这个文件上同一时刻只有一个在写：主副本那一头写一批（见 writeBatch）、
	// 副本那一头收一批（见 appendStream），都要先拿到它。写是按次序一个接一个的，
	// 所以落在文件里的记录永远是连着的、不留洞。
	wmu sync.Mutex
	// smu 让落盘一次来一个：副本那一头前后两批挨着写进来时，后一批的落盘等前一批落完再发
	// （前一次落盘常常已经把后一批的数据一并带下去了，后一次很快）。
	smu sync.Mutex
	mu  sync.Mutex
	n   int64           // 文件里完好记录的总长度（主副本那一头：公布了的，见 finish）
	seq uint64          // 下一条记录的序号（第几条），也就是已经有了几条
	bad map[string]bool // 主副本用：哪些副本跟不上了，不再给它们推
	// catching 是主副本正在后台给哪些副本补记录（见 catchUpLoop）：补完之前新写的批次不给它推，
	// 免得它一边收补的、一边收新推的，两头都落在同一段上。
	catching map[string]bool
	// void 是作废清单：偏移 → 长度。只在本机内存里，启动时从 <卷号>.void 读回来。
	void map[int64]int64
	// starts 是每条记录的记录头在文件里的位置：给缺了的副本补记录时按序号找位置用。
	starts []int64

	// 攒批（主副本那一头）。同时来的写入先排队，由第一个到的协程合成一批写出本机、推给副本。
	// 排队期间位置已经定好了（见 enqueue）：排在「已经公布的 + 拿出去还没公布的 + 排在前面的」后面。
	queue   []*pending
	queued  int64 // 还在排队里的记录一共占多少字节（含记录头）
	pend    int64 // 已经拿出去、还没公布的那几批一共占多少字节（含记录头）
	pendN   int   // 那几批里有几条记录
	dead    error // 本机写坏了：这个卷不再收写入，换一个卷
	flusher bool  // 有协程在负责从队里拿批次
	// syncQ 是已经写出本机、等着落盘公布的批次，按次序排着；syncing 说明 syncLoop 正在跑（见 handOff）。
	syncQ   []*flushItem
	syncing bool
	// pushQ 是已经写出本机、等着推给某个副本的批次（每个副本一队，按次序排着）；pushing 说明那个副本的 pushLoop 正在跑。
	pushQ   map[string][]*flushItem
	pushing map[string]bool

	pre   int64 // 已经在盘上占好位置的那一段的末尾（不改变文件长度）；写的时候不用现分块
	noPre bool  // 这块盘不支持预先占位置，别一次次白试

	// owner：本机往这个卷里写过，也就是它的主副本。是主副本就不收别处推来的记录（见 HandleAppend）：
	// 两个节点各写各的、还互相推，两边这份都会对不上。
	owner atomic.Bool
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
	starts, good, err := scanRecords(v.f, v.n)
	if err != nil {
		return err
	}
	v.starts, v.seq = starts, uint64(len(starts))
	if good < v.n {
		// 末尾多出来一段：写了一半的记录，或者以前预先占位置时被撑出来的全零段。都截到最后一条完好记录为止。
		if err := v.f.Truncate(good); err != nil {
			return err
		}
		v.n = good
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
// 文件末尾有两种情况都不算问题，截到最后一条完好记录的末尾就行：写了一半的记录；后面一整段全是零
// （预先占位置的旧版本会把文件长度撑出来这么一段）。中间坏了才是真坏了。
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
		if h[0] == 0 && h[1] == 0 {
			// 记录头不可能是零。只有从这里到文件末尾全是零才算到了头；后面还有别的字节，就是中间坏了一段。
			zero, zerr := allZeroFrom(f, pos+HeaderSize, n)
			if zerr != nil {
				return starts, pos, zerr
			}
			if zero {
				break
			}
			return starts, pos, fmt.Errorf("%w: 记录头对不上（位置 %d）", ErrCorrupt, pos)
		}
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

// allZeroFrom 看 f 从 from 到 n 是不是全是零。
func allZeroFrom(f *os.File, from, n int64) (bool, error) {
	buf := make([]byte, 1<<20)
	for from < n {
		l := int64(len(buf))
		if n-from < l {
			l = n - from
		}
		if _, err := f.ReadAt(buf[:l], from); err != nil {
			return false, err
		}
		for _, b := range buf[:l] {
			if b != 0 {
				return false, nil
			}
		}
		from += l
	}
	return true, nil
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
	v.reserve(v.n + HeaderSize + int64(len(data)))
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
func (v *Vol) SyncFile() error { return syncData(v.f) }

// reserve 保证从文件开头到 end 这一段在盘上占好了位置，一次多占一段，免得每回落盘都要现分块。
// 占位置不改变文件长度：没写过的那一段读出来是零，打开时照样按记录头一段一段地认，不会当成数据。
// 调用的一方持着 wmu（主副本那一头）或 v.mu（副本那一头）。
func (v *Vol) reserve(end int64) {
	if v.noPre || end <= v.pre {
		return
	}
	if err := keepSize(v.f, end+prealloc); err != nil {
		v.noPre = true // 这块盘不支持就算了，照常写、照常落盘，只是慢一些
		return
	}
	v.pre = end + prealloc
}

// Get 给出本机的一个卷；本机没有时 ok 为假。
func (s *Store) Get(id string) (*Vol, bool) { return s.get(id) }

// volTrace：设了环境变量 ARKOS_TRACE 就把每一批落盘的各段用时记进日志（查性能用）。
var volTrace = os.Getenv("ARKOS_TRACE") != ""

// pushTimeout 是一批记录推给副本最多等多久（含对方落盘）。
const pushTimeout = 2 * time.Minute

const (
	// batchCap 是一批最多带多少数据（至少带一条）。排着的再多也分几批走：一批推给副本是一个请求，
	// 太大了后面排进来的要等它整个推完。
	batchCap = 64 << 20
	// prealloc：一次在盘上占好 64 MiB，够写好几批。
	prealloc = 64 << 20
)

// Append 往卷里写一条数据（不超过 MaxBlock），返回它在卷里的位置。
// replicas 是其余副本的内部地址（不含本机）。全部副本都落了盘才算写进去；
// 有副本没写成的，返回时一并说出是哪些（这些数据在其余副本上已经有了，位置是有效的）。
//
// 同时来的写入是攒成批落的：先排队的先写，排着的一批一起写出本机；落盘和推给副本在后面按次序做，
// 排在那儿的几批一次落盘、并成一个请求推给每个副本（副本那边一个请求也只落一次盘）。
// 落盘跟不上的时候写入不会停下来干等：下一批照常往外写（见 flushAll）。
// 一直等到这条记录落完才回，ctx 取消了也等：data 在这之前不能让调用方拿回去改。
func (s *Store) Append(_ context.Context, vol string, replicas []string, data []byte) (model.Run, []string, error) {
	if len(data) == 0 || len(data) > MaxBlock {
		return model.Run{}, nil, fmt.Errorf("一条记录的长度要在 1 到 %d 之间（现在是 %d）", MaxBlock, len(data))
	}
	v, ok := s.get(vol)
	if !ok {
		return model.Run{}, nil, fmt.Errorf("%w: 卷 %s 不在本机", ErrGone, vol)
	}
	v.owner.Store(true)
	p := v.enqueue(data)
	// 第一个到的负责往外写，其余的只等结果。
	if v.takeFlush() {
		s.flushAll(v, replicas)
	}
	<-p.done
	if p.err != nil {
		return model.Run{}, nil, p.err
	}
	return model.Run{Vol: vol, Off: p.off, Len: int64(len(p.data)), Crc: Crc(p.data)}, p.failed, nil
}

// enqueue 把一条记录排进队，定下它的序号和位置：接在「已经公布的 + 拿出去还没公布的 + 排在前面的」后面。
// 往外写的顺序就是排队的顺序，所以本机写进去的次序、推给每个副本的次序都是这个次序。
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
	return p
}

var closedCh = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

var errNoPrealloc = errors.New("这块盘不支持预先占位置")

// takeFlush 试着当「往外写的那一个」：已经有协程在写就返回假（它写完手上这批，会把后来排进来的接着写）。
func (v *Vol) takeFlush() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.flusher {
		return false
	}
	v.flusher = true
	return true
}

// flushAll 把排着的记录一批一批写出去：取一批、写出本机，马上交给落盘和推送（见 handOff），自己接着取下一批。
// 落盘和推送各自在后面按次序做，写下一批不用等它们。
//
// 同时来的写入照样攒成批，而且是在后面攒：一次落盘要几十毫秒，这期间写出去的批次在 syncQ 里排着，
// syncLoop 一并收走、只落一次盘；推给副本也是排着的几批并成一个请求（见 pushLoop），副本那头也只落一次。
//
// 次序不能乱：记录在文件里的位置是排队时定下的，本机一个接一个按次序写（writeBatch 占着 wmu），
// 落盘、推送、公布都按同一个次序（见 step）。一批公布之前，它自己的落盘已经发出，而且排在它前面的都写进了文件、
// 它前面每一批的落盘也都发出过（落盘是一次来一个），所以一批公布了，它前面的在盘上一定是全的。
//
// 有一批本机没写成：这个卷就不能再写了，后面排着的都回错（它们的位置排在没写成的那一批后面，已经对不上）。
func (s *Store) flushAll(v *Vol, replicas []string) {
	for {
		v.mu.Lock()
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
		batch, bytes := v.takeBatch()
		// 正在后台补记录的副本这一批先不推：补的那个循环会把这一批一起带到（见 catchUpLoop）。
		healthy := make([]string, 0, len(replicas))
		for _, a := range replicas {
			if !v.bad[a] && !v.catching[a] {
				healthy = append(healthy, a)
			}
		}
		it := &flushItem{batch: batch, bytes: bytes, healthy: healthy, start: time.Now(), pushMs: map[string]int64{}}
		v.mu.Unlock()
		it.wrote, it.local = v.writeBatch(batch)
		v.mu.Lock()
		if it.local != nil {
			// 本机没写进去：这个卷不能再写了。这一批还没推过，直接回错。
			if v.dead == nil {
				v.dead = it.local
			}
			it.left = 1
			s.stepLocked(v, it)
			v.mu.Unlock()
			s.log.Error("卷写不进去", "vol", v.id, "records", len(batch), "err", it.local)
			continue
		}
		it.left = 1 + len(healthy) // 落盘一步，每个副本一步
		s.handOff(v, it)
		v.mu.Unlock()
	}
}

// takeBatch 从队首取一批（调用时持着 v.mu）：最多 batchCap 字节，至少一条。取走的记进 pend：
// 它们占的位置从此算在「拿出去还没公布的」里，后面排进来的接在它们后面。
func (v *Vol) takeBatch() ([]*pending, int64) {
	var bytes int64
	n := 0
	for n < len(v.queue) {
		size := HeaderSize + int64(len(v.queue[n].data))
		if n > 0 && bytes+size > batchCap {
			break
		}
		bytes += size
		n++
	}
	batch := v.queue[:n]
	v.queue = v.queue[n:]
	v.queued -= bytes
	v.pend += bytes
	v.pendN += n
	return batch, bytes
}

func failAll(batch []*pending, err error) {
	for _, p := range batch {
		p.err = err
		close(p.done)
	}
}

// flushItem 是拿出去写的一批：写出本机之后，落盘一步、推给每个副本各一步，都走完了才公布（见 step）。
// 建好之后的各个字段都归 v.mu 管。
type flushItem struct {
	batch   []*pending
	bytes   int64
	healthy []string // 这一批发给了哪些副本
	start   time.Time
	wrote   time.Duration    // 本机写了多久
	local   error            // 本机没写成的原因
	left    int              // 还差几步
	syncErr error            // 落盘的结果
	syncMs  time.Duration    // 那一次落盘用了多久（可能一并带下去好几批）
	failed  []string         // 没推成的副本
	pushMs  map[string]int64 // 推给每个副本各用了多久（查性能用）
}

// handOff 把写出去的一批交下去：排进落盘的队，再给每个副本的推送队各排一份（调用时持着 v.mu）。
// 哪一队原来没人管，就起一个来管；它们把队里排着的都做完就退出，之后又排进来的会把它重新叫起来。
func (s *Store) handOff(v *Vol, it *flushItem) {
	v.syncQ = append(v.syncQ, it)
	if !v.syncing {
		v.syncing = true
		go s.syncLoop(v)
	}
	if v.pushQ == nil {
		v.pushQ, v.pushing = map[string][]*flushItem{}, map[string]bool{}
	}
	for _, a := range it.healthy {
		v.pushQ[a] = append(v.pushQ[a], it)
		if !v.pushing[a] {
			v.pushing[a] = true
			go s.pushLoop(v, a)
		}
	}
}

// syncLoop 一个卷只有一个：把排着的批次全都收走、落一次盘，再回来看队里有没有新排进来的；空了就退出。
// 收走好几批也只落一次盘：它们在文件里是连着的，一次落盘把它们全带下去。
func (s *Store) syncLoop(v *Vol) {
	for {
		v.mu.Lock()
		if len(v.syncQ) == 0 {
			v.syncQ, v.syncing = nil, false
			v.mu.Unlock()
			return
		}
		group := v.syncQ
		v.syncQ = nil
		v.mu.Unlock()
		records := 0
		for _, it := range group {
			records += len(it.batch)
		}
		t0 := time.Now()
		err := syncData(v.f)
		took := time.Since(t0)
		if err != nil {
			s.log.Error("卷落不了盘", "vol", v.id, "records", records, "err", err)
		}
		v.mu.Lock()
		var marked []string
		for _, it := range group {
			it.syncErr, it.syncMs = err, took
			marked = append(marked, s.stepLocked(v, it)...)
		}
		v.mu.Unlock()
		s.noteBad(v.id, marked)
	}
}

// pushLoop 每个副本一个：把排着要推给它的批次全都收走、并成一个请求推过去，再回来看队里；空了就退出。
// 一个请求里带着几批，副本那头就只落一次盘。
func (s *Store) pushLoop(v *Vol, addr string) {
	for {
		v.mu.Lock()
		items := v.pushQ[addr]
		if len(items) == 0 {
			delete(v.pushQ, addr)
			v.pushing[addr] = false
			v.mu.Unlock()
			return
		}
		v.pushQ[addr] = nil
		skip, catching := v.bad[addr], v.catching[addr]
		v.mu.Unlock()
		if skip {
			// 上一次推给它没成，已经记成跟不上了：排着的这些不再推，都记成没推成。
			s.settleAll(v, addr, items, true, 0)
			continue
		}
		if catching {
			// 它正在后台补记录：排着的这些会跟补的一起到它那头，不单独推，也不算没推成。
			s.settleAll(v, addr, items, false, 0)
			continue
		}
		s.pushItems(v, addr, items)
	}
}

// pushItems 把连着的几批并成一个请求推给副本，推完给每一批记上结果。
// 副本回「我少了几条」：前面推给它的时候没送到（它重启过、断过网，或者刚加进来），就会这样。
// 缺得少当场补上再推一遍；缺得多就放到后台补（见 startCatchUp），这一批不推给它、也不记成败。
func (s *Store) pushItems(v *Vol, addr string, items []*flushItem) {
	ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
	defer cancel()
	start := time.Now()
	stream := newRecordStream(items)
	records := 0
	for _, it := range items {
		records += len(it.batch)
	}
	err := s.pushStream(ctx, addr, v.id, stream, stream.size())
	if err != nil {
		if errors.Is(err, ErrNotPrimary) {
			// 两边都当自己是这个卷的主副本。本机停止往它里面写（新写入换一个卷），已经公布过的记录不动；
			// 名单由根分区的主节点按卷表改对。
			v.mu.Lock()
			if v.dead == nil {
				v.dead = fmt.Errorf("%w：卷 %s 的副本 %s 说它才是主副本，本机不再往这个卷里写", ErrNotPrimary, v.id, addr)
			}
			v.mu.Unlock()
			s.log.Error("两处都当自己是这个卷的主副本，本机停止往它里面写", "vol", v.id, "node", addr)
		}
		var st *staleErr
		first := items[0].batch[0].seq
		if errors.As(err, &st) && first > st.at {
			if gap := first - st.at; gap <= maxFill && s.gapBytes(v, st.at, first) <= inlineFill {
				// 缺得不多：当场补上，再推一遍（等着这一批的写入只多等这一下）。
				if ferr := s.fill(ctx, addr, v.id, st.at, first); ferr == nil {
					err = s.pushStream(ctx, addr, v.id, stream.clone(), stream.size())
				} else {
					err = ferr
				}
			} else {
				s.startCatchUp(v, addr, st.at, "副本比这一批的第一条少 "+strconv.FormatUint(gap, 10)+" 条")
				err = nil
			}
		}
	}
	ms := time.Since(start).Milliseconds()
	// 对方说它才是主副本的时候不换副本（见上）：要改的是卷表，不是名单。
	if err != nil && !errors.Is(err, ErrNotPrimary) {
		s.log.Warn("推给副本没成功", "vol", v.id, "node", addr, "records", records, "err", err)
		v.markBad(addr)
		s.noteBad(v.id, []string{addr})
	}
	s.settleAll(v, addr, items, err != nil, ms)
}

// gapBytes 是第 from 条起、第 to 条之前的记录在文件里一共占多少字节（第 from 条要已经公布）。
func (s *Store) gapBytes(v *Vol, from, to uint64) int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	last := uint64(len(v.starts))
	if from >= last {
		return 0
	}
	if to < last {
		return v.starts[to] - v.starts[from]
	}
	return v.n - v.starts[from]
}

// startCatchUp 让 addr 这个副本从第 from 条起在后台补记录（见 catchUpLoop）。它已经在补就不重复起。
func (s *Store) startCatchUp(v *Vol, addr string, from uint64, why string) {
	v.mu.Lock()
	if v.catching == nil {
		v.catching = map[string]bool{}
	}
	if v.catching[addr] {
		v.mu.Unlock()
		return
	}
	v.catching[addr] = true
	delete(v.bad, addr)
	v.mu.Unlock()
	s.log.Info("副本缺得多，放到后台补", "vol", v.id, "replica", addr, "from", from, "why", why)
	go s.catchUpLoop(v, addr, from)
}

// catchUpBudget 是后台给一个副本补记录最多花多久：几个 GiB 的卷在慢盘上也要补得完。
const catchUpBudget = 2 * time.Hour

// catchUpLoop 一段一段地把 addr 缺的记录推过去，一直推到本机已经公布的最后一条。
// 补的这段时间新写的批次不给它推（见 flushAll 和 pushLoop）；推到头、而且这一会儿没有新公布的批次，才收工，
// 之后的批次照常推。「收工」和「看一眼公布到哪儿了」在同一把锁里做，两头才接得上、也不会重。
func (s *Store) catchUpLoop(v *Vol, addr string, from uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), catchUpBudget)
	defer cancel()
	pos := from
	var err error
	for {
		v.mu.Lock()
		cur := uint64(len(v.starts))
		v.mu.Unlock()
		if pos < cur {
			if err = s.fill(ctx, addr, v.id, pos, cur); err != nil {
				break
			}
			pos = cur
		}
		v.mu.Lock()
		done := uint64(len(v.starts)) == cur
		if done {
			delete(v.catching, addr)
		}
		v.mu.Unlock()
		if done {
			s.log.Info("副本补齐了", "vol", v.id, "replica", addr, "records", pos)
			return
		}
	}
	s.log.Warn("后台给副本补记录没做完", "vol", v.id, "replica", addr, "records", pos, "err", err)
	v.markBad(addr)
	s.noteBad(v.id, []string{addr})
	v.mu.Lock()
	delete(v.catching, addr)
	v.mu.Unlock()
}

// settleAll 给推给副本 addr 的这几批记上结果（没推成时 failed 为真），几步都走完的当场公布。
func (s *Store) settleAll(v *Vol, addr string, items []*flushItem, failed bool, ms int64) {
	v.mu.Lock()
	var marked []string
	for _, it := range items {
		it.pushMs[addr] = ms
		if failed {
			it.failed = append(it.failed, addr)
		}
		marked = append(marked, s.stepLocked(v, it)...)
	}
	v.mu.Unlock()
	s.noteBad(v.id, marked)
}

func (s *Store) stepLocked(v *Vol, it *flushItem) []string {
	it.left--
	if it.left > 0 {
		return nil
	}
	return s.publish(v, it)
}

// noteBad 把刚标成跟不上的副本告诉上层（上层据此记下这个卷有副本要重新同步）。
func (s *Store) noteBad(vol string, marked []string) {
	if s.bad == nil {
		return
	}
	for _, a := range marked {
		s.bad(vol, a)
	}
}

// publish 公布一批（调用时持着 v.mu）：成了，文件里完好的长度、记录条数往前走，等结果的带着位置回去；
// 坏了（本机没写成、落盘出错，或者它前面已经有坏掉的），一律回错。回来的是这次要新标成跟不上的副本。
//
// 一批只有两种结果。成了：本机写进去了、落盘了，副本那边能推的都落了（没推成的那几个另行报给调用方）。
// 坏了：从这一批起这个卷不再收写入。
func (s *Store) publish(v *Vol, it *flushItem) []string {
	err := it.local
	if err == nil {
		err = it.syncErr
	}
	if err == nil && v.dead != nil {
		// 前面有一批坏了：这一批的位置排在它后面，文件里对不上，不能认。
		err = v.dead
	}
	sort.Strings(it.failed)
	v.pend -= it.bytes
	v.pendN -= len(it.batch)
	var marked []string
	if err == nil {
		for _, p := range it.batch {
			v.starts = append(v.starts, p.off-HeaderSize)
		}
		last := it.batch[len(it.batch)-1]
		v.n = last.off + int64(len(last.data))
		v.seq = last.seq + 1
	} else {
		if v.dead == nil {
			v.dead = err
		}
		if it.local == nil {
			// 副本上可能已经有了这一批，而本机这份不完整：把它们都标成跟不上了，之后整卷重新同步。
			for _, a := range it.healthy {
				if !v.bad[a] {
					v.bad[a] = true
					marked = append(marked, a)
				}
			}
		}
	}
	failed := it.failed
	for _, p := range it.batch {
		p.err, p.failed = err, failed
		close(p.done)
	}
	if volTrace {
		s.log.Info("一批落盘", "卷", v.id, "条数", len(it.batch), "MiB", it.bytes>>20, "本机写毫秒", it.wrote.Milliseconds(),
			"本机落盘毫秒", it.syncMs.Milliseconds(), "推副本毫秒", it.pushMs, "一共毫秒", time.Since(it.start).Milliseconds())
	}
	return marked
}

func (v *Vol) markBad(addr string) {
	v.mu.Lock()
	if v.bad == nil {
		v.bad = map[string]bool{}
	}
	v.bad[addr] = true
	v.mu.Unlock()
}

// writeBatch 把一批记录按各自定好的位置写进本机文件（只写，不落盘：落盘在后面按次序做，见 finish）。
// 整个过程占着 wmu：这个文件上同一时刻只有这一处在写，所以记录是按次序一个接一个写进去的。
// 没写完就出错不回退：这个卷从此不再写（见 flushOne），文件尾部留下的东西下次打开时当残尾截掉。
func (v *Vol) writeBatch(batch []*pending) (time.Duration, error) {
	v.wmu.Lock()
	defer v.wmu.Unlock()
	t0 := time.Now()
	var end int64
	for _, p := range batch {
		end = p.off + int64(len(p.data))
	}
	v.reserve(end)
	var h [HeaderSize]byte
	for _, p := range batch {
		putHeader(h[:], p.off, int64(len(p.data)), Crc(p.data))
		if _, err := v.f.WriteAt(h[:], p.off-HeaderSize); err != nil {
			return time.Since(t0), err
		}
		if _, err := v.f.WriteAt(p.data, p.off); err != nil {
			return time.Since(t0), err
		}
	}
	// 这里不截文件：没写成的残尾下次打开时当残尾截掉（见 open）。
	return time.Since(t0), nil
}

// recordStream 把几批记录变成一串字节（记录头 + 数据，一条接一条），推给副本时当请求体，不另拷一份。
type recordStream struct {
	batch [][]*pending
	i     int // 读到第几批
	j     int // 这一批里读到第几条
	sent  int // 这一条已经交出去多少字节（含记录头）
	hdr   [HeaderSize]byte
	hdrOn bool
	total int64
}

func newRecordStream(items []*flushItem) *recordStream {
	r := &recordStream{}
	for _, it := range items {
		r.batch = append(r.batch, it.batch)
		for _, p := range it.batch {
			r.total += HeaderSize + int64(len(p.data))
		}
	}
	return r
}

// clone 复制一个从头读的。
func (r *recordStream) clone() *recordStream {
	c := *r
	c.i, c.j, c.sent, c.hdrOn = 0, 0, 0, false
	return &c
}

func (r *recordStream) size() int64 { return r.total }

func (r *recordStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.i < len(r.batch) {
		cur := r.batch[r.i][r.j]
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
			r.sent, r.hdrOn = 0, false
			if r.j++; r.j == len(r.batch[r.i]) {
				r.i, r.j = r.i+1, 0
			}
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
// 开头几条本机已经有了的（重发的）先和本机文件里的比一遍，一样才跳过；不一样说明本机这一段的尾巴
// 和主副本的对不上，就从这一条起把本机的尾巴截掉、以推来的为准（索引也从这里砍）。
// 收完把新的长度算数，落盘由调用方做（整批落一次）。
// 传送中间断了、数据对不上：把文件退回原来的样子（改写过尾巴的，退到开始改写的位置），不留一半。
// 本机缺了中间的（推来的第一条不是本机等着的那一条）回 ErrStale，等主副本把缺的补来。
func (v *Vol) appendStream(body io.Reader) (int, error) {
	v.mu.Lock()
	have := v.n
	kept := len(v.starts) // 本机原有的记录里还作数的条数：尾巴改写过的话，从改写的地方起不算了
	old := v.starts
	v.mu.Unlock()
	rewrote := false
	ok := false
	defer func() {
		if ok {
			return
		}
		if !rewrote {
			_ = v.f.Truncate(have)
			return
		}
		// 尾巴改写到一半断了：文件和索引都退到开始改写的那一条，之后主副本会从这里补。
		if err := v.f.Truncate(have); err == nil {
			v.mu.Lock()
			v.starts = append([]int64(nil), v.starts[:kept]...)
			v.n = have
			v.seq = uint64(kept)
			v.mu.Unlock()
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
		var again []byte // 要重写进文件的那一条的数据（改写尾巴的时候才有）
		switch {
		case pos == have:
		case pos+HeaderSize+l <= have:
			// 这一条本机早有了（重发的）：先和本机文件里的比一遍。
			again = make([]byte, l)
			if _, err := io.ReadFull(body, again); err != nil {
				return 0, err
			}
			same, err := v.sameRecord(pos, h[:], again)
			if err != nil {
				return 0, err
			}
			if same {
				again = nil
				continue
			}
			// 和本机的对不上：本机从这一条起的尾巴不是主副本的样子，以推来的为准。
			v.mu.Lock()
			kept = sort.Search(len(old), func(i int) bool { return old[i] >= pos })
			v.mu.Unlock()
			have, rewrote = pos, true
		case pos > have:
			return 0, ErrStale
		default:
			return 0, fmt.Errorf("%w: 推来的记录和本机的对不齐（本机到 %d，这一条从 %d 起）", ErrCorrupt, have, pos)
		}
		if _, err := v.f.WriteAt(h[:], pos); err != nil {
			return 0, err
		}
		if again != nil {
			if _, err := v.f.WriteAt(again, off); err != nil {
				return 0, err
			}
		} else {
			w := &atWriter{f: v.f, off: off, sum: crc32.New(crcTable)}
			if err := copyN(w, body, l); err != nil {
				return 0, err
			}
			if w.sum.Sum32() != binary.BigEndian.Uint32(h[24:28]) {
				return 0, fmt.Errorf("%w: 推来的数据校验值不对", ErrCorrupt)
			}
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
	// 这里不落盘：整批收完由调用方落一次（还在 wmu 里，见 HandleAppend）。
	v.mu.Lock()
	v.starts = append(v.starts[:kept:kept], starts...)
	v.n = have
	v.seq = uint64(len(v.starts))
	v.mu.Unlock()
	ok = true
	return len(starts), nil
}

// sameRecord 看本机文件里位置 pos 上的那一条是不是就是推来的这一条：记录头、数据都比。
func (v *Vol) sameRecord(pos int64, h []byte, data []byte) (bool, error) {
	var buf [HeaderSize]byte
	if _, err := v.f.ReadAt(buf[:], pos); err != nil {
		return false, err
	}
	if !bytes.Equal(buf[:], h) {
		return false, nil
	}
	sp := copyPool.Get().(*[]byte)
	disk := *sp
	defer func() {
		*sp = disk
		copyPool.Put(sp)
	}()
	for at := int64(0); at < int64(len(data)); at += int64(len(disk)) {
		end := min(at+int64(len(disk)), int64(len(data)))
		if _, err := v.f.ReadAt(disk[:end-at], pos+HeaderSize+at); err != nil {
			return false, err
		}
		if !bytes.Equal(disk[:end-at], data[at:end]) {
			return false, nil
		}
	}
	return true, nil
}

func (v *Vol) nextSeq() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.seq
}

// length 是这一份里已经写进去的记录一共多长（含记录头）。副本那一头收完一批就变了，不等落盘。
func (v *Vol) length() int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.n
}
