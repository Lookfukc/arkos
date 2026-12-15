package chunk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// SecretHeader 是节点之间互相认证用的请求头：值是集群密钥。
const SecretHeader = "X-Arkos-Secret"

// statusCorrupt 表示「这一份数据校验不过」。对端用它区分「这份副本坏了」和「网络不通」，前者才需要标成坏副本去修。
const statusCorrupt = http.StatusUnprocessableEntity

// StatusError 表示对端明确回了一个错误状态码。
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string { return fmt.Sprintf("节点返回 %d：%s", e.Code, e.Body) }

// Client 访问其它节点的内部端口：取块、推块、删块，以及集群内部的普通请求。
type Client struct {
	secret string
	hc     *http.Client // 普通请求：回应要在一分钟内开始
	hs     *http.Client // 推流（见 OpenStream）：整块送完、对端落盘之后才有回应，所以不设「等回应头」的超时
}

// NewClient 建一个客户端。secret 是集群密钥，每个请求都会带上。
func NewClient(secret string) *Client {
	return &Client{
		secret: secret,
		hc:     &http.Client{Transport: newTransport(60 * time.Second)},
		hs:     &http.Client{Transport: newTransport(0)},
	}
}

func newTransport(headerTimeout time.Duration) *http.Transport {
	return &http.Transport{
		// 不设整体超时：传一块数据可能要很久，超时由每次请求自己的 ctx 管
		Proxy: nil, // 不走环境变量里的代理，节点之间是内网直连
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		WriteBufferSize:       64 << 10,
	}
}

// CheckSecret 判断请求带的密钥对不对。比较的是两边的摘要，耗时不随密钥内容变化。
func CheckSecret(r *http.Request, secret string) bool {
	got := r.Header.Get(SecretHeader)
	if got == "" || secret == "" {
		return false
	}
	a := sha256.Sum256([]byte(got))
	b := sha256.Sum256([]byte(secret))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func (c *Client) newRequest(ctx context.Context, method, addr, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(SecretHeader, c.secret)
	return req, nil
}

// check 把非 2xx 的回应变成错误：读完正文并关掉。成功时什么都不做，正文留给调用方。
func check(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	se := &StatusError{Code: resp.StatusCode, Body: string(bytes.TrimSpace(body))}
	if resp.StatusCode == statusCorrupt {
		return fmt.Errorf("%w：%s", ErrCorrupt, se)
	}
	return se
}

func (c *Client) send(ctx context.Context, method, addr, path string, f *os.File, length int64) (*http.Response, error) {
	var body io.Reader
	if f != nil {
		body = f
	}
	req, err := c.newRequest(ctx, method, addr, path, body)
	if err != nil {
		return nil, err
	}
	if f != nil {
		req.ContentLength = length
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// 请求被取消或超时的话，回 ctx 的错误，调用方靠它区分「对端不行」和「调用方不要了」
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, err
	}
	return resp, nil
}

// Stream 是一条「边收边推」的数据流：数据还没收完、块编号还不知道的时候就开始往对端送。
// 写完之后用 Finish 报出这一块的编号和长度；对端拿它核对自己算的结果、落了盘，Finish 才返回。
// 中途不要了就 Abort，对端会把收了一半的临时文件删掉。
type Stream struct {
	buf    *streamBuf
	tr     http.Header
	done   chan error
	cancel context.CancelFunc // 作废这次请求用的：看门狗发现对端太久没动静就调它
	fin    sync.Once
	err    error
	last   atomic.Int64 // 最近一次有进展的时间（写进去一段数据，或者报出了编号开始等确认）
}

// 推流的尾部要报的两项：这一块的编号和长度。
const (
	ChunkIDHeader   = "X-Arkos-Chunk-Id"
	ChunkSizeHeader = "X-Arkos-Chunk-Size"
)

var errAborted = errors.New("这次推送已经放弃")

// OpenStream 开始向 addr 推一块还不知道编号的数据。
func (c *Client) OpenStream(ctx context.Context, addr string) *Stream {
	sctx, cancel := context.WithCancel(ctx)
	buf := newStreamBuf(sctx)
	st := &Stream{buf: buf, tr: http.Header{}, done: make(chan error, 1)}
	st.last.Store(time.Now().UnixNano())
	// 每条流自己带一个可以单独作废的 ctx：看门狗发现对端卡住了，只掐掉这一条，不动整次上传
	st.cancel = cancel
	req, err := c.newRequest(sctx, http.MethodPut, addr, "/v1/chunk/stream", buf)
	if err != nil {
		cancel()
		_ = buf.CloseWithError(err)
		st.done <- err
		return st
	}
	// 尾部要报的两项得先登记，对端才认；值等数据写完再填。
	req.Trailer = st.tr
	req.Trailer[ChunkIDHeader] = nil
	req.Trailer[ChunkSizeHeader] = nil
	req.Header.Set("Content-Type", "application/octet-stream")
	go func() {
		defer cancel()
		resp, err := c.hs.Do(req)
		if err == nil {
			err = check(resp)
			_ = resp.Body.Close()
		} else if cerr := sctx.Err(); cerr != nil && ctx.Err() == nil {
			// 这条流被单独作废（看门狗掐的），回一个看得出来的错误
			err = fmt.Errorf("%w：对端太久没有动静", errStalled)
		} else if cerr := ctx.Err(); cerr != nil {
			// 整次上传被取消或超时，回 ctx 的错误，调用方靠它区分「对端不行」和「调用方不要了」
			err = cerr
		}
		st.done <- err
	}()
	return st
}

// errStalled 表示对端太久没有动静，这次推送不再等它了。
var errStalled = errors.New("推送卡住了")

func (st *Stream) Write(p []byte) (int, error) {
	n, err := st.buf.Write(p)
	if err == nil {
		st.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// Finish 报出这一块的编号和长度，等对端确认。只管调一次，之后的调用返回同一个结果。
func (st *Stream) Finish(id string, size int64) error {
	st.fin.Do(func() {
		st.last.Store(time.Now().UnixNano()) // 从现在开始等的是对端的确认
		// 尾部头的值要等送数据的协程开始读正文了再填：它出发前会先把尾部头那张表从头核一遍，
		// 那之前就改表，就是两个协程同时动一张表。请求连正文都没开始读就失败了的话，直接用那个结果。
		select {
		case <-st.buf.started:
		case err := <-st.done:
			_ = st.buf.CloseWithError(err)
			st.err = err
			return
		}
		st.tr.Set(ChunkIDHeader, id)
		st.tr.Set(ChunkSizeHeader, strconv.FormatInt(size, 10))
		_ = st.buf.Close()
		st.err = <-st.done
	})
	return st.err
}

// Abort 放弃这条流，之后 Write 回错误。还在等确认的话照样等对端的回应——要连等都不等用 Cancel。
func (st *Stream) Abort() { _ = st.buf.CloseWithError(errAborted) }

// Cancel 作废这次推送：不再往对端送，也不再等它的回应。之后 Write、Finish 都回错误。
func (st *Stream) Cancel() {
	st.cancel()
	st.Abort()
}

// idle 返回对端有多久没有继续收数据了。
func (st *Stream) idle() time.Duration { return time.Since(time.Unix(0, st.last.Load())) }

// PutChunk 把 path 处的文件作为 spec 这一块推给 addr 那个节点。对端会校验编号，对不上回带 ErrCorrupt 的错误。
func (c *Client) PutChunk(ctx context.Context, addr string, spec Spec, path string) error {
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
		return &corruptError{spec.ID, "要推出去的文件长度不对"}
	}
	resp, err := c.send(ctx, http.MethodPut, addr, "/v1/chunk/"+spec.ID+"?size="+strconv.FormatInt(spec.Size, 10), f, spec.Size)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return check(resp)
}

// PutChunkReader 和 PutChunk 一样，只是数据从 r 读：把一块从一个节点搬到另一个节点、要经过本机中转时用。
func (c *Client) PutChunkReader(ctx context.Context, addr string, spec Spec, r io.Reader) error {
	req, err := c.newRequest(ctx, http.MethodPut, addr, "/v1/chunk/"+spec.ID+"?size="+strconv.FormatInt(spec.Size, 10), r)
	if err != nil {
		return err
	}
	req.ContentLength = spec.Size
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.hc.Do(req)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return err
	}
	defer resp.Body.Close()
	return check(resp)
}

// GetChunk 从 addr 那个节点取 spec 这一块，返回的正文要调用方关闭。
// 对端说它那份校验不过时回带 ErrCorrupt 的错误；对端没有这块文件回普通错误。
func (c *Client) GetChunk(ctx context.Context, addr string, spec Spec) (io.ReadCloser, error) {
	resp, err := c.send(ctx, http.MethodGet, addr, "/v1/chunk/"+spec.ID+"?size="+strconv.FormatInt(spec.Size, 10), nil, 0)
	if err != nil {
		return nil, err
	}
	if err := check(resp); err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// DeleteChunk 让 addr 那个节点删掉一块。那边本来就没有也算成功。
func (c *Client) DeleteChunk(ctx context.Context, addr, id string) error {
	resp, err := c.send(ctx, http.MethodDelete, addr, "/v1/chunk/"+id, nil, 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = check(resp)
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return nil
	}
	return err
}

// Call 向另一个节点发一个 JSON 请求，把回应解析进 out（out 为 nil 时不解析）。非 2xx 回 *StatusError。
func (c *Client) Call(ctx context.Context, method, addr, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := c.newRequest(ctx, method, addr, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return &StatusError{Code: resp.StatusCode, Body: string(bytes.TrimSpace(b))}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
