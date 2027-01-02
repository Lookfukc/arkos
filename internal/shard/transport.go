package shard

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"github.com/Lookfukc/arkos/internal/model"
)

// ---- 一个端口，两种流量 ----
//
// 内部端口上同时跑 Raft（RPC）和 HTTP。整条连接先是 TLS（见 tls.go），握手通过之后才看内容：
// Raft 连接的头 16 个字节是固定的标记，后面跟 8 个字节的分区编号；HTTP 请求的头一个词是方法名。据此分流。
// 认不认人是 TLS 握手决定的，这个标记只用来分流。

const magicLen = 16

type muxStream struct {
	ln    net.Listener
	magic []byte
	httpC chan net.Conn
	done  chan struct{}
	once  sync.Once
	// srv 是收连接用的 TLS 配置，cli 是往别的节点拨号用的。
	srv, cli *tls.Config

	// unknown：来了一个本机没有入口的分区的 Raft 连接时调一下（上层据此赶紧去看名单）。可以为空。
	unknown func()

	// taps 是每个分区在这个端口上的入口。队列和「入口已撤销」都在锁里改，交接不会丢连接。
	mu   sync.Mutex
	taps map[uint64]*raftTap
}

// tapWait 是「来了一个本机还没有入口的分区的连接」时最多等多久。
// 新建分区的时候排头的副本先建群、马上开始选举，别的副本要等登记分区的命令应用下来才打开组；
// 这几毫秒到几百毫秒里不能把连接直接掐掉，不然第一次选举白费一轮。
const tapWait = 5 * time.Second

// raftTap 是一个分区的 Raft 入口：连进来的连接排在 q 里，每排进一个往 wake 里放一个信号。
type raftTap struct {
	q      []net.Conn
	wake   chan struct{}
	closed bool
}

func newMuxStream(ln net.Listener, token string) (*muxStream, error) {
	sum := sha256.Sum256([]byte("arkos-raft:" + token))
	srv, err := peerTLS(token, true)
	if err != nil {
		return nil, err
	}
	cli, err := peerTLS(token, false)
	if err != nil {
		return nil, err
	}
	return &muxStream{
		ln: ln, magic: sum[:magicLen], srv: srv, cli: cli,
		httpC: make(chan net.Conn), done: make(chan struct{}),
		taps: make(map[uint64]*raftTap),
	}, nil
}

func (s *muxStream) start() {
	go func() {
		for {
			c, err := s.ln.Accept()
			if err != nil {
				s.Close()
				return
			}
			// 每个连接单独握手、单独等它的头几个字节，一个不发包的连接不会卡住后面的
			go s.route(tls.Server(c, s.srv))
		}
	}()
}

func (s *muxStream) route(c net.Conn) {
	head := make([]byte, magicLen)
	_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
	if _, err := io.ReadFull(c, head); err != nil {
		_ = c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	if subtle.ConstantTimeCompare(head, s.magic) == 1 {
		// 口令是我们自己加的握手前缀，校验完直接吃掉；接着读分区编号，把后面的 Raft 流交给那个分区
		var idb [8]byte
		if _, err := io.ReadFull(c, idb[:]); err != nil {
			_ = c.Close()
			return
		}
		s.push(binary.BigEndian.Uint64(idb[:]), c)
		return
	}
	// HTTP 请求行的前 16 个字节要还给 http.Server
	if looksLikeHTTP(head) {
		pc := &prefixConn{Conn: c, r: io.MultiReader(bytes.NewReader(head), c)}
		s.deliver(s.httpC, pc)
		return
	}
	_ = c.Close()
}

func (s *muxStream) deliver(ch chan net.Conn, c net.Conn) {
	select {
	case ch <- c:
	case <-s.done:
		_ = c.Close()
	}
}

// tap 登记一个分区的入口（已经登记过就取回原来的）。
func (s *muxStream) tap(id uint64) *raftTap {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.taps[id]
	if t == nil {
		t = &raftTap{wake: make(chan struct{}, 1)}
		s.taps[id] = t
	}
	return t
}

// untap 撤销一个分区的入口，把还没被接走的连接关掉。
func (s *muxStream) untap(id uint64) {
	s.mu.Lock()
	t := s.taps[id]
	delete(s.taps, id)
	var pending []net.Conn
	if t != nil {
		t.closed = true
		pending, t.q = t.q, nil
	}
	s.mu.Unlock()
	for _, c := range pending {
		_ = c.Close()
	}
}

// push 把一条 Raft 连接交给某个分区。这个分区在本机还没有入口（不是它的副本，或者还没起来），
// 先等一会儿：刚建的分区多半下一刻就开了。等不到才关掉连接。
func (s *muxStream) push(id uint64, c net.Conn) {
	if s.unknown != nil {
		s.unknown()
	}
	deadline := time.Now().Add(tapWait)
	for {
		s.mu.Lock()
		t := s.taps[id]
		if t != nil && !t.closed {
			t.q = append(t.q, c)
			s.mu.Unlock()
			select {
			case t.wake <- struct{}{}:
			default:
			}
			return
		}
		s.mu.Unlock()
		if !time.Now().Before(deadline) {
			_ = c.Close()
			return
		}
		select {
		case <-s.done:
			_ = c.Close()
			return
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// accept 取走交给某个分区的下一条连接。入口撤销了或者整个端口关了，返回「连接已关闭」。
func (s *muxStream) accept(id uint64) (net.Conn, error) {
	for {
		s.mu.Lock()
		t := s.taps[id]
		if t == nil || t.closed {
			s.mu.Unlock()
			return nil, net.ErrClosed
		}
		if len(t.q) > 0 {
			c := t.q[0]
			t.q = t.q[1:]
			s.mu.Unlock()
			return c, nil
		}
		s.mu.Unlock()
		select {
		case <-t.wake:
		case <-s.done:
			return nil, net.ErrClosed
		}
	}
}

var httpMethods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPost: true, http.MethodPut: true,
	http.MethodDelete: true, http.MethodOptions: true, http.MethodPatch: true,
}

// looksLikeHTTP 判断开头 16 个字节像不像一个 HTTP 请求行（METHOD 空格 路径）。
func looksLikeHTTP(head []byte) bool {
	sp := bytes.IndexByte(head, ' ')
	if sp <= 0 {
		return false
	}
	return httpMethods[string(head[:sp])]
}

func (s *muxStream) Close() error {
	s.once.Do(func() { close(s.done) })
	return s.ln.Close()
}

func (s *muxStream) Addr() net.Addr { return s.ln.Addr() }

// ---- 每个分区一个流端 ----

// groupStream 是一个分区的 Raft 流端。它不占端口：收连接走 Manager 的分流器，发连接时在握手前缀里带上分区编号。
// 一个端口上跑所有分区的 Raft，节点之间不用为每个分区各开一个端口。
type groupStream struct {
	m  *Manager
	id uint64
}

func (s *groupStream) Accept() (net.Conn, error) { return s.m.mux.accept(s.id) }

func (s *groupStream) Close() error {
	s.m.mux.untap(s.id)
	return nil
}

func (s *groupStream) Addr() net.Addr { return s.m.mux.Addr() }

// Dial 连上之后先做 TLS 握手（限时和拨号共用 timeout），再发标记和分区编号，交给 Raft 用。
func (s *groupStream) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	raw, err := net.DialTimeout("tcp", string(address), timeout)
	if err != nil {
		return nil, err
	}
	c := tls.Client(raw, s.m.mux.cli)
	_ = c.SetDeadline(time.Now().Add(timeout))
	hdr := make([]byte, 0, magicLen+8)
	hdr = append(hdr, s.m.mux.magic...)
	hdr = model.PutId(hdr, s.id)
	if _, err := c.Write(hdr); err != nil {
		_ = c.Close()
		return nil, err
	}
	_ = c.SetDeadline(time.Time{})
	return c, nil
}

// prefixConn 把已经读出来的字节拼回到连接的前面。
type prefixConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// chanListener 把分流出来的 HTTP 连接交给 http.Server。
type chanListener struct {
	c    <-chan net.Conn
	done <-chan struct{}
	addr net.Addr
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.c:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error   { return nil }
func (l *chanListener) Addr() net.Addr { return l.addr }
