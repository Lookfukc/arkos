package chunk

import (
	"context"
	"crypto/md5" //nolint:gosec // MD5 是 S3 协议规定的完整性校验，不用于安全用途
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
)

// ErrIncompleteBody 表示上传的数据比声明的短或长，这份内容不完整。
var ErrIncompleteBody = errors.New("上传的数据不完整")

// Result 是 Writer 收完一个对象后的产出。
type Result struct {
	Specs  []Spec   // 块清单
	Paths  []string // 每块在本机的临时文件，顺序与 Specs 一致
	Size   int64    // 对象的总长度
	MD5    []byte   // 整个对象的 MD5（原始 16 字节），S3 用它当 ETag
	SHA256 string   // 整个对象的 SHA-256（十六进制）；没要求算时为空
}

// ContentID 返回这份数据的内容编号。
func (r Result) ContentID() string { return ContentID(r.Specs) }

// Writer 一边收字节流一边切块：每收满一块就落成一个临时文件并算出这一块的编号，
// 同时对整个对象算 MD5（以及可选的 SHA-256）。收完之后用 Finish 取结果。
type Writer struct {
	s      *Store
	md5    hash.Hash
	sha    hash.Hash
	specs  []Spec
	paths  []string
	size   int64
	cur    *os.File
	curSum hash.Hash
	sink   io.Writer
	curLen int64
	done   bool
}

// NewWriter 开一个写入器。withSHA 为 true 时同时算整个对象的 SHA-256（请求头里带了 x-amz-content-sha256 才需要）。
func (s *Store) NewWriter(withSHA bool) *Writer {
	w := &Writer{s: s, md5: md5.New()}
	if withSHA {
		w.sha = sha256.New()
	}
	return w
}

// Stream 把 r 整个读完并切块。size 是声明的长度，负数表示不知道；声明了就必须不多不少，否则回 ErrIncompleteBody。
// 出错时 Writer 会自己清掉已经写的临时文件。
func (w *Writer) Stream(ctx context.Context, r io.Reader, size int64) (err error) {
	defer func() {
		if err != nil {
			w.Abort()
		}
	}()
	src := ctxReader{ctx: ctx, r: r}
	if size < 0 {
		if _, err = io.Copy(w, src); err != nil {
			return incomplete(err)
		}
		return nil
	}
	if _, err = io.CopyN(w, src, size); err != nil {
		return incomplete(err)
	}
	// 声明的长度收满了，再读到字节说明对方多送了。这一下读不到字节也可能是请求体在收尾时报错
	// （aws-chunked 的尾部签名没带或对不上，就是在最后一片数据之后才发现的），要原样交出去。
	var probe [1]byte
	if n, perr := r.Read(probe[:]); n > 0 {
		return ErrIncompleteBody
	} else if perr != nil && !errors.Is(perr, io.EOF) {
		return perr
	}
	return nil
}

// ctxReader 每次 Read 之前先看请求是不是已经取消或超时。
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// CallerError 由「已经定好该怎么回给客户端」的错误实现：请求体那一层核验签名、解析分片格式时报的错就是这种。
// Stream 读到这类错误时原样返回，不改写成「数据不完整」。
type CallerError interface{ CallerError() }

// incomplete 把读数据时的错误归类：请求被取消或超时就原样返回（调用方要按这个判断）；
// 请求体自己报的、已经定好该怎么回的错误也原样返回；其余（连接断了之类）一律算数据不完整。
func incomplete(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ce CallerError
	if errors.As(err, &ce) {
		return err
	}
	return ErrIncompleteBody
}

// Write 实现 io.Writer：p 要么全部收下，要么出错。出错之后 Writer 不能再用。
func (w *Writer) Write(p []byte) (int, error) {
	if w.done {
		return 0, errors.New("写入器已经结束")
	}
	total := len(p)
	_, _ = w.md5.Write(p)
	if w.sha != nil {
		_, _ = w.sha.Write(p)
	}
	for len(p) > 0 {
		if w.cur == nil {
			if err := w.openPart(); err != nil {
				return 0, err
			}
		}
		n := len(p)
		if room := int64(MaxSize) - w.curLen; int64(n) > room {
			n = int(room)
		}
		if _, err := w.sink.Write(p[:n]); err != nil {
			return 0, err
		}
		w.curLen += int64(n)
		w.size += int64(n)
		p = p[n:]
		if w.curLen == MaxSize {
			if err := w.seal(); err != nil {
				return 0, err
			}
		}
	}
	return total, nil
}

// openPart 开一个新的临时文件准备收下一块。
func (w *Writer) openPart() error {
	path := filepath.Join(w.s.tmp, "part-"+newName())
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	w.cur = f
	w.curSum = sha256.New()
	w.sink = io.MultiWriter(f, w.curSum)
	w.paths = append(w.paths, path)
	return nil
}

// seal 把写满（或写完）的当前这一块封口：落盘、算出编号、记进清单。
func (w *Writer) seal() error {
	id := hex.EncodeToString(w.curSum.Sum(nil))
	err := w.cur.Sync()
	if cerr := w.cur.Close(); err == nil {
		err = cerr
	}
	w.cur = nil
	if err != nil {
		return err
	}
	w.specs = append(w.specs, Spec{ID: id, Offset: w.size - w.curLen, Size: w.curLen})
	w.curLen = 0
	return nil
}

// Finish 结束写入并交出结果。之后临时文件归调用方处置：Place 会把它们搬进块目录，不要了就 Abort。
func (w *Writer) Finish() (Result, error) {
	if w.done {
		return Result{}, errors.New("写入器已经结束")
	}
	if w.cur != nil && w.curLen > 0 {
		if err := w.seal(); err != nil {
			w.Abort()
			return Result{}, err
		}
	}
	if w.cur != nil {
		// 开了文件但一个字节都没写（只在空内容的边界情况下出现）
		path := w.paths[len(w.paths)-1]
		_ = w.cur.Close()
		_ = os.Remove(path)
		w.paths = w.paths[:len(w.paths)-1]
		w.cur = nil
	}
	w.done = true
	res := Result{Specs: w.specs, Paths: w.paths, Size: w.size, MD5: w.md5.Sum(nil)}
	if w.sha != nil {
		res.SHA256 = hex.EncodeToString(w.sha.Sum(nil))
	}
	return res, nil
}

// Abort 放弃这次写入：关掉文件、删掉已经写的临时文件。Finish 或 Stream 出错之后它会自动调用。
func (w *Writer) Abort() {
	w.done = true
	if w.cur != nil {
		_ = w.cur.Close()
		w.cur = nil
	}
	for _, p := range w.paths {
		_ = os.Remove(p)
	}
	w.paths, w.specs = nil, nil
}

// Place 把刚写好的一份数据存到 nodes 里排在前面的节点上，直到存够 want 份（至少 1 份）。
// 本机排在最前面时优先写本机（临时文件直接改名进块目录，不占第二份空间）；
// 某个节点写失败就换下一个。存活节点不够 want 个时，写出几份算几份，一份都没写出来才报错。
// 返回真正存下了这份数据的节点名；临时文件要么已被搬走，要么已被删除。
func (s *Store) Place(ctx context.Context, res Result, nodes []Node, want int) ([]string, error) {
	defer func() {
		for _, p := range res.Paths {
			_ = os.Remove(p)
		}
	}()
	if len(res.Specs) == 0 {
		return nil, nil
	}
	if want < 1 {
		want = 1
	}
	placed := make([]string, 0, want)
	moved := make([]bool, len(res.Specs)) // 第 i 块是否已经进了本机块目录
	var lastErr error
	for _, n := range nodes {
		if len(placed) >= want {
			break
		}
		if n.ID != s.self && n.Addr == "" {
			continue
		}
		ok := true
		for i, spec := range res.Specs {
			var err error
			if n.ID == s.self {
				err = s.Replace(res.Paths[i], spec)
				moved[i] = err == nil
			} else {
				err = s.client.PutChunk(ctx, n.Addr, spec, s.source(res, i, moved[i]))
			}
			if err != nil {
				ok = false
				lastErr = err
				s.log.Warn("写数据块失败", "node", n.ID, "chunk", spec.ID, "err", err)
				break
			}
		}
		if ok {
			placed = append(placed, n.ID)
		}
	}
	if len(placed) == 0 {
		if lastErr == nil {
			lastErr = errors.New("没有可用的节点")
		}
		if ctx.Err() != nil {
			lastErr = ctx.Err()
		}
		return nil, fmt.Errorf("数据块写入失败: %w", lastErr)
	}
	return placed, nil
}

// source 返回推给别的节点时第 i 块的读出位置：本机已经存下了就读块目录里的正式文件，否则读临时文件。
func (s *Store) source(res Result, i int, moved bool) string {
	if moved {
		return s.Path(res.Specs[i].ID)
	}
	return res.Paths[i]
}
