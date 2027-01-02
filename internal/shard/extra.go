package shard

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/hashicorp/raft"

	"github.com/Lookfukc/arkos/internal/model"
)

// AfterCommitter 是状态机可以实现的一个扩展：一条命令提交成功之后（引擎已经记下应用位置）再调一次，
// 仍在应用线程上、按日志顺序调。
//
// 它是给「日志里有、本机还要再做一步」的事用的，典型的就是分裂：命令把分区缩小之后，本机还得给新的那半个
// 建一个组。这一步做不成不能让日志重放，所以这里只做「总可以重来」的事：出错了记下来，巡检会补上。
type AfterCommitter interface {
	AfterCommit(index uint64, i int, cmd model.Command)
}

// Bootstrap 给一个还没有任何状态的分区建群，成员名单由调用方给。
//
// 只能由其中一个副本来调（通常是名单里排最前的那个），别的副本只要把组打开等着：主节点一起来就会找它们同步日志。
// 这个分区已经有状态了就什么都不做。
func (m *Manager) Bootstrap(id uint64, servers []Peer) error {
	g := m.Group(id)
	if g == nil {
		return fmt.Errorf("分区 %d: %w", id, ErrNotReady)
	}
	has, err := raft.HasExistingState(g.rs, g.rs, g.snaps)
	if err != nil {
		return fmt.Errorf("读取分区 %d 的 Raft 状态失败: %w", id, err)
	}
	if has {
		return nil
	}
	rs := make([]raft.Server, 0, len(servers))
	for _, p := range servers {
		s := raft.Server{ID: raft.ServerID(p.ID), Address: raft.ServerAddress(p.Addr), Suffrage: raft.Voter}
		if !p.Voter {
			s.Suffrage = raft.Nonvoter
		}
		rs = append(rs, s)
	}
	// 用 Raft 实例上的方法来建群（原因见 Start）。
	if ferr := g.r.BootstrapCluster(raft.Configuration{Servers: rs}); ferr.Error() != nil && !errors.Is(ferr.Error(), raft.ErrCantBootstrap) {
		return fmt.Errorf("初始化分区 %d 失败: %w", id, ferr.Error())
	}
	return nil
}

// Sign 给一个发往别的节点（或本机内部端口）的请求带上内部鉴权。
func (m *Manager) Sign(req *http.Request) { req.Header.Set("Authorization", "Bearer "+m.token) }

// PeerClient 给出和别的节点通信用的 HTTP 客户端：走内部端口的 TLS，不走系统代理、没有总超时。
// 卷的大块读写要用它：m.client 带 15 秒总超时，是给元数据的小请求用的。
func (m *Manager) PeerClient() *http.Client { return m.peer }

// TLSClientConfig 给出往别的节点的内部端口拨号时用的 TLS 配置（地址一律写 https://host:port）。
func (m *Manager) TLSClientConfig() *tls.Config { return m.mux.cli }

// Request 往一个节点的内部端口发一次请求，把响应整个读回来。不是 200 时把对方给的原因放进错误里。
func (m *Manager) Request(ctx context.Context, addr, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "https://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	m.Sign(req)
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, remoteError(resp.StatusCode, data)
	}
	return data, nil
}

// Open 往一个节点的内部端口发一次请求，响应体由调用方自己读、自己关。
// 上传数据时请求体可以是一个流（边收边转发），所以不用带缓冲的客户端，也没有总超时。
func (m *Manager) Open(ctx context.Context, addr, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+addr+path, body)
	if err != nil {
		return nil, err
	}
	m.Sign(req)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := m.peer.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return nil, remoteError(resp.StatusCode, data)
	}
	return resp, nil
}

// StatusError 是对方节点回的不是 200 时得到的错误：带上状态码和对方给的原因，调用方可以按状态码分别处理。
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("对方返回 %d: %s", e.Status, e.Body)
}

func remoteError(status int, data []byte) error {
	var e errBody
	if err := json.Unmarshal(data, &e); err == nil && e.Error != "" {
		return &StatusError{Status: status, Body: e.Error}
	}
	if len(data) > 200 {
		data = data[:200]
	}
	return &StatusError{Status: status, Body: string(data)}
}

// Candidates 列出一个分区现在的副本所在的节点（编号），按顺序排好。
func (m *Manager) Candidates(ctx context.Context, id uint64) []string { return m.candidates(ctx, id) }

// CandidatesOf 同 Candidates，只是读之前先等本机的根分区追上主节点，拿到的名单是新的。
func (m *Manager) CandidatesOf(ctx context.Context, id uint64) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ctx = m.Barrier(ctx, Root)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.candidates(ctx, id), nil
}

// Scan 按键的顺序扫一个分区里 [lo, hi) 这一段，每条调一次 fn；fn 返回 false 就停。
// limit 是最多取多少条（不超过它），0 表示不限。
// 本机是这个分区的副本就直接扫本机（先追上主节点）；不是就转给一个副本去扫，结果一条一条传回来。
func (m *Manager) Scan(ctx context.Context, id uint64, lo, hi []byte, limit int, fn Visit) error {
	if limit <= 0 {
		limit = 1 << 30
	}
	if g := m.Group(id); g != nil {
		return m.Read(ctx, id, func(r *Reader) error {
			n := 0
			err := r.Scan(lo, hi, func(key []byte, val func() []byte) (bool, error) {
				n++
				if n > limit {
					return false, nil
				}
				return fn(key, val)
			})
			return err
		})
	}
	addrs := m.candidates(ctx, id)
	if len(addrs) == 0 {
		return fmt.Errorf("分区 %d 现在没有可用的副本: %w", id, model.ErrUnavailable)
	}
	body, _ := json.Marshal(struct {
		Lo, Hi []byte
		Limit  int
	}{Lo: lo, Hi: hi, Limit: limit})
	var last error
	for _, addr := range addrs {
		resp, err := m.Open(ctx, addr, fmt.Sprintf("/v1/shard/%d/scan", id), bytes.NewReader(body), "application/json")
		if err != nil {
			last = err
			continue
		}
		err = readKVStream(resp.Body, fn)
		resp.Body.Close()
		if err == nil || errors.Is(err, errScanStop) {
			return nil
		}
		last = err
	}
	return last
}

// 远程扫描的结果是一条一条排下来的流：每条是「键长、键、值长、值」，最后一条键长为 0。
func writeKV(w io.Writer, key, val []byte) error {
	var buf [10]byte
	n := binary.PutUvarint(buf[:], uint64(len(key)))
	if _, err := w.Write(buf[:n]); err != nil {
		return err
	}
	if _, err := w.Write(key); err != nil {
		return err
	}
	n = binary.PutUvarint(buf[:], uint64(len(val)))
	if _, err := w.Write(buf[:n]); err != nil {
		return err
	}
	_, err := w.Write(val)
	return err
}

var errScanStop = errors.New("scan stopped by caller")

func readKVStream(r io.Reader, fn Visit) error {
	br := newByteReader(r)
	for {
		n, err := binary.ReadUvarint(br)
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		key := make([]byte, n)
		if _, err := io.ReadFull(br, key); err != nil {
			return err
		}
		n, err = binary.ReadUvarint(br)
		if err != nil {
			return err
		}
		val := make([]byte, n)
		if _, err := io.ReadFull(br, val); err != nil {
			return err
		}
		more, err := fn(key, func() []byte { return val })
		if err != nil {
			return err
		}
		if !more {
			return errScanStop
		}
	}
}

type byteReader struct {
	r   io.Reader
	b   []byte
	buf [4096]byte
}

func newByteReader(r io.Reader) *byteReader { return &byteReader{r: r} }

func (b *byteReader) Read(p []byte) (int, error) {
	if len(b.b) == 0 {
		if len(p) >= 4096 {
			return b.r.Read(p)
		}
		n, err := b.r.Read(b.buf[:])
		if err != nil {
			return 0, err
		}
		b.b = b.buf[:n]
	}
	n := copy(p, b.b)
	b.b = b.b[n:]
	return n, nil
}

func (b *byteReader) ReadByte() (byte, error) {
	var one [1]byte
	for {
		n, err := b.Read(one[:])
		if n == 1 {
			return one[0], nil
		}
		if err != nil {
			return 0, err
		}
	}
}

func (m *Manager) handleScan(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeJSON(w, http.StatusBadRequest, errBody{Error: "bad shard id"})
		return
	}
	var in struct {
		Lo, Hi []byte
		Limit  int
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody{Error: err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	err := m.Read(r.Context(), id, func(rd *Reader) error {
		n := 0
		return rd.Scan(in.Lo, in.Hi, func(key []byte, val func() []byte) (bool, error) {
			if n >= in.Limit {
				return false, nil
			}
			n++
			return true, writeKV(w, key, val())
		})
	})
	if err != nil {
		// 头已经发出去了，只能把连接弄断，让读的人知道这份结果不完整。
		m.log.Warn("扫描没有做完", "shard", id, "err", err)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic(http.ErrAbortHandler)
	}
	_ = writeKV(w, nil, nil)
}
