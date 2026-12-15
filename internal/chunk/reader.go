package chunk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
)

// Reader 按块清单读出一份内容。它实现了 io.ReadSeeker 和 io.Closer，可以直接交给 http.ServeContent。
//
// 每换到一块新的，先把整块读出来校验，通过了才交给调用方——所以读到的内容永远是对的。
// 本机那份坏了或者没了就换其它节点上有副本的；确认坏了的副本通过 onBad 通报出去。
type Reader struct {
	ctx    context.Context
	s      *Store
	specs  []Spec
	size   int64
	pos    int64
	idx    int    // 缓冲区对应 specs 的第几块；-1 表示手头没有缓冲区
	buf    []byte // 已经校验过的当前块
	err    error  // 最近一次读数据失败的原因，给 ReadErr 用
	lookup func(Spec) []Node
	onBad  func(chunkID, nodeID string)
}

// NewReader 按清单 specs 打开一份内容。lookup 用来查「某一块现在存在哪些节点上」，每换一块都会重新问一次。
// onBad 可以为空；给了的话，某一份副本确认坏了时调用 onBad(块编号, 节点名)。
func (s *Store) NewReader(ctx context.Context, specs []Spec, lookup func(Spec) []Node, onBad func(chunkID, nodeID string)) *Reader {
	r := &Reader{ctx: ctx, s: s, specs: specs, idx: -1, lookup: lookup, onBad: onBad}
	if len(specs) > 0 {
		r.size = specs[len(specs)-1].Offset + specs[len(specs)-1].Size
	}
	return r
}

// Read 实现 io.Reader。
func (r *Reader) Read(p []byte) (int, error) {
	if r.pos >= r.size {
		return 0, io.EOF
	}
	idx := r.indexAt(r.pos)
	if idx != r.idx {
		r.release()
		buf, err := r.s.fetch(r.ctx, r.specs[idx], r.lookup(r.specs[idx]), r.onBad)
		if err != nil {
			r.err = err
			return 0, err
		}
		r.buf, r.idx = buf, idx
	}
	// 缓冲区是一整块 MaxSize 大小，最后一块用不满，只拷这一块自己的那一截
	n := copy(p, r.buf[r.pos-r.specs[idx].Offset:r.specs[idx].Size])
	r.pos += int64(n)
	if r.pos >= r.size {
		// 读到了末尾，缓冲区提前还回去（调用方再从头读的话会重新加载）
		r.release()
		return n, io.EOF
	}
	return n, nil
}

// ReadErr 返回最近一次读数据失败的原因，没失败过返回 nil。
// 响应头发出去之后读失败，http.ServeContent 只能掐断连接、不记日志；调用方靠它把这个原因记下来。
func (r *Reader) ReadErr() error { return r.err }

// indexAt 返回位置 pos 落在哪一块里。
func (r *Reader) indexAt(pos int64) int {
	return sort.Search(len(r.specs), func(i int) bool { return r.specs[i].Offset > pos }) - 1
}

// Seek 实现 io.Seeker。可以定位到末尾之后，读到那里时按 io.Reader 的约定回 EOF。
func (r *Reader) Seek(off int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = off
	case io.SeekCurrent:
		abs = r.pos + off
	case io.SeekEnd:
		abs = r.size + off
	default:
		return 0, errors.New("非法的定位方式")
	}
	if abs < 0 {
		return 0, errors.New("定位到了内容开头之前")
	}
	r.pos = abs
	// 手头的缓冲区还覆盖新位置就留着，否则还回去
	if r.idx >= 0 && (r.idx != r.indexAt(abs) || abs >= r.size) {
		r.release()
	}
	return abs, nil
}

// Close 实现 io.Closer：归还缓冲区。
func (r *Reader) Close() error {
	r.release()
	return nil
}

func (r *Reader) release() {
	if r.buf != nil {
		Put(r.buf)
		r.buf = nil
	}
	r.idx = -1
}

// fetch 读出 spec 这一块并校验。先读本机，再按 nodes 的顺序试其它节点。
//
// 本机那份在名册上却读不了（没了、坏了）一律通报；远端只有「对端明确说校验不过」或「收到的内容校验不过」才通报，
// 网络不通、请求被取消这类不算。所有副本都不行时回带 ErrGone 的错误。
func (s *Store) fetch(ctx context.Context, spec Spec, nodes []Node, onBad func(chunkID, nodeID string)) ([]byte, error) {
	if spec.Size < 0 || spec.Size > MaxSize {
		return nil, &corruptError{spec.ID, "登记的长度不合法"}
	}
	var last error
	tried := 0
	// 名册上记着本机有这份、却读不出来或校验不过，才通报。名册上没有本机时本机没有这个文件是正常的。
	holds := slices.ContainsFunc(nodes, func(n Node) bool { return n.ID == s.self })
	if buf, err := s.readLocal(spec); err == nil {
		return buf, nil
	} else {
		last = err
		if holds {
			report(onBad, spec.ID, s.self)
		}
	}
	for _, n := range nodes {
		if n.ID == s.self || n.Addr == "" {
			continue
		}
		tried++
		body, err := s.client.GetChunk(ctx, n.Addr, spec)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, ErrCorrupt) {
				report(onBad, spec.ID, n.ID)
			}
			last = err
			continue
		}
		buf, err := readVerified(body, spec)
		_ = body.Close()
		if err == nil {
			return buf, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// 内容已经完整收到却对不上编号：对端那份是坏的
		if errors.Is(err, ErrCorrupt) {
			report(onBad, spec.ID, n.ID)
		}
		last = err
	}
	// 名册里一个别的副本都没登记，和「登记了、挨个去读都没读出来」是两种毛病，分开说，排查时一眼能看出来。
	detail := "本机没有，名册里也没有登记别的副本"
	if tried > 0 {
		detail = fmt.Sprintf("本机和另外 %d 个节点都读不出来，最后一次：%v", tried, last)
	}
	return nil, fmt.Errorf("%w：%s（%s）", ErrGone, spec.ID, detail)
}

// readVerified 把 body 读完成一块，核对长度和内容编号。成功时返回借来的缓冲区，失败时缓冲区已经还回去。
// 正文比登记的短算传输问题（不带 ErrCorrupt）；长或者内容对不上算副本坏了（带 ErrCorrupt）。
func readVerified(body io.Reader, spec Spec) ([]byte, error) {
	buf := get(int(spec.Size))
	if _, err := io.ReadFull(body, buf[:spec.Size]); err != nil {
		Put(buf)
		if err == io.ErrUnexpectedEOF || err == io.EOF {
			return nil, fmt.Errorf("%s：对端送来的数据比登记的短", spec.ID)
		}
		return nil, err
	}
	var probe [1]byte
	if n, _ := body.Read(probe[:]); n > 0 {
		Put(buf)
		return nil, &corruptError{spec.ID, "对端送来的数据比登记的长"}
	}
	if Sum(buf[:spec.Size]) != spec.ID {
		Put(buf)
		return nil, &corruptError{spec.ID, "内容编号对不上"}
	}
	return buf, nil
}

func report(onBad func(chunkID, nodeID string), chunkID, nodeID string) {
	if onBad != nil {
		onBad(chunkID, nodeID)
	}
}
