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
	hc     *http.Client
}

// NewClient 建一个客户端。secret 是集群密钥，每个请求都会带上。
func NewClient(secret string) *Client {
	return &Client{secret: secret, hc: &http.Client{
		// 不设整体超时：传一块数据可能要很久，超时由每次请求自己的 ctx 管
		Transport: &http.Transport{
			Proxy: nil, // 不走环境变量里的代理，节点之间是内网直连
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		},
	}}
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
