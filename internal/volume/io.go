package volume

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"arkos/internal/model"
)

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

// push 把一条记录推给一个副本。
func (s *Store) push(ctx context.Context, addr, vol string, seq uint64, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v1/vol/"+vol+"/append?n="+strconv.FormatUint(seq, 10), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if s.sign != nil {
		s.sign(req)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusConflict {
			var reply struct {
				At uint64 `json:"at"`
			}
			_ = json.Unmarshal(body, &reply)
			return &staleErr{at: reply.At, addr: addr}
		}
		return fmt.Errorf("副本 %s 回 %d: %s", addr, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// Read 取一段数据：本机有就读本机，没有就从给出地址的节点里找一个读。读出来核对校验值。
func (s *Store) Read(ctx context.Context, run model.Run, others []string) ([]byte, error) {
	var last error
	if v, ok := s.get(run.Vol); ok {
		if b, err := v.Read(run.Off, run.Len); err == nil {
			return b, nil
		} else {
			last = err // 本机这份坏了或者缺了：记住原因，别的节点上也读不到时把它报出去
		}
	}
	for _, addr := range others {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/vol/"+run.Vol+"/read?off="+strconv.FormatInt(run.Off, 10)+"&len="+strconv.FormatInt(run.Len, 10), nil)
		if err != nil {
			return nil, err
		}
		if s.sign != nil {
			s.sign(req)
		}
		resp, err := s.client.Do(req)
		if err != nil {
			last = err
			continue
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, run.Len+1))
		resp.Body.Close()
		if err == nil && resp.StatusCode == http.StatusOK {
			if int64(len(b)) != run.Len || (run.Crc != 0 && Crc(b) != run.Crc) {
				return nil, ErrCorrupt
			}
			return b, nil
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

// Read 取卷里的一条记录并核对校验值。
func (v *Vol) Read(off, l int64) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if off < HeaderSize || l <= 0 || off+l > v.n {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v1/vol/"+vol+"/void", bytes.NewReader(body))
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

const maxBody = MaxBlock + 1

// HandleAppend：POST /v1/vol/{id}/append?n=序号，请求体是这条记录的数据。
// 序号比本机期望的大：本机少了一条，回 409（主副本会不再给本机推）。
// 序号比期望的小：这条早写过了，回 200。
func (s *Store) HandleAppend(w http.ResponseWriter, r *http.Request) {
	vol := pathVol(r)
	seq, err := strconv.ParseUint(r.URL.Query().Get("n"), 10, 64)
	if err != nil || vol == "" {
		writeErr(w, http.StatusBadRequest, errors.New("卷号或序号不对"))
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(data) == 0 || len(data) > MaxBlock {
		writeErr(w, http.StatusBadRequest, errors.New("一条记录的长度要在 1 到 8 MiB 之间"))
		return
	}
	v, err := s.open(vol)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	off, err := v.AppendLocal(seq, data)
	if err != nil {
		if errors.Is(err, ErrStale) {
			// 中间缺了一条：之后推来的都会对不上。记下来（等控制循环整卷重新拷），
			// 同时告诉对方本机到第几条了：对方是主副本的话，它会把缺的补推过来。
			s.markBehind(vol)
			writeJSON(w, http.StatusConflict, map[string]any{"error": ErrStale.Error(), "at": v.nextSeq()})
			return
		}
		writeErr(w, statusOf(err), err)
		return
	}
	// 这条接上了：本机之前缺的那一段已经被补上了。
	s.clearBehind(vol)
	writeJSON(w, http.StatusOK, map[string]any{"off": off, "seq": v.nextSeq()})
}

func (v *Vol) nextSeq() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.seq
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/vol/"+vol+"/copy", nil)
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
	if err == nil {
		err = os.Rename(tmp, s.path(vol))
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	s.clearBehind(vol)
	// 本机原来那一份（缺了一段）先收掉，再按新文件打开。
	s.mu.Lock()
	if old, ok := s.vols[vol]; ok {
		old.f.Close()
		delete(s.vols, vol)
	}
	s.mu.Unlock()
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
		"http://"+addr+"/v1/vol/"+vol+"/caught?n="+strconv.FormatUint(n, 10)+"&who="+s.self, nil)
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
	v.mu.Lock()
	delete(v.bad, who)
	v.mu.Unlock()
	n, err := strconv.ParseUint(r.URL.Query().Get("n"), 10, 64)
	if err != nil {
		n = 0 // 没说到第几条：从头补（第一条的序号就是 0）
	}
	// 副本是按某一刻的文件拷的，拷完之后主副本可能又写了几条：把差的这一截补推过去（在后台做，不挡着对方）。
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := s.catchUp(ctx, who, vol, n); err != nil {
			s.log.Warn("给副本补推没做完", "vol", vol, "replica", who, "err", err)
			v.mu.Lock()
			v.bad[who] = true
			v.mu.Unlock()
		}
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// catchUp 把卷里第 from 条起（含）到现在的记录依次推给 addr。期间不让别的记录插进来，
// 这样推完的时候副本和本机是齐的。
func (s *Store) catchUp(ctx context.Context, addr, vol string, from uint64) error {
	v, ok := s.get(vol)
	if !ok {
		return ErrGone
	}
	v.wmu.Lock()
	defer v.wmu.Unlock()
	cur := v.nextSeq()
	if from >= cur {
		return nil
	}
	return s.fill(ctx, addr, vol, from, cur)
}

// maxFill 是一次最多给副本补多少条。缺得更多就不补了：让这个副本整卷重新拷更划算。
const maxFill = 256

// fill 把卷里第 from 条起、第 to 条之前（不含）的记录依次推给 addr。
// 调用的时候要拿着这个卷的写锁（Append 和 catchUp 里都是），这样补的期间文件尾不会再长。
func (s *Store) fill(ctx context.Context, addr, vol string, from, to uint64) error {
	v, ok := s.get(vol)
	if !ok {
		return ErrGone
	}
	off := int64(0)
	// 先数到第 from 条记录的位置：一条接一条，每条的长度写在它自己的记录头里。
	for seq := uint64(1); seq < from; seq++ {
		l, err := v.recordLen(off)
		if err != nil {
			return err
		}
		off += HeaderSize + l
	}
	for seq := from; seq < to; seq++ {
		l, err := v.recordLen(off)
		if err != nil {
			return err
		}
		data, err := v.Read(off+HeaderSize, l)
		if err != nil {
			return err
		}
		if err := s.push(ctx, addr, vol, seq, data); err != nil {
			return err
		}
		off += HeaderSize + l
	}
	return nil
}

// recordLen 读出 off 这个位置上记录头里写的长度。
func (v *Vol) recordLen(off int64) (int64, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if off+HeaderSize > v.n {
		return 0, ErrGone
	}
	var h [HeaderSize]byte
	if _, err := v.f.ReadAt(h[:], off); err != nil {
		return 0, err
	}
	if h[0] != 'A' || h[1] != 'R' || int64(binary.BigEndian.Uint64(h[8:16])) != off+HeaderSize {
		return 0, ErrCorrupt
	}
	return int64(binary.BigEndian.Uint64(h[16:24])), nil
}

// Register 把卷的几个接口挂到内部端口上。
func (s *Store) Register(h func(pattern string, fn http.HandlerFunc)) {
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
