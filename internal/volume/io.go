package volume

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
)

// unreachableFor 是一台连不上的节点被记多久。这段时间里读数据把它排到最后，过了再试一次。
const unreachableFor = 5 * time.Second

// readOrder 把最近连不上的地址挪到最后，读的时候先问连得上的。
func (s *Store) readOrder(others []string) []string {
	s.umu.Lock()
	defer s.umu.Unlock()
	now := time.Now()
	for a, t := range s.unreachable {
		if now.Sub(t) >= unreachableFor {
			delete(s.unreachable, a)
		}
	}
	var late []string
	for _, a := range others {
		if _, bad := s.unreachable[a]; bad {
			late = append(late, a)
		}
	}
	if len(late) == 0 {
		return others
	}
	out := make([]string, 0, len(others))
	for _, a := range others {
		if _, bad := s.unreachable[a]; !bad {
			out = append(out, a)
		}
	}
	return append(out, late...)
}

// noteUnreachable 在一个地址连接不上时记下它。
func (s *Store) noteUnreachable(addr string, err error) {
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" {
		return
	}
	s.umu.Lock()
	s.unreachable[addr] = time.Now()
	s.umu.Unlock()
}

// ---- 和副本来往 ----

// staleErr：副本回 409——它比这条记录少了几条。at 是它现在到第几条（也就是它等着的那条的序号）。
type staleErr struct {
	at   uint64
	addr string
}

func (e *staleErr) Error() string {
	return fmt.Sprintf("%v: 副本 %s 现在到第 %d 条", ErrStale, e.addr, e.at)
}

func (e *staleErr) Unwrap() error { return ErrStale }

// ErrNotPrimary：对方说它自己才是这个卷的主副本、不收本机推去的记录。两边都当自己是主副本的时候，本机停止往这个卷里写。
var ErrNotPrimary = errors.New("the other copy says it is the primary of this volume")

// countingReader 数一下从请求体里读出了多少字节、读的时候出没出错。
type countingReader struct {
	r   io.Reader
	n   int64
	err error
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if err != nil && c.err == nil {
		c.err = err
	}
	return n, err
}

// pushStream 把一串记录（记录头 + 数据，一条接一条）整个推给一个副本，一次请求。
// body 读出来正好 length 个字节。副本回 409 说明它比这一串的头一条少了几条。
func (s *Store) pushStream(ctx context.Context, addr, vol string, body io.Reader, length int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.scheme+"://"+addr+"/v1/vol/"+vol+"/append", nil)
	if err != nil {
		return err
	}
	count := &countingReader{r: body}
	req.Body = io.NopCloser(count)
	req.ContentLength = length
	req.Header.Set("Content-Type", "application/octet-stream")
	if s.sign != nil {
		s.sign(req)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode != http.StatusConflict && count.n != length {
			s.log.Warn("推给副本的字节不够", "vol", vol, "node", addr, "应有", length, "读了", count.n, "读出错", count.err)
		}
		if resp.StatusCode == http.StatusConflict {
			var reply struct {
				At uint64 `json:"at"`
			}
			_ = json.Unmarshal(b, &reply)
			return &staleErr{at: reply.At, addr: addr}
		}
		if resp.StatusCode == http.StatusLocked {
			return fmt.Errorf("%w: %s", ErrNotPrimary, addr)
		}
		return fmt.Errorf("副本 %s 回 %d: %s", addr, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// fill 把卷里第 from 条起、第 to 条之前（不含）的记录推给 addr。它们在文件里是连着的一段，
// 所以按文件里的那一段推。缺得多的时候一段一段地推（每段不超过 fillChunk，见 fillRange）：
// 一个请求塞几个 GiB，副本那头收不下，网络抖一下也白传。to 是本机现在的条数时，一直推到文件末尾
// （之后新写的推不到，下一次会补）。要补的几条可能还没公布（见 finish）：等它公布了再推。
func (s *Store) fill(ctx context.Context, addr, vol string, from, to uint64) error {
	v, ok := s.get(vol)
	if !ok {
		return ErrGone
	}
	for from < to {
		a, b, next, err := s.fillRange(ctx, v, from, to)
		if err != nil {
			return err
		}
		if err = s.pushStream(ctx, addr, vol, io.NewSectionReader(v.f, a, b-a), b-a); err != nil {
			return err
		}
		from = next
	}
	return nil
}

// fillChunk 是补记录时一个请求最多带多少字节。是个变量：测试要把它调小了看分段对不对。
var fillChunk int64 = 128 << 20

// inlineFill 是推批次时副本回「缺了一段」，当场（等结果的写入还等着）最多补多少字节；再多就放到后台。
const inlineFill = 32 << 20

// maxFill 是一次最多给副本补多少条。缺得更多就放到后台慢慢补，不让等结果的写入跟着等。
const maxFill = 8192

// fillRange 定出从第 from 条起、到第 to 条之前要推的下一段在文件里的位置（a 到 b），以及推到第几条（next）。
// 最多 fillChunk 字节，并且切在记录的边界上；至少带一条（一条记录不超过 64 MiB）。
func (s *Store) fillRange(ctx context.Context, v *Vol, from, to uint64) (a, b int64, next uint64, err error) {
	for {
		v.mu.Lock()
		last := uint64(len(v.starts))
		if from >= to || (to > last && !v.flusher && len(v.queue) == 0 && len(v.syncQ) == 0) {
			// 要补的那几条本机没有，也没有哪一批落完之后会有。
			v.mu.Unlock()
			return 0, 0, 0, ErrGone
		}
		if to <= last {
			a = v.starts[from]
			b, next = v.n, to
			if to < last {
				b = v.starts[to]
			}
			if b-a > fillChunk {
				// 装到装不下为止：在 from 之后找最后一条还装得下的记录
				lo, hi := from+1, min(to, last-1)
				for lo < hi {
					mid := (lo + hi + 1) / 2
					if v.starts[mid]-a <= fillChunk {
						lo = mid
					} else {
						hi = mid - 1
					}
				}
				next, b = lo, v.starts[lo]
			}
			v.mu.Unlock()
			return a, b, next, nil
		}
		v.mu.Unlock()
		select {
		case <-ctx.Done():
			return 0, 0, 0, ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// Read 取一段数据：本机有就读本机，没有（或者本机那一份的这个位置上不是这条记录）就从给出地址的节点里
// 找一个读。读出来都核对校验值：哪一份不对就换下一台，不对的那一份记一笔（每张卷十秒记一次）。
func (s *Store) Read(ctx context.Context, run model.Run, others []string) ([]byte, error) {
	var last error
	if v, ok := s.get(run.Vol); ok {
		b, err := v.Read(run.Off, run.Len)
		switch {
		case err == nil && run.Crc != 0 && Crc(b) != run.Crc:
			// 位置上是一条完好的记录，可内容不是这一条：本机这一份的这个位置被别的记录占过。
			last = fmt.Errorf("%w: 本机卷 %s 位置 %d 上的内容和元数据对不上", ErrCorrupt, run.Vol, run.Off)
			s.noteSuspect(run.Vol, "本机", last)
		case err == nil:
			return b, nil
		default:
			last = err // 本机这份坏了或者缺了：记住原因，别的节点上也读不到时把它报出去
		}
	}
	for _, addr := range s.readOrder(others) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.scheme+"://"+addr+"/v1/vol/"+run.Vol+"/read?off="+strconv.FormatInt(run.Off, 10)+"&len="+strconv.FormatInt(run.Len, 10), nil)
		if err != nil {
			return nil, err
		}
		if s.sign != nil {
			s.sign(req)
		}
		resp, err := s.client.Do(req)
		if err != nil {
			s.noteUnreachable(addr, err) // 连不上：这一会儿别再先问它
			last = err
			continue
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, run.Len+1))
		resp.Body.Close()
		if err == nil && resp.StatusCode == http.StatusOK {
			if int64(len(b)) == run.Len && (run.Crc == 0 || Crc(b) == run.Crc) {
				return b, nil
			}
			last = fmt.Errorf("%w: %s 上卷 %s 位置 %d 上的内容和元数据对不上", ErrCorrupt, addr, run.Vol, run.Off)
			s.noteSuspect(run.Vol, addr, last)
			continue
		}
		if err == nil {
			err = fmt.Errorf("读 %s 的卷回 %d", addr, resp.StatusCode)
		}
		last = err
	}
	if last == nil {
		last = fmt.Errorf("%w: 卷 %s 没有可读的副本", ErrGone, run.Vol)
	}
	return nil, last
}

// noteSuspect 记一笔「这一份的这个位置上内容不对」。同一张卷十秒以内只记一次。
func (s *Store) noteSuspect(vol, where string, err error) {
	if s.log == nil {
		return
	}
	s.umu.Lock()
	if s.suspectAt == nil {
		s.suspectAt = map[string]time.Time{}
	}
	if time.Since(s.suspectAt[vol]) < 10*time.Second {
		s.umu.Unlock()
		return
	}
	s.suspectAt[vol] = time.Now()
	s.umu.Unlock()
	s.log.Warn("卷的这一份上有位置的内容和元数据对不上，这次读换了另一份", "vol", vol, "copy", where, "err", err)
}

// Read 取卷里的一条记录并核对校验值。
func (v *Vol) Read(off, l int64) ([]byte, error) {
	// 只在看边界的时候拿锁：读文件的时候不拿着，落盘的期间读不被挡住。
	v.mu.Lock()
	n := v.n
	v.mu.Unlock()
	if off < HeaderSize || l <= 0 || off+l > n {
		return nil, ErrGone
	}
	var h [HeaderSize]byte
	if _, err := v.f.ReadAt(h[:], off-HeaderSize); err != nil {
		return nil, err
	}
	if h[0] != 'A' || h[1] != 'R' || int64(binary.BigEndian.Uint64(h[8:16])) != off || int64(binary.BigEndian.Uint64(h[16:24])) != l {
		return nil, ErrCorrupt
	}
	b := make([]byte, l)
	if _, err := v.f.ReadAt(b, off); err != nil {
		return nil, err
	}
	if Crc(b) != binary.BigEndian.Uint32(h[24:28]) {
		return nil, ErrCorrupt
	}
	return b, nil
}

// ---- 作废 ----

// Void 把一段段数据记进作废清单（本机内存 + <卷号>.void 文件）。重复记、记不存在的都不算错。
func (s *Store) Void(vol string, runs []model.Run) error {
	v, ok := s.get(vol)
	if !ok {
		return nil // 本机没有这个卷，没什么可作废的
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	var buf []byte
	for _, r := range runs {
		if r.Vol != vol {
			continue
		}
		if _, dup := v.void[r.Off]; dup {
			continue
		}
		v.void[r.Off] = r.Len
		buf = binary.BigEndian.AppendUint64(buf, uint64(r.Off))
		buf = binary.BigEndian.AppendUint64(buf, uint64(r.Len))
	}
	if len(buf) == 0 {
		return nil
	}
	f, err := os.OpenFile(voidPath(s.path(vol)), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(buf)
	return err
}

// SendVoid 让别的节点把它们那份里的这些数据作废。对方收不到就算了（它那边核对存活时会发现）。
func (s *Store) SendVoid(ctx context.Context, addr, vol string, runs []model.Run) error {
	body, _ := json.Marshal(runs)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.scheme+"://"+addr+"/v1/vol/"+vol+"/void", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.sign != nil {
		s.sign(req)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("作废通知被 %s 回了 %d", addr, resp.StatusCode)
	}
	return nil
}

// Stats 是一个卷在本机这一份的统计。
type Stats struct {
	Vol   string
	Total int64 // 文件长度
	Live  int64 // 没作废的数据长度（不含记录头）
	Void  int64 // 作废的数据长度
}

// StatsOf 统计一个卷：写了多少、作废多少、还活着多少（按作废清单算，只是估计）。
func (s *Store) StatsOf(vol string) (Stats, bool) {
	v, ok := s.get(vol)
	if !ok {
		return Stats{}, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	st := Stats{Vol: vol, Total: v.n}
	for _, l := range v.void {
		st.Void += l
	}
	st.Live = v.n - HeaderSize*int64(v.seq) - st.Void
	if st.Live < 0 {
		st.Live = 0
	}
	return st, true
}

// Blocks 按顺序列出卷里全部记录的位置（压实的时候用）。
func (s *Store) Blocks(vol string) ([]model.Run, error) {
	v, ok := s.get(vol)
	if !ok {
		return nil, fmt.Errorf("%w: 卷 %s 不在本机", ErrGone, vol)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	var h [HeaderSize]byte
	var out []model.Run
	for pos := int64(0); pos+HeaderSize <= v.n; {
		if _, err := v.f.ReadAt(h[:], pos); err != nil {
			return nil, err
		}
		if h[0] != 'A' || h[1] != 'R' {
			return nil, fmt.Errorf("%w: 位置 %d", ErrCorrupt, pos)
		}
		off := int64(binary.BigEndian.Uint64(h[8:16]))
		l := int64(binary.BigEndian.Uint64(h[16:24]))
		if off != pos+HeaderSize || l < 0 || pos+HeaderSize+l > v.n {
			return nil, fmt.Errorf("%w: 位置 %d", ErrCorrupt, pos)
		}
		out = append(out, model.Run{Vol: vol, Off: off, Len: l, Crc: binary.BigEndian.Uint32(h[24:28])})
		pos += HeaderSize + l
	}
	return out, nil
}

// NewID 生成一个新的卷编号：<节点名>-<纳秒时间的 36 进制>-<随机>。
func NewID(node string) string {
	var b [4]byte
	rand.Read(b[:])
	return fmt.Sprintf("%s-%x-%s", node, time.Now().UnixNano(), hex4(b))
}

func hex4(b [4]byte) string {
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	n := binary.BigEndian.Uint32(b[:])
	out := make([]byte, 7)
	for i := 6; i >= 0; i-- {
		out[i] = digits[n%36]
		n /= 36
	}
	return string(out)
}

// Create 在本机新建（或打开）一个卷的文件。编号由调用方定。
func (s *Store) Create(vol string) error {
	_, err := s.open(vol)
	return err
}

// Has 说明本机有没有这个卷。
func (s *Store) Has(vol string) bool {
	_, ok := s.get(vol)
	return ok
}

// ModTime 是一个卷的文件最后一次改动的时间；本机没有这个卷返回零值。
func (s *Store) ModTime(vol string) time.Time {
	info, err := os.Stat(s.path(vol))
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// List 列出本机全部卷的编号。
func (s *Store) List() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.vols))
	for id := range s.vols {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Remove 删掉本机的一个卷（文件、作废清单一起删）。
func (s *Store) Remove(vol string) error {
	s.mu.Lock()
	v, ok := s.vols[vol]
	if ok {
		delete(s.vols, vol)
	}
	s.mu.Unlock()
	if !ok {
		return os.Remove(s.path(vol))
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	err := v.f.Close()
	if e := os.Remove(s.path(vol)); e != nil && err == nil {
		err = e
	}
	os.Remove(voidPath(s.path(vol)))
	return err
}

// Bytes 是本机卷目录里卷一共占多少字节。
func (s *Store) Bytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, v := range s.vols {
		v.mu.Lock()
		n += v.n
		v.mu.Unlock()
	}
	return n
}

// ---- 别的节点来访问本机这一份 ----

// maxBatch 是一次推给副本的请求体最多多大。
const maxBatch = 1 << 30

// HandleAppend：POST /v1/vol/{id}/append，请求体是一串记录（记录头 + 数据，一条接一条），接在本机这一份的后面。
// 推来的第一条比本机等着的那条靠后：本机中间缺了，回 409 并说出本机到第几条了（主副本会把缺的补来）。
// 开头几条本机早有了（重发的）：跳过，不算错。
func (s *Store) HandleAppend(w http.ResponseWriter, r *http.Request) {
	vol := pathVol(r)
	if vol == "" {
		writeErr(w, http.StatusBadRequest, errors.New("卷号没给"))
		return
	}
	v, err := s.open(vol)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if v.owner.Load() {
		// 本机是这个卷的主副本：记录只会从本机推出去。别处往这里推，说明两边的卷表不一致；
		// 收下来两边这份都会对不上，所以不收。对方收到 423 会停止往这个卷里写（见 pushItems）。
		writeJSON(w, http.StatusLocked, map[string]any{"error": "本机是这个卷的主副本，不收别处推来的记录", "primary": s.self})
		return
	}
	deadline := time.Now().Add(turnWait)
	// 整批收完才落一次盘；写的时候占着 wmu，落盘在 wmu 外面：上一批还在落的时候，下一批就可以先写进来。
	// 落完了才回话，所以对方收到回话时这一批一定在盘上（见 smu：落盘一次来一个，后一次把前面的也带下去）。
	// 次序由主副本保证（一批接一批推，前面的先发）；前后两批同时在路上时后一批可能先到，那就先等一等（见 waitForTurn）。
	br := bufio.NewReaderSize(http.MaxBytesReader(w, r.Body, maxBatch), 64<<10)
	pos, err := firstPos(br)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	stale := false
	for {
		v.wmu.Lock()
		if pos <= v.length() {
			break
		}
		v.wmu.Unlock()
		// 轮到本机等着的那一条才写。还没轮到：排在前面那一批多半还在路上，等它写完。
		if time.Now().After(deadline) {
			stale = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if stale {
		// 等到头还没来，是真的中间缺了：之后推来的都会对不上。记下来（等控制循环整卷重新拷），
		// 同时告诉对方本机到第几条了：对方是主副本的话，它会把缺的补推过来。
		s.markBehind(vol)
		s.log.Warn("副本缺了一段", "vol", vol, "from", r.RemoteAddr, "have", v.length(), "want", pos, "seq", v.nextSeq())
		writeJSON(w, http.StatusConflict, map[string]any{"error": ErrStale.Error(), "at": v.nextSeq()})
		return
	}
	n, err := v.appendStream(br)
	v.wmu.Unlock()
	if err == nil {
		v.smu.Lock()
		err = v.SyncFile()
		v.smu.Unlock()
	}
	if err != nil && !errors.Is(err, ErrStale) {
		s.log.Warn("收下推来的记录没成", "vol", vol, "err", err, "from", r.RemoteAddr, "seq", v.nextSeq())
	}
	if err != nil {
		if errors.Is(err, ErrStale) {
			s.markBehind(vol)
			writeJSON(w, http.StatusConflict, map[string]any{"error": ErrStale.Error(), "at": v.nextSeq()})
			return
		}
		writeErr(w, statusOf(err), err)
		return
	}
	// 接上了：本机之前缺的那一段已经被补上了。
	s.clearBehind(vol)
	writeJSON(w, http.StatusOK, map[string]any{"count": n, "seq": v.nextSeq()})
}

// turnWait 是副本等「排在前面那一批」最多等多久。
const turnWait = 2 * time.Second

// firstPos 看请求体里头一条记录的记录头，算出它的记录头在文件里的位置。请求体是空的回 io.EOF；
// 记录头认不出来回 -1（不挡着往下走，由 appendStream 报错）。
func firstPos(br *bufio.Reader) (int64, error) {
	h, err := br.Peek(HeaderSize)
	if err != nil {
		if errors.Is(err, io.EOF) && len(h) == 0 {
			return 0, io.EOF
		}
		return 0, err
	}
	if h[0] != 'A' || h[1] != 'R' {
		return -1, nil
	}
	return int64(binary.BigEndian.Uint64(h[8:16])) - HeaderSize, nil
}

// HandleRead：GET /v1/vol/{id}/read?off=&len=
func (s *Store) HandleRead(w http.ResponseWriter, r *http.Request) {
	vol := pathVol(r)
	off, e1 := strconv.ParseInt(r.URL.Query().Get("off"), 10, 64)
	l, e2 := strconv.ParseInt(r.URL.Query().Get("len"), 10, 64)
	if vol == "" || e1 != nil || e2 != nil || l <= 0 || l > MaxBlock {
		writeErr(w, http.StatusBadRequest, errors.New("偏移或长度不对"))
		return
	}
	v, ok := s.get(vol)
	if !ok {
		writeErr(w, http.StatusNotFound, ErrGone)
		return
	}
	b, err := v.Read(off, l)
	if err != nil {
		writeErr(w, statusOf(err), err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(b)
}

// HandleCopy：GET /v1/vol/{id}/copy，把这个卷从头到尾原样传过去（给新副本同步用）。
// 传的是打开那一刻的长度，之后新写进去的不包括在内。
func (s *Store) HandleCopy(w http.ResponseWriter, r *http.Request) {
	vol := pathVol(r)
	v, ok := s.get(vol)
	if !ok {
		writeErr(w, http.StatusNotFound, ErrGone)
		return
	}
	v.mu.Lock()
	n := v.n
	v.mu.Unlock()
	f, err := os.Open(s.path(vol))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	if n > 0 {
		if _, err := io.CopyN(w, io.NewSectionReader(f, 0, n), n); err != nil {
			return
		}
	}
}

// HandlePut：PUT /v1/vol/{id}/copy，把传来的整个卷存成本机这一份（新副本同步用）。
// 卷已经在本机了就不收，回 409。
func (s *Store) HandlePut(w http.ResponseWriter, r *http.Request) {
	vol := pathVol(r)
	if vol == "" {
		writeErr(w, http.StatusBadRequest, errors.New("卷号不对"))
		return
	}
	if _, ok := s.get(vol); ok {
		writeErr(w, http.StatusConflict, errors.New("本机已经有这个卷了"))
		return
	}
	tmp := s.path(vol) + ".part"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	_, err = io.Copy(f, r.Body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, s.path(vol))
	}
	if err != nil {
		os.Remove(tmp)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if _, err := s.open(vol); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleVoid：POST /v1/vol/{id}/void，请求体是一串 Run。
func (s *Store) HandleVoid(w http.ResponseWriter, r *http.Request) {
	vol := pathVol(r)
	var runs []model.Run
	if vol == "" || json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&runs) != nil {
		writeErr(w, http.StatusBadRequest, errors.New("请求体不对"))
		return
	}
	if err := s.Void(vol, runs); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Sync 把 addr 那个节点上的卷 vol 原样拷到本机。本机有完整的一份就不拷；
// 本机那一份缺了一段（见 Behind）就用拷来的整个换掉。
func (s *Store) Sync(ctx context.Context, addr, vol string) error {
	if s.Has(vol) && !s.Behind(vol) {
		return nil
	}
	return s.copyWhole(ctx, addr, vol)
}

// Refit 不论本机有没有这一份，都用 addr 上的整个换掉本机的：本机那一份比主副本短、
// 补尾巴（见 CatchUp）又没补上的时候用。
func (s *Store) Refit(ctx context.Context, addr, vol string) error {
	return s.copyWhole(ctx, addr, vol)
}

// Gap 是副本那一头用的：问 addr 上这个卷到第几条了，算出本机这一份差了几条。
// 本机不比它短就是 0。
func (s *Store) Gap(ctx context.Context, addr, vol string) (int, error) {
	v, ok := s.get(vol)
	if !ok {
		return 0, ErrGone
	}
	far, err := s.stat(ctx, addr, vol)
	if err != nil {
		return 0, err
	}
	if far <= v.nextSeq() {
		return 0, nil
	}
	return int(far - v.nextSeq()), nil
}

// CatchUp 让 addr 把本机缺的那一截记录推过来：告诉它「本机到第几条了」（见 HandleCaught），
// 它从那一条起接着推。推是对方在后台做的，这里不等它推完。
func (s *Store) CatchUp(ctx context.Context, addr, vol string) error {
	v, ok := s.get(vol)
	if !ok {
		return ErrGone
	}
	return s.caught(ctx, addr, vol, v.nextSeq())
}

// stat 问 addr 上这个卷已经有了几条。
func (s *Store) stat(ctx context.Context, addr, vol string) (uint64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.scheme+"://"+addr+"/v1/vol/"+vol+"/stat", nil)
	if err != nil {
		return 0, err
	}
	if s.sign != nil {
		s.sign(req)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("问 %s 上卷 %s 到第几条，对方回 %d", addr, vol, resp.StatusCode)
	}
	var reply struct {
		Seq uint64 `json:"seq"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&reply); err != nil {
		return 0, err
	}
	return reply.Seq, nil
}

// HandleStat：GET /v1/vol/{id}/stat，说出本机这一份已经有了几条（副本拿它核对自己是不是短了一截）。
func (s *Store) HandleStat(w http.ResponseWriter, r *http.Request) {
	vol := pathVol(r)
	v, ok := s.get(vol)
	if !ok {
		writeErr(w, http.StatusNotFound, ErrGone)
		return
	}
	v.mu.Lock()
	n, seq := v.n, v.seq
	v.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"seq": seq, "length": n})
}

func (s *Store) copyWhole(ctx context.Context, addr, vol string) error {
	if s.self != "" {
		defer func() {
			// 拷完了告诉来源一声「我跟上了」：来源是主副本的话，它会把本机从「跟不上了」里去掉，接着推。
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if v, ok := s.get(vol); ok {
				_ = s.caught(ctx, addr, vol, v.nextSeq())
			}
		}()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.scheme+"://"+addr+"/v1/vol/"+vol+"/copy", nil)
	if err != nil {
		return err
	}
	if s.sign != nil {
		s.sign(req)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w：来源 %s 上已经没有卷 %s", ErrGone, addr, vol)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("从 %s 拷卷 %s，对方回 %d", addr, vol, resp.StatusCode)
	}
	tmp := s.path(vol) + ".part"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, resp.Body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	closed := false
	if err == nil {
		// 本机原来那一份（缺了一段的、或者短了一截的）先收掉再换：Windows 上换不掉还开着的文件。
		s.mu.Lock()
		if old, ok := s.vols[vol]; ok {
			old.f.Close()
			delete(s.vols, vol)
			closed = true
		}
		s.mu.Unlock()
		err = os.Rename(tmp, s.path(vol))
	}
	if err != nil {
		os.Remove(tmp)
		if closed {
			// 没换成：原来那一份还在原地，把它重新打开
			if _, oerr := s.open(vol); oerr != nil {
				return fmt.Errorf("换上新的一份没成（%v），原来那一份也打不开了：%w", err, oerr)
			}
		}
		return err
	}
	s.clearBehind(vol)
	v, err := s.open(vol)
	if err != nil {
		return err
	}
	v.TruncateTorn()
	return nil
}

// caught 告诉 addr：本机的卷 vol 已经跟到第 n 条了。
func (s *Store) caught(ctx context.Context, addr, vol string, n uint64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.scheme+"://"+addr+"/v1/vol/"+vol+"/caught?n="+strconv.FormatUint(n, 10)+"&who="+s.self, nil)
	if err != nil {
		return err
	}
	if s.sign != nil {
		s.sign(req)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("告诉 %s 本机跟上了，对方回 %d", addr, resp.StatusCode)
	}
	return nil
}

// HandleCaught：POST /v1/vol/{id}/caught?n=序号&who=副本地址。副本整卷重新拷完之后调：它跟上了，接着给它推。
func (s *Store) HandleCaught(w http.ResponseWriter, r *http.Request) {
	vol := pathVol(r)
	who := r.URL.Query().Get("who")
	if vol == "" || who == "" {
		writeErr(w, http.StatusBadRequest, errors.New("卷号或副本地址没给"))
		return
	}
	v, ok := s.get(vol)
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("本机没有这个卷"))
		return
	}
	n, err := strconv.ParseUint(r.URL.Query().Get("n"), 10, 64)
	if err != nil {
		n = 0 // 没说到第几条：从头补（第一条的序号就是 0）
	}
	// 副本是按某一刻的文件拷的，拷完之后主副本可能又写了几条：把差的这一截在后台补推过去（不挡着对方）。
	// 补完之前新写的批次不给它推，补齐了才接着推，两头不会落在同一段上。
	s.startCatchUp(v, who, n, "副本整卷重新拷完了")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Register 把卷的几个接口挂到内部端口上。
func (s *Store) Register(h func(pattern string, fn http.HandlerFunc)) {
	h("/v1/vol/{id}/stat", s.HandleStat)
	h("/v1/vol/{id}/append", s.HandleAppend)
	h("/v1/vol/{id}/read", s.HandleRead)
	h("/v1/vol/{id}/copy", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.HandleCopy(w, r)
		case http.MethodPut:
			s.HandlePut(w, r)
		default:
			w.Header().Set("Allow", "GET, PUT")
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	h("/v1/vol/{id}/void", s.HandleVoid)
	h("/v1/vol/{id}/caught", s.HandleCaught)
}

// pathVol 取地址里的卷号。
func pathVol(r *http.Request) string { return r.PathValue("id") }

func statusOf(err error) int {
	switch {
	case errors.Is(err, ErrStale):
		return http.StatusConflict
	case errors.Is(err, ErrGone):
		return http.StatusNotFound
	case errors.Is(err, ErrCorrupt):
		return http.StatusInternalServerError
	default:
		return http.StatusInternalServerError
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

type errBody struct {
	Error string `json:"error"`
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, errBody{Error: err.Error()})
}
