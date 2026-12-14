package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
)

// ErrUnavailable 表示集群此刻没有主节点（正在选举，或者本机处在少数派那一侧）：
// 写请求等了一会儿还是等不到主节点时返回它，S3 层翻译成 503。
var ErrUnavailable = s3Error(http.StatusServiceUnavailable, "ServiceUnavailable", "The cluster has no leader right now; retry shortly")

const (
	opTouch        = "touch" // 攒批的「密钥最近使用时间 + 流量统计」
	applyTimeout   = 10 * time.Second
	waitLeader     = 10 * time.Second
	maxCommandSize = 8 << 20
)

// command 是写进 Raft 日志的一条命令。At 取主节点提议时的时间，状态机里的「现在」一律用它，
// 这样同一份日志在每个节点上算出来的结果都一样。
type command struct {
	Op   string          `json:"op"`
	At   time.Time       `json:"at"`
	Args json.RawMessage `json:"args"`
}

// applyResult 是一条命令应用之后的结果：回填过的参数、返回值、被释放的块，以及业务错误。
type applyResult struct {
	Args  json.RawMessage `json:"args,omitempty"`
	Ret   json.RawMessage `json:"ret,omitempty"`
	Freed []FreedChunk    `json:"freed,omitempty"`
	Err   *wireErr        `json:"err,omitempty"`
}

// Peer 是首次启动时的一个初始成员。
type Peer struct{ ID, Addr string }

type raftOptions struct {
	id     string // 本机节点名
	listen string // 内部端口的监听地址
	inner  string // 内部端口的拨号地址（自己转给自己时用）；空则取 127.0.0.1 加监听到的端口
	advert string // 告诉其它节点的内部地址 host:port；空则自动探测本机 IP
	token  string // 内部接口的口令
	root   string // 数据目录
	peers  []Peer
	join   string
	log    *slog.Logger
	halt   func(error)
	// routes 在内部端口开始服务之前调用，用来往上面挂引擎自己的接口（块传输、加入集群）。
	routes func(*raftGroup)
}

// raftGroup 是元数据集群在一台机器上的那一半：Raft、状态机、快照、内部端口上的消息接口。
// 对外主要是三件事：apply（提交一条写命令）、Barrier（读到最新）、ServerAddr（按名册解析节点地址）。
type raftGroup struct {
	id        string
	inner     string
	advert    string
	token     string
	root      string
	join      string
	log       *slog.Logger
	halt      func(error)
	bootstrap string            // 还不知道主节点是谁时，先从这里进集群（加入地址或第一个初始成员）
	peerAddrs map[string]string // 初始成员的地址表：建群选主之前名册还是空的，靠它兜底拨号

	sm *sqliteMeta                // 状态机：只给 Raft 的应用线程写
	ro atomic.Pointer[sqliteMeta] // 只读连接：给所有查询用；从快照恢复时会整个换掉，所以用原子指针
	rs *raftStore
	r  *raft.Raft

	metaPath string // 元数据库文件；从快照恢复时要换掉它

	mux    *muxStream
	trans  raft.Transport
	http   *http.Server
	router *http.ServeMux
	client *http.Client

	applied atomic.Uint64 // 本机已经应用到的日志位置
	fresh   atomic.Bool   // 空白节点：还没有任何集群状态，等着加入别人的集群

	// onFree 在一条命令提交之后被调用，参数是这条命令释放掉的块。每个副本应用同一条日志时都会拿到
	// 同一份清单，各自删掉自己磁盘上的那一份。它在应用线程里跑，不能阻塞。
	onFree func([]FreedChunk)
}

func newRaftGroup(o raftOptions) (*raftGroup, error) {
	if o.halt == nil {
		o.halt = func(err error) {
			o.log.Error("元数据状态机无法继续，进程退出", "err", err)
			panic(err)
		}
	}
	g := &raftGroup{
		id: o.id, inner: o.inner, advert: o.advert, token: o.token, root: o.root, join: o.join, log: o.log, halt: o.halt,
		router: http.NewServeMux(),
		client: &http.Client{
			Timeout: 15 * time.Second,
			// 节点之间的流量不走系统代理
			Transport: &http.Transport{Proxy: nil, MaxIdleConns: 32, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 15 * time.Second},
		},
		bootstrap: o.join,
		peerAddrs: make(map[string]string, len(o.peers)),
	}
	for _, p := range o.peers {
		g.peerAddrs[p.ID] = p.Addr
	}
	if g.bootstrap == "" && len(o.peers) > 0 {
		g.bootstrap = o.peers[0].Addr
	}
	raftDir := filepath.Join(o.root, "raft")
	g.metaPath = filepath.Join(o.root, "meta.db")
	for _, d := range []string{raftDir, filepath.Join(raftDir, "snapshots"), filepath.Join(o.root, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}

	var err error
	defer func() {
		if err != nil {
			_ = g.Close()
		}
	}()
	if g.sm, err = openMeta(g.metaPath, false); err != nil {
		return nil, err
	}
	roMeta, err2 := openMeta(g.metaPath, true)
	if err2 != nil {
		err = err2
		return nil, err
	}
	g.ro.Store(roMeta)
	if g.rs, err = openRaftStore(filepath.Join(raftDir, "raft.db")); err != nil {
		return nil, err
	}
	snaps, err := raft.NewFileSnapshotStore(filepath.Join(raftDir, "snapshots"), 2, io.Discard)
	if err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		return nil, fmt.Errorf("内部端口 %s 监听失败: %w", o.listen, err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	if g.advert == "" {
		g.advert = net.JoinHostPort(listenHost(o.listen, localIPv4), port)
	}
	if g.inner == "" {
		g.inner = net.JoinHostPort("127.0.0.1", port)
	}
	g.mux = newMuxStream(ln, o.token)
	g.mux.start()

	// Raft 库自己的日志接到本程序的日志上：主流程记到 Info，网络层只记警告以上
	bridge := func(level slog.Level, min hclog.Level) hclog.Logger {
		return hclog.New(&hclog.LoggerOptions{Output: slogWriter{log: o.log, level: level}, Level: min})
	}
	g.trans = raft.NewNetworkTransportWithConfig(&raft.NetworkTransportConfig{
		Stream: g.mux, ServerAddressProvider: g, Logger: bridge(slog.LevelWarn, hclog.Warn),
		Timeout: 10 * time.Second, MaxPool: 3,
	})
	conf := raft.DefaultConfig()
	conf.LocalID = raft.ServerID(o.id)
	conf.Logger = bridge(slog.LevelInfo, hclog.Info)
	if g.r, err = raft.NewRaft(conf, &metaFSM{g: g}, g.rs, g.rs, snaps, g.trans); err != nil {
		return nil, err
	}
	if err = g.bootstrapOnce(o.peers, snaps); err != nil {
		return nil, err
	}

	// 内部端口上的消息接口
	g.route("POST /v1/cluster/apply", g.handleApply)
	g.route("GET /v1/cluster/commit", g.handleCommit)
	if o.routes != nil {
		o.routes(g)
	}
	g.http = &http.Server{Handler: g.router, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		if serr := g.http.Serve(&chanListener{c: g.mux.httpC, done: g.mux.done, addr: ln.Addr()}); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			g.log.Warn("内部接口退出", "err", serr)
		}
	}()
	return g, nil
}

// bootstrapOnce 只在没有任何集群状态时执行：有初始成员就大家一起建群，否则自己单节点成群；
// 要加入已有集群的节点什么都不做，起来之后自己去联系主节点。
func (g *raftGroup) bootstrapOnce(peers []Peer, snaps *raft.FileSnapshotStore) error {
	has, err := raft.HasExistingState(g.rs, g.rs, snaps)
	if err != nil {
		return fmt.Errorf("读取 Raft 状态失败: %w", err)
	}
	if has {
		return nil
	}
	var servers []raft.Server
	if len(peers) > 0 {
		for _, p := range peers {
			servers = append(servers, raft.Server{ID: raft.ServerID(p.ID), Address: raft.ServerAddress(p.Addr)})
		}
	} else if g.join == "" {
		servers = append(servers, raft.Server{ID: raft.ServerID(g.id), Address: raft.ServerAddress(g.advert)})
	}
	if len(servers) == 0 {
		g.fresh.Store(true)
		return nil
	}
	// 用 Raft 实例上的方法来建群：它除了写日志，还会把这份成员名单直接装进内存。
	// 包级函数 raft.BootstrapCluster 只写日志，已经起来的 Raft 实例不认识它，会一直以为「一个同伴都没有」。
	if ferr := g.r.BootstrapCluster(raft.Configuration{Servers: servers}); ferr.Error() != nil && !errors.Is(ferr.Error(), raft.ErrCantBootstrap) {
		return fmt.Errorf("初始化元数据集群失败: %w", ferr.Error())
	}
	g.log.Info("元数据集群已创建", "members", len(servers))
	return nil
}

func (g *raftGroup) route(pattern string, h http.HandlerFunc) {
	g.router.HandleFunc(pattern, g.auth(h))
}

// auth 是内部接口的统一门禁：口令不对一律 401。
func (g *raftGroup) auth(h http.HandlerFunc) http.HandlerFunc {
	want := "Bearer " + g.token
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func (g *raftGroup) Close() error {
	if g.r != nil {
		if f := g.r.Shutdown(); f != nil {
			_ = f.Error()
		}
	}
	if g.http != nil {
		_ = g.http.Close()
	}
	if g.mux != nil {
		_ = g.mux.Close()
	}
	if g.trans != nil {
		if c, ok := g.trans.(io.Closer); ok {
			_ = c.Close()
		}
	}
	if g.rs != nil {
		_ = g.rs.Close()
	}
	if g.sm != nil {
		_ = g.sm.Close()
	}
	if r := g.ro.Swap(nil); r != nil {
		_ = r.Close()
	}
	return nil
}

// reader 给出当前的只读连接。从快照恢复的那一瞬间它可能是空的，调用方当成「暂时读不了」处理。
func (g *raftGroup) reader() *sqliteMeta { return g.ro.Load() }

// ---- 状态机 ----

type metaFSM struct{ g *raftGroup }

func (f *metaFSM) Apply(l *raft.Log) interface{} {
	if l.Type != raft.LogCommand {
		return nil
	}
	res := &applyResult{}
	if err := f.g.applyCommand(l.Index, l.Data, res); err != nil {
		res.Err = &wireErr{Msg: "state machine halted"}
		f.g.halt(err)
	}
	return res
}

// applyCommand 在一个事务里应用一条命令并记下「应用到了哪」。预期内的错误（找不到、重名、配额）
// 回滚后原样交给调用方；磁盘满、IO 错误这类说明本副本已经和别的节点对不上的错误，直接停机。
func (g *raftGroup) applyCommand(index uint64, raw []byte, res *applyResult) error {
	var cmd command
	if err := json.Unmarshal(raw, &cmd); err != nil {
		return fmt.Errorf("Raft 日志 %d 解析不了，本副本已经不可信: %w", index, err)
	}
	m := g.sm
	ctx := context.Background()
	m.at = cmd.At
	m.freed = nil
	err := m.write(ctx, func(tx *sql.Tx) error {
		// 状态机里有不少语句是直接经 m.q 发出去的。应用日志期间把 m.q 换成这条日志的事务，
		// 它们就都落在同一个事务里——要么一起提交，要么一起回滚。状态机只有应用线程在用，换字段是安全的。
		m.tx = tx
		oldQ := m.q
		m.q = tx
		defer func() {
			m.tx = nil
			m.q = oldQ
		}()
		if cmd.Op == opTouch {
			if err := applyTouch(ctx, m, cmd.Args); err != nil {
				return err
			}
		} else {
			var err error
			var back, ret any
			back, ret, err = applyMeta(ctx, m, cmd.Op, cmd.Args)
			if err != nil {
				return err
			}
			if back != nil {
				res.Args, _ = json.Marshal(back)
			}
			if ret != nil {
				res.Ret, _ = json.Marshal(ret)
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO raft_state (key, value) VALUES ('applied', ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, strconv.FormatUint(index, 10))
		return err
	})
	if err != nil {
		if fatalApply(err) {
			return fmt.Errorf("状态机应用日志 %d（%s）失败，本副本已经不可信: %w", index, cmd.Op, err)
		}
		res.Err = encodeErr(err)
		g.applied.Store(index)
		return nil
	}
	res.Freed = m.freed
	g.applied.Store(index)
	if g.onFree != nil && len(m.freed) > 0 {
		g.onFree(m.freed)
	}
	return nil
}

// fatalApply 判断状态机里的一个错误是不是「不可信」那种：只有 SQLite 自己出的、
// 既不是约束冲突也不是只读违规的错才算——磁盘满、IO 错误、文件损坏都在这一类。
func fatalApply(err error) bool {
	var c interface{ Code() int }
	if !errors.As(err, &c) {
		return false
	}
	switch c.Code() & 0xff {
	case 8, 19: // READONLY（写方法归错了类，调用方会收到错误）、CONSTRAINT（重名、外键，都是业务结果）
		return false
	}
	return true
}

// ---- 快照与恢复 ----

// Snapshot 把当前的元数据库整体复制一份（VACUUM INTO）。它在状态机线程上执行，
// 复制期间不应用新日志，所以快照内容恰好对应「已经应用到的最后一条」。
func (f *metaFSM) Snapshot() (raft.FSMSnapshot, error) { return f.g.snapshot() }

func (g *raftGroup) snapshot() (*metaSnapshot, error) {
	path := filepath.Join(g.root, "tmp", fmt.Sprintf("snap-%016x.db", time.Now().UnixNano()))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if _, err := g.sm.db.ExecContext(ctx, `VACUUM INTO `+sqlQuote(filepath.ToSlash(path))); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return &metaSnapshot{path: path}, nil
}

type metaSnapshot struct{ path string }

// Persist 把快照文件交给 Raft 去存。
func (s *metaSnapshot) Persist(sink raft.SnapshotSink) error {
	defer os.Remove(s.path)
	f, err := os.Open(s.path)
	if err != nil {
		sink.Cancel()
		return err
	}
	defer f.Close()
	if _, err := io.Copy(sink, f); err != nil {
		sink.Cancel()
		return err
	}
	return sink.Close()
}

func (s *metaSnapshot) Release() { _ = os.Remove(s.path) }

// Restore 用主节点发来的快照整体替换本机的元数据，之后的日志接着在它上面回放。
func (f *metaFSM) Restore(r io.ReadCloser) error {
	defer r.Close()
	return f.g.restore(r)
}

func (g *raftGroup) restore(r io.ReadCloser) error {
	path := filepath.Join(g.root, "tmp", "restore.db")
	_ = os.Remove(path)
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err = io.Copy(f, r); err == nil {
		err = f.Sync()
	}
	_ = f.Close()
	defer os.Remove(path)
	if err != nil {
		return err
	}
	// 换文件之前把两条连接都关掉：旧连接指着的是被换掉的那个文件（Windows 上文件被占着时连改名都做不了）。
	// Restore 和应用日志在同一个线程上，这里换掉状态机不会撞上正在应用的那一条。
	if r := g.ro.Swap(nil); r != nil {
		_ = r.Close()
	}
	_ = g.sm.Close()
	if err = restoreFrom(path, g.metaPath); err != nil {
		g.reopenMeta()
		return fmt.Errorf("从快照恢复元数据失败: %w", err)
	}
	var sm *sqliteMeta
	if sm, err = openMeta(g.metaPath, false); err == nil {
		var roMeta *sqliteMeta
		if roMeta, err = openMeta(g.metaPath, true); err == nil {
			// 快照里记着「应用到了哪」，本机的进度跟着对齐：不然恢复之后第一次对齐会白等到下一条日志
			var applied string
			var idx uint64
			if qerr := sm.q.QueryRowContext(context.Background(), `SELECT value FROM raft_state WHERE key = 'applied'`).Scan(&applied); qerr == nil {
				idx, _ = strconv.ParseUint(applied, 10, 64)
			}
			g.applied.Store(idx)
			g.sm = sm
			g.ro.Store(roMeta)
			g.log.Info("已从快照恢复元数据", "applied", idx)
			return nil
		}
		_ = sm.Close()
	}
	g.reopenMeta()
	return fmt.Errorf("换上快照后重新打开元数据库失败: %w", err)
}

// reopenMeta 在换库失败之后尽力把两条连接重新打开，别让节点带着关掉的连接继续跑。
func (g *raftGroup) reopenMeta() {
	if sm, err := openMeta(g.metaPath, false); err == nil {
		g.sm = sm
	}
	if ro, err := openMeta(g.metaPath, true); err == nil {
		g.ro.Store(ro)
	}
}

// ---- 提交 ----

func marshalCommand(op string, args any) ([]byte, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return json.Marshal(command{Op: op, At: now(), Args: raw})
}

// apply 把一条写命令提交到集群：本机是主节点就自己提交，否则转给主节点。两种情况都等到本机应用完才返回。
func (g *raftGroup) apply(ctx context.Context, op string, args any) (*applyResult, error) {
	raw, err := marshalCommand(op, args)
	if err != nil {
		return nil, err
	}
	if g.isLeader() {
		res, err := g.applyLocal(ctx, raw)
		// 提交的一瞬间丢了主节点身份：交给新的主节点再来一次
		if !errors.Is(err, ErrUnavailable) || g.isLeader() {
			return res, err
		}
	}
	return g.forward(ctx, raw, false)
}

func (g *raftGroup) isLeader() bool { return g.r != nil && g.r.State() == raft.Leader }

func (g *raftGroup) applyLocal(ctx context.Context, raw []byte) (*applyResult, error) {
	type outcome struct {
		res *applyResult
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		defer close(ch)
		fut := g.r.Apply(raw, applyTimeout)
		if err := fut.Error(); err != nil {
			ch <- outcome{err: unavailable(err)}
			return
		}
		res, _ := fut.Response().(*applyResult)
		if res == nil {
			ch <- outcome{err: errors.New("raft: apply returned no result")}
			return
		}
		ch <- outcome{res: res}
	}()
	// 多数派不回音时 Raft 那边的 future 不会自己结束，这里到点按「没有主节点」处理
	limited, cancel := context.WithTimeout(ctx, applyTimeout)
	defer cancel()
	select {
	case o := <-ch:
		return o.res, o.err
	case <-limited.Done():
		if ctx.Err() == nil {
			return nil, ErrUnavailable
		}
		return nil, ctx.Err()
	}
}

// unavailable 把 Raft 的「这次提交没成」翻译成对外的 503。
func unavailable(err error) error {
	switch {
	case errors.Is(err, raft.ErrNotLeader), errors.Is(err, raft.ErrLeadershipLost), errors.Is(err, raft.ErrRaftShutdown),
		errors.Is(err, raft.ErrEnqueueTimeout), errors.Is(err, raft.ErrLeadershipTransferInProgress):
		return ErrUnavailable
	}
	return err
}

// forward 把命令交给主节点。刚选举完或者本机刚启动时可能还不知道主节点是谁，那就先发给加入地址，
// 由收到的人转交；转来转去都不行就等一会儿再试，最多等 waitLeader。
// proxy 为 true 表示「这条命令是别的节点转来的」：只直接交给主节点，不再绕圈。
func (g *raftGroup) forward(ctx context.Context, raw []byte, proxy bool) (*applyResult, error) {
	deadline := time.Now().Add(waitLeader)
	for {
		addr, ok := g.leaderAddr()
		if !ok && !proxy {
			addr, ok = g.bootstrap, g.bootstrap != ""
		}
		if ok {
			var res applyResult
			st, err := g.post(ctx, addr, "/v1/cluster/apply", raw, &res)
			if err == nil {
				return &res, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// 命令本身有问题（太大、不是合法 JSON）：换哪个节点都一样，直接报错
			if st == http.StatusRequestEntityTooLarge || st == http.StatusBadRequest {
				return nil, err
			}
		}
		if proxy || time.Now().After(deadline) {
			return nil, ErrUnavailable
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (g *raftGroup) handleApply(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCommandSize))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errBody{err.Error()})
		return
	}
	var res *applyResult
	if g.isLeader() {
		res, err = g.applyLocal(r.Context(), raw)
	} else {
		res, err = g.forward(r.Context(), raw, true)
	}
	if err != nil {
		writeJSON(w, statusFor(err), errBody{err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// statusFor 给基础设施性质的错误挑状态码：等不到主节点是 503，其余按 502（上游出错了）。
func statusFor(err error) int {
	if errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

// Barrier 等本机追上主节点已经提交的日志。在主节点上什么都不用做；联系不上主节点就放行，
// 调用方照常读本机已有的数据。
func (g *raftGroup) Barrier(ctx context.Context) error {
	if g.isLeader() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addr, ok := g.leaderAddr()
	if !ok {
		addr, ok = g.bootstrap, g.bootstrap != ""
	}
	if !ok {
		return ErrUnavailable
	}
	var body struct {
		Index uint64 `json:"index"`
	}
	if err := g.get(ctx, addr, "/v1/cluster/commit", &body); err != nil {
		return err
	}
	for g.applied.Load() < body.Index {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return nil
}

// handleCommit 报出本机已知的提交位置。
func (g *raftGroup) handleCommit(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Index uint64 `json:"index"`
	}{Index: max(g.r.CommitIndex(), g.r.AppliedIndex())})
}

// leaderAddr 给出主节点的内部地址。本机就是主节点时返回自己的拨号地址。
func (g *raftGroup) leaderAddr() (string, bool) {
	if g.r == nil {
		return "", false
	}
	_, id := g.r.LeaderWithID()
	if id == "" {
		return "", false
	}
	if string(id) == g.id {
		return g.inner, true
	}
	addr, err := g.ServerAddr(id)
	return string(addr), err == nil && addr != ""
}

// ServerAddr 按名册解析节点地址。Raft 拨号前都会来问一次，所以节点换了 IP 之后不用改配置。
func (g *raftGroup) ServerAddr(id raft.ServerID) (raft.ServerAddress, error) {
	var addr string
	m := g.reader()
	if m == nil {
		return "", fmt.Errorf("node %q: metadata is being restored from a snapshot", id)
	}
	err := m.q.QueryRowContext(context.Background(), `SELECT addr FROM nodes WHERE id = ?`, string(id)).Scan(&addr)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && addr == "") {
		if fallback := g.peerAddrs[string(id)]; fallback != "" {
			return raft.ServerAddress(fallback), nil
		}
		return "", fmt.Errorf("node %q is not in the registry", id)
	}
	if err != nil {
		return "", err
	}
	return raft.ServerAddress(addr), nil
}

// ---- 内部端口上的 HTTP ----

func (g *raftGroup) post(ctx context.Context, addr, path string, body []byte, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.client.Do(req)
	return g.readResp(resp, err, out)
}

func (g *raftGroup) get(ctx context.Context, addr, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	resp, err := g.client.Do(req)
	_, err = g.readResp(resp, err, out)
	return err
}

// readResp 把一次内部调用的结果读出来：200 解 JSON，其它状态码把对方给的错误原因带回来。
func (g *raftGroup) readResp(resp *http.Response, err error, out any) (int, error) {
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e errBody
		if json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&e) != nil || e.Error == "" {
			return resp.StatusCode, fmt.Errorf("internal call: %s", resp.Status)
		}
		return resp.StatusCode, errors.New(e.Error)
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
}

type errBody struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func sqlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// slogWriter 把 hclog 的输出接到本程序的日志上。
type slogWriter struct {
	log   *slog.Logger
	level slog.Level
}

func (w slogWriter) Write(p []byte) (int, error) {
	w.log.Log(context.Background(), w.level, strings.TrimRight(string(p), "\r\n"))
	return len(p), nil
}

// ---- 一个端口，两种流量 ----
//
// 内部端口上同时跑 Raft（RPC）和 HTTP。Raft 连接的头 16 个字节是固定的口令，HTTP 请求的头一个词
// 是方法名，据此分流。口令同时起了认证的作用：不知道口令的连接既进不了 Raft，也进不了 HTTP。

const magicLen = 16

type muxStream struct {
	ln    net.Listener
	magic []byte
	raftC chan net.Conn
	httpC chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newMuxStream(ln net.Listener, token string) *muxStream {
	sum := sha256.Sum256([]byte("arkos-raft:" + token))
	return &muxStream{ln: ln, magic: sum[:magicLen], raftC: make(chan net.Conn), httpC: make(chan net.Conn), done: make(chan struct{})}
}

func (s *muxStream) start() {
	go func() {
		for {
			c, err := s.ln.Accept()
			if err != nil {
				s.Close()
				return
			}
			// 每个连接单独等它的头几个字节，一个不发包的连接不会卡住后面的
			go s.route(c)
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
		// 口令是我们自己加的握手前缀，校验完直接吃掉，把后面的 Raft 流交给上层
		s.deliver(s.raftC, c)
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

// Accept 是给 Raft 用的：只把带着正确口令的连接交出去。
func (s *muxStream) Accept() (net.Conn, error) {
	select {
	case c := <-s.raftC:
		return c, nil
	case <-s.done:
		return nil, net.ErrClosed
	}
}

func (s *muxStream) Addr() net.Addr { return s.ln.Addr() }

// Dial 先发口令，再交给 Raft 用。
func (s *muxStream) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", string(address), timeout)
	if err != nil {
		return nil, err
	}
	if _, err := c.Write(s.magic); err != nil {
		_ = c.Close()
		return nil, err
	}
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
