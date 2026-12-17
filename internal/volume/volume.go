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
	"hash/crc32"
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
	if err := v.load(); err != nil {
		f.Close()
		return nil, err
	}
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

	// wmu 让一条记录从头写到尾（占位置、写本机、推副本）期间没有别的记录插进来。
	wmu sync.Mutex
	mu  sync.Mutex
	n   int64           // 文件现在的长度
	seq uint64          // 下一条记录的序号（第几条）
	bad map[string]bool // 主副本用：哪些副本跟不上了，不再给它们推
	// void 是作废清单：偏移 → 长度。只在本机内存里，启动时从 <卷号>.void 读回来。
	void map[int64]int64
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
	v.seq, _, err = countRecords(v.f, v.n)
	if err != nil {
		return err
	}
	v.void, err = loadVoid(voidPath(v.f.Name()))
	return err
}

// countRecords 从头数一遍记录，返回条数、最后一条完好记录的末尾、遇到的第一个问题。
// 文件末尾写了一半的记录不算问题：按完好记录的末尾截掉就行。中间坏了才是真坏了。
func countRecords(f *os.File, n int64) (seq uint64, good int64, err error) {
	var h [HeaderSize]byte
	pos := int64(0)
	for pos < n {
		if n-pos < HeaderSize {
			break
		}
		if _, err := f.ReadAt(h[:], pos); err != nil {
			return seq, pos, err
		}
		l := int64(binary.BigEndian.Uint64(h[16:24]))
		if h[0] != 'A' || h[1] != 'R' || h[2] != ver || int64(binary.BigEndian.Uint64(h[8:16])) != pos+HeaderSize || l < 0 || l > MaxBlock || pos+HeaderSize+l > n {
			if pos+HeaderSize+l > n && h[0] == 'A' && h[1] == 'R' {
				break // 末尾这条写了一半
			}
			return seq, pos, fmt.Errorf("%w: 记录头对不上（位置 %d）", ErrCorrupt, pos)
		}
		pos += HeaderSize + l
		seq++
	}
	return seq, pos, nil
}

// TruncateTorn 把末尾写了一半的记录截掉，返回截掉多少字节。
func (v *Vol) TruncateTorn() int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, good, err := countRecords(v.f, v.n)
	if err != nil || good >= v.n {
		return 0
	}
	if err := v.f.Truncate(good); err != nil {
		return 0
	}
	n := v.n - good
	v.n = good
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

// AppendLocal 往本机这一份里写一条记录并落盘。seq 是这条记录的序号；跟本机期望的对不上就什么也不写。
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
	if err = v.f.Sync(); err != nil {
		return 0, err
	}
	v.n += HeaderSize + int64(len(data))
	v.seq++
	return off, nil
}

// Get 给出本机的一个卷；本机没有时 ok 为假。
func (s *Store) Get(id string) (*Vol, bool) { return s.get(id) }

// Append 往卷里写一条数据（不超过 MaxBlock），返回它在卷里的位置。
// replicas 是其余副本的内部地址（不含本机）。全部副本都落了盘才算写进去；
// 有副本没写成的，返回时一并说出是哪些（这些数据在其余副本上已经有了，位置是有效的）。
func (s *Store) Append(ctx context.Context, vol string, replicas []string, data []byte) (model.Run, []string, error) {
	if len(data) == 0 || len(data) > MaxBlock {
		return model.Run{}, nil, fmt.Errorf("一条记录的长度要在 1 到 %d 之间（现在是 %d）", MaxBlock, len(data))
	}
	v, ok := s.get(vol)
	if !ok {
		return model.Run{}, nil, fmt.Errorf("%w: 卷 %s 不在本机", ErrGone, vol)
	}
	v.wmu.Lock()
	defer v.wmu.Unlock()

	// 占位置：本机这条记录的序号、偏移。推给副本的也用同一个序号。
	v.mu.Lock()
	seq := v.seq
	off := v.n + HeaderSize
	healthy := make([]string, 0, len(replicas))
	for _, a := range replicas {
		if !v.bad[a] {
			healthy = append(healthy, a)
		}
	}
	v.mu.Unlock()

	type result struct{ addr string }
	errs := make(chan string, len(healthy)+1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := v.AppendLocal(seq, data); err != nil {
			s.log.Error("卷写不进去", "vol", vol, "err", err)
			errs <- s.node
		}
	}()
	for _, addr := range healthy {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			err := s.push(ctx, addr, vol, seq, data)
			if err != nil {
				// 副本回「我少了几条」：上一条推给它的时候上传正好被取消、那条没送到，就会这样。
				// 把它缺的那几条补上再推这一条，不用把整个卷重拷一遍。
				var st *staleErr
				if ctx.Err() == nil && errors.As(err, &st) && seq > st.at && seq-st.at <= maxFill {
					if ferr := s.fill(ctx, addr, vol, st.at, seq); ferr == nil {
						err = s.push(ctx, addr, vol, seq, data)
					} else {
						err = ferr
					}
				}
			}
			if err == nil {
				return
			}
			if ctx.Err() != nil {
				// 上传被取消了（客户端断开）：这条记录本来也不会提交，不算副本的事。
				// 副本那头要么没写，要么写了一半，下一条推过去的时候它自己会对齐（见 AppendLocal、HandleAppend）。
				errs <- addr
				return
			}
			s.log.Warn("推给副本没成功", "vol", vol, "node", addr, "err", err)
			v.mu.Lock()
			if v.bad == nil {
				v.bad = map[string]bool{}
			}
			v.bad[addr] = true
			v.mu.Unlock()
			if s.bad != nil {
				s.bad(vol, addr)
			}
			errs <- addr
		}(addr)
	}
	wg.Wait()
	close(errs)
	var failed []string
	for a := range errs {
		failed = append(failed, a)
	}
	// 本机没写进去：这条记录不能算数（副本上可能已经有了，把它们都标成跟不上了，之后整卷重新同步）。
	if v.Length() < off+int64(len(data)) {
		v.mu.Lock()
		for _, a := range healthy {
			if v.bad == nil {
				v.bad = map[string]bool{}
			}
			v.bad[a] = true
		}
		v.mu.Unlock()
		return model.Run{}, failed, errors.New("本机的卷写不进去")
	}
	return model.Run{Vol: vol, Off: off, Len: int64(len(data)), Crc: Crc(data)}, failed, nil
}
