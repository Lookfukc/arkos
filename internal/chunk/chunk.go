// Package chunk 管数据块：文件内容按固定大小切块，每块是一个不可变的文件，按内容编号存放。
//
// 块编号是这块内容的 SHA-256，所以同一份数据不管写多少次都是同一个文件、同一个编号；
// 块一旦写好就不再修改，副本之间不存在「新旧」的问题——修复只是把缺的补上、把多的删掉。
// 这个包只管本机的 chunks/ 目录和访问其它节点的块，元数据（哪块在哪个节点）由 store 包的元数据集群记。
package chunk

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// MaxSize 是一个数据块的上限，超过它的内容按它切块。
const MaxSize = 16 << 20

// Grace 是保护期：刚写过（或刚被复用）的块文件不马上删。
// 一份数据正在重写时，旧内容的释放可能同时发生；只删保护期之外的文件，就不会把正在写的块删掉。
const Grace = 10 * time.Minute

// pushParallel 是一次上传里同时推给同一个节点的块数上限。
const pushParallel = 4

var (
	// ErrCorrupt 表示读到的块和登记的编号对不上（内容被改过、长度不对）。带它的错误说明那一份副本确实坏了。
	ErrCorrupt = errors.New("数据块校验失败")
	// ErrGone 表示一块数据的所有副本都读不到。
	ErrGone = errors.New("数据块的所有副本都读不到")
)

// Spec 描述一块：编号、在所属内容里的偏移、长度。
type Spec struct {
	ID     string `json:"id"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
}

// Node 是一个可以存放块的节点：节点名和它的内部地址。
type Node struct {
	ID   string `json:"id"`
	Addr string `json:"addr"`
}

// Store 管理本机的 chunks/ 目录。
type Store struct {
	root   string // <data>/chunks
	tmp    string // <data>/tmp，写入中的块文件先放这里
	self   string // 本机节点名
	secret string // 节点间通信的密钥，别的节点来取块、推块时要带上
	client *Client
	log    *slog.Logger

	// locks 按块编号分 64 组，让「放一块进来」和「删同一块」互斥。放置是先确认本机那份是好的再沿用，
	// 这中间不能有别的线程把它删掉，否则会出现「登记说放在这里了、文件却不在」。
	// 按块分开加锁是因为确认要把整个文件读一遍算编号，块大的时候很慢，不同的块不该在后面排队。
	locks [64]sync.Mutex
}

// lockFor 给出管着这一块的锁。只看编号的前几位就够了：编号是内容的摘要，各位是均匀的。
func (s *Store) lockFor(id string) *sync.Mutex {
	var h uint32 = 2166136261
	for i := 0; i < len(id) && i < 8; i++ {
		h = (h ^ uint32(id[i])) * 16777619
	}
	return &s.locks[h%uint32(len(s.locks))]
}

// Open 打开（必要时创建）块目录。self 是本机节点名，secret 是节点间通信的密钥。
func Open(dir, tmp, self, secret string, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	for _, d := range []string{dir, tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	return &Store{root: dir, tmp: tmp, self: self, secret: secret, client: NewClient(secret), log: log}, nil
}

// Self 返回本机节点名。
func (s *Store) Self() string { return s.self }

// Client 返回访问其它节点的客户端。
func (s *Store) Client() *Client { return s.client }

// Path 返回一块在本机的文件路径。id 必须是合法的块编号。
func (s *Store) Path(id string) string { return filepath.Join(s.root, id[:2], id) }

// Exists 判断一块的文件此刻在不在本机。只看文件在不在，不读内容。
func (s *Store) Exists(id string) bool {
	_, err := os.Stat(s.Path(id))
	return err == nil
}

// ValidID 判断 s 是不是合法的块编号（64 位小写十六进制）。编号会拼进文件路径，外部传来的值先过它。
func ValidID(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Sum 返回 b 的内容编号。
func Sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func newName() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Has 判断本机有没有这块文件。
func (s *Store) Has(id string) bool {
	_, err := os.Stat(s.Path(id))
	return err == nil
}

// Verify 检查本机的一块是不是完好：长度和内容编号都对。文件不在、读不了都算不好。
func (s *Store) Verify(id string, size int64) bool {
	return ValidID(id) && s.verify(s.Path(id), Spec{ID: id, Size: size}) == nil
}

// corruptError 说明哪一块坏了、为什么。
type corruptError struct {
	id  string
	msg string
}

func (e *corruptError) Error() string { return e.id + ": " + e.msg }
func (e *corruptError) Unwrap() error { return ErrCorrupt }

// verify 检查 path 处的文件是不是 spec 这一块：长度相等且内容编号一致。任何一项不符都返回错误。
func (s *Store) verify(path string, spec Spec) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() != spec.Size {
		return &corruptError{spec.ID, "文件长度不对"}
	}
	h := sha256.New()
	if _, err := io.CopyN(h, f, spec.Size); err != nil {
		return &corruptError{spec.ID, "文件读不完"}
	}
	if hex.EncodeToString(h.Sum(nil)) != spec.ID {
		return &corruptError{spec.ID, "内容编号对不上"}
	}
	return nil
}

// readLocal 读出本机的一块并校验，返回装着内容的缓冲区，用完要 Put 回去。
// 文件不存在返回普通错误；长度不对、校验不过返回带 ErrCorrupt 的错误。
func (s *Store) readLocal(spec Spec) ([]byte, error) {
	f, err := os.Open(s.Path(spec.ID))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() != spec.Size {
		return nil, &corruptError{spec.ID, "文件长度不对"}
	}
	buf := get(int(spec.Size))
	if _, err := io.ReadFull(f, buf[:spec.Size]); err != nil {
		Put(buf)
		return nil, &corruptError{spec.ID, "文件读不完"}
	}
	if Sum(buf[:spec.Size]) != spec.ID {
		Put(buf)
		return nil, &corruptError{spec.ID, "内容编号对不上"}
	}
	return buf, nil
}

// remove 删掉本机的一块；不存在时静默返回。
func (s *Store) remove(id string) error {
	if err := os.Remove(s.Path(id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Remove 删掉本机的一块，不看保护期。只用于确定这份文件是坏的、或者确定没人要的时候。
func (s *Store) Remove(id string) error {
	if !ValidID(id) {
		return errors.New("非法的块编号")
	}
	mu := s.lockFor(id)
	mu.Lock()
	defer mu.Unlock()
	return s.remove(id)
}

// RemoveStale 删掉本机一块超过保护期的文件，返回是否真的删了。
// 文件还在保护期内（刚写过或刚被复用）就先留着，之后的巡检会再来看。
func (s *Store) RemoveStale(id string, grace time.Duration) bool {
	if !ValidID(id) {
		return false
	}
	mu := s.lockFor(id)
	mu.Lock()
	defer mu.Unlock()
	path := s.Path(id)
	st, err := os.Stat(path)
	if err != nil || time.Since(st.ModTime()) < grace {
		return false
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		s.log.Warn("删除数据块失败", "id", id, "err", err)
		return false
	}
	return true
}

// touch 把一块文件的修改时间更新到现在，表示「这一份正在被使用」。
func (s *Store) touch(id string) {
	now := time.Now()
	_ = os.Chtimes(s.Path(id), now, now)
}

// Replace 把 path 处刚写好的文件放进块目录成为 spec 这一块。
// 本机已经有一份完好的就沿用旧文件（只更新修改时间），新文件直接丢掉——同一份数据重写时不会动到正在被读的文件。
// 返回 true 表示这一次真的改了名。改名失败时不动 path 处的文件：这份文件可能还要推给别的节点。
func (s *Store) Replace(tmp string, spec Spec) (bool, error) {
	mu := s.lockFor(spec.ID)
	mu.Lock()
	defer mu.Unlock()
	dst := s.Path(spec.ID)
	if err := s.verify(dst, spec); err == nil {
		_ = os.Remove(tmp)
		s.touch(spec.ID)
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	// Windows 上目标已存在时改名会失败，先删掉旧的（上面已经确认它是坏的）。
	_ = os.Remove(dst)
	if err := os.Rename(tmp, dst); err != nil {
		return false, err
	}
	return true, nil
}

// syncFile 把一个文件的内容刷到盘上。Windows 上只读打开的句柄不让刷盘（报拒绝访问），所以用读写方式打开。
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// syncDir 把目录的改动刷到盘上。文件落盘了，不等于它的文件名也落盘了：新文件改了名要把所在目录刷一次才算数，
// 不然断电之后可能元数据里记着这一块、文件却没了。
// Windows 上不做：对目录句柄刷盘等于把整个卷都刷一遍，一次要几百毫秒，而 NTFS 的改名本身是记日志的。
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Keep 接收另一个节点推来的一块：边收边算编号，收完对得上才算数。本机已有完好的一份就不重写。
func (s *Store) Keep(ctx context.Context, spec Spec, r io.Reader) error {
	if !ValidID(spec.ID) || spec.Size < 0 || spec.Size > MaxSize {
		return errors.New("非法的数据块")
	}
	mu := s.lockFor(spec.ID)
	mu.Lock()
	ok := s.verify(s.Path(spec.ID), spec) == nil
	if ok {
		s.touch(spec.ID)
	}
	mu.Unlock()
	if ok {
		return nil
	}
	tmp, _, err := s.stash(ctx, r, spec.Size, spec.ID)
	if err != nil {
		return err
	}
	return s.adopt(tmp, spec)
}

// adopt 把一个已经校验过的临时文件变成本机的一块：本机已有完好的一份就丢掉临时文件；
// 否则改名进块目录，再把目录刷到盘上（不刷的话，断电后可能文件在、名字没了）。
func (s *Store) adopt(tmp string, spec Spec) error {
	mu := s.lockFor(spec.ID)
	mu.Lock()
	ok := s.verify(s.Path(spec.ID), spec) == nil
	if ok {
		s.touch(spec.ID)
	}
	mu.Unlock()
	if ok {
		_ = os.Remove(tmp)
		return nil
	}
	renamed, err := s.Replace(tmp, spec)
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if !renamed {
		return nil
	}
	return syncDir(filepath.Dir(s.Path(spec.ID)))
}

// flushEvery 是接收别的节点推来的块时，每收多少字节就在后台先刷一次盘。
const flushEvery = 4 << 20

// stash 把 r 写进一个临时文件，同时算出内容编号，交回来的是这个临时文件的路径和算出来的块。
// size >= 0 时必须不多不少正好 size 个字节；size < 0 表示长度还不知道（边收边推就是这种情况），收到头为止，
// 但不能超过一块的上限。id 不为空时还要和算出来的编号对得上。
// 有任何不对就删掉临时文件，返回带 ErrCorrupt 的错误。
func (s *Store) stash(ctx context.Context, r io.Reader, size int64, id string) (string, Spec, error) {
	path := filepath.Join(s.tmp, "recv-"+newName())
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", Spec{}, err
	}
	h := sha256.New()
	dst := io.MultiWriter(f, h)
	known := size >= 0
	if !known {
		// 比一块的上限多收一个字节：多出来的那一个就是「超了」的证据
		size = int64(MaxSize) + 1
	}
	left := size
	// 相当于 io.CopyN，只是一次只收 flushEvery 那么多：块大的时候，每收完一段就在后台先把这一段刷到盘上
	// （同时最多刷一次）。内核不会主动把刚写的数据往盘上送，不先刷的话，最后那一次 f.Sync() 要等整块都写完才返回，
	// 推数据的那个节点就得干等着。
	var flushing atomic.Bool
	for left > 0 && err == nil {
		n := min(left, int64(flushEvery))
		var k int64
		k, err = io.CopyN(dst, r, n)
		left -= k
		if left > 0 && err == nil && flushing.CompareAndSwap(false, true) {
			go func() {
				_ = f.Sync()
				flushing.Store(false)
			}()
		}
	}
	spec := Spec{Size: size - left}
	if err == io.EOF {
		if known {
			err = &corruptError{id, "收到的比登记的短"}
		} else {
			err = nil // 长度不知道，读到头就是收完了
		}
	}
	if err == nil && known {
		var probe [1]byte
		if m, _ := r.Read(probe[:]); m > 0 {
			err = &corruptError{id, "收到的比登记的长"}
		}
	}
	if err == nil && !known && spec.Size > MaxSize {
		err = &corruptError{id, "收到的比一块的上限长"}
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		spec.ID = hex.EncodeToString(h.Sum(nil))
		if id != "" && id != spec.ID {
			err = &corruptError{id, "内容编号对不上"}
		}
	}
	if err != nil {
		_ = os.Remove(path)
		return "", Spec{}, err
	}
	return path, spec, nil
}

// Disk 返回块目录所在磁盘的总容量与剩余空间。
func (s *Store) Disk() (total, free int64, err error) {
	return diskUsage(s.root)
}

// Entry 是巡检时看到的一个块文件。
type Entry struct {
	ID    string
	Size  int64
	Mtime time.Time
}

// List 列出磁盘上全部块文件，同时返回占用字节数。
func (s *Store) List() (map[string]Entry, int64, error) {
	ents := map[string]Entry{}
	var used int64
	shards, err := os.ReadDir(s.root)
	if err != nil {
		return nil, 0, err
	}
	for _, sh := range shards {
		if !sh.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(s.root, sh.Name()))
		if err != nil {
			return nil, 0, err
		}
		for _, f := range files {
			info, err := f.Info()
			if err != nil {
				continue
			}
			ents[f.Name()] = Entry{ID: f.Name(), Size: info.Size(), Mtime: info.ModTime()}
			used += info.Size()
		}
	}
	return ents, used, nil
}
