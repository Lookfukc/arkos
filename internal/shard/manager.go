package shard

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"

	"github.com/Lookfukc/arkos/internal/model"
)

// ErrNotReady 表示本机此刻没有这个分区的数据：它不是这个分区的副本，或者正在从快照恢复。
var ErrNotReady = errors.New("shard is not ready on this node")

// ErrNoLeader 表示读对齐没做成，因为组里没有一台能回答「提交到哪了」：主节点没了、新的还没选出来，或者副本
// 凑不够多数派、选不出来。它包着 ErrNotReady。
var ErrNoLeader = fmt.Errorf("%w: no replica can answer for this shard right now", ErrNotReady)

// memberTimeout 是一次成员变更、一次转移主节点最多等多久。
const memberTimeout = 30 * time.Second

// slowOpen 是打开一个分区慢到要记一条日志的时长（日志多的分区回放起来慢，见 openGroup）。
const slowOpen = time.Second

type openingGroup struct {
	done  chan struct{}
	group *Group
	err   error
}

// InitialPeer 是首次启动建群时的一个初始成员。
type InitialPeer struct{ ID, Addr string }

type Options struct {
	ID     string // 本机节点名
	Listen string // 内部端口的监听地址
	Inner  string // 内部端口的拨号地址（自己转给自己时用）；空则取 127.0.0.1 加监听到的端口
	Advert string // 告诉其它节点的内部地址 host:port；空则自动探测本机 IP
	Token  string // 内部接口的口令
	Root   string // 数据目录
	// MemTableBytes 是元数据库内存表的大小（写进来的数据先攒在这里，满了才整份落盘）；0 用默认的 64 MiB，默认值在 memTableBytes。
	MemTableBytes int64
	Peers         []InitialPeer // 首次启动建群用的初始成员
	Join          string        // 加入已有集群：任意一个节点的内部地址
	Log           *slog.Logger
	Halt          func(error)    // 状态机不可信时调；默认记日志后退出进程
	Routes        func(*Manager) // 在内部端口开始服务之前调用，用来往上面挂引擎自己的接口
	// ReplicasOf 查一个分区的副本名单（节点名）。本机不是这个分区的副本、要请别人转交命令时用。
	ReplicasOf func(ctx context.Context, shard uint64) ([]string, error)
	// ResolveNode 把节点名换成内部地址。Raft 拨号、找主节点都用它；由上层按名册实现。
	// 空白节点还没有名册时退回用初始成员的地址。
	ResolveNode func(id string) (string, error)
	// UnknownShard：别的节点给一个本机还没有入口的分区发来了 Raft 连接。多半是那个分区刚建、
	// 本机还没来得及打开；调一下上层，让它赶紧去看名单。可以为空。
	UnknownShard func()
}

// Manager 管着本机的全部分区组：一个引擎、一个日志库、一个内部端口。
//
// 内部端口上同时跑所有分区的 Raft 和 HTTP（见 muxStream）。对上层主要是五件事：
// Ensure / Drop（本机当哪些分区的副本）、Propose（提交写命令）、Read（对齐之后读）、
// ChangeMember（成员管理）、Barrier（请求入口先对齐一次）。
type Manager struct {
	id, inner, advert, token, root string
	log                            *slog.Logger
	halt                           func(error)
	bootstrap                      string            // 还不知道主节点是谁时，先从这里进集群（加入地址或第一个初始成员）
	peerAddrs                      map[string]string // 初始成员的地址表：建群选主之前名册还是空的，靠它兜底拨号
	replicasOf                     func(ctx context.Context, shard uint64) ([]string, error)
	resolveNode                    func(id string) (string, error)

	eng     *Engine
	logs    *logStore
	mux     *muxStream
	router  *http.ServeMux
	http    *http.Server
	client  *http.Client // 元数据的小请求：带总超时
	peer    *http.Client // 卷的读写：请求体和响应都可能是大流，没有总超时
	raftLog hclog.Logger

	appliers map[string]Applier

	mu     sync.RWMutex
	groups map[uint64]*Group
	// opening 是正在打开的分区：同一个分区别开两遍；Drop 碰上它就等它开完再关。
	opening map[uint64]*openingGroup

	// addrs 是名册里节点地址的缓存（ServerAddr）。
	addrMu sync.Mutex
	addrs  map[string]addrEntry
}

// Open 打开数据目录、日志库和内部端口。状态机用 RegisterApplier 登记完之后调 Start。
func Open(o Options) (m *Manager, err error) {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Halt == nil {
		o.Halt = func(err error) {
			o.Log.Error("元数据状态机无法继续，进程退出", "err", err)
			panic(err)
		}
	}
	m = &Manager{
		id: o.ID, inner: o.Inner, advert: o.Advert, token: o.Token, root: o.Root, log: o.Log, halt: o.Halt,
		replicasOf: o.ReplicasOf, resolveNode: o.ResolveNode,
		bootstrap: o.Join,
		peerAddrs: make(map[string]string, len(o.Peers)),
		appliers:  make(map[string]Applier),
		groups:    make(map[uint64]*Group),
		opening:   make(map[uint64]*openingGroup),
		addrs:     make(map[string]addrEntry),
	}
	for _, p := range o.Peers {
		m.peerAddrs[p.ID] = p.Addr
	}
	if m.bootstrap == "" && len(o.Peers) > 0 {
		m.bootstrap = o.Peers[0].Addr
	}
	for _, d := range []string{m.root, filepath.Join(m.root, "shards"), filepath.Join(m.root, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	// 出错时要关掉的是已经建好的这一份（下面 return nil 的时候，具名结果 m 已经被清空了）。
	built := m
	defer func() {
		if err != nil {
			_ = built.Close()
		}
	}()
	if m.eng, err = OpenEngine(filepath.Join(m.root, "engine"), m.log, o.MemTableBytes); err != nil {
		return nil, err
	}
	if m.logs, err = openLogStore(filepath.Join(m.root, "raft.db")); err != nil {
		return nil, err
	}
	m.logs.isLeader = func(id uint64) bool {
		g := m.Group(id)
		return g != nil && g.isLeader()
	}
	m.logs.onFail = m.halt
	m.logs.slow = func(n int, d time.Duration) {
		if d >= verySlow {
			m.log.Warn("Raft 日志落盘很慢", "entries", n, "ms", d.Milliseconds())
			return
		}
		m.log.Debug("Raft 日志落盘很慢", "entries", n, "ms", d.Milliseconds())
	}
	if err = m.logs.startCheckpoints(m.log); err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return nil, fmt.Errorf("内部端口 %s 监听失败: %w", o.Listen, err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	if m.advert == "" {
		m.advert = net.JoinHostPort(listenHost(o.Listen, localIPv4), port)
	}
	if m.inner == "" {
		m.inner = net.JoinHostPort("127.0.0.1", port)
	}
	if m.mux, err = newMuxStream(ln, o.Token); err != nil {
		return nil, fmt.Errorf("内部端口 %s 生成不了证书: %w", o.Listen, err)
	}
	m.mux.unknown = o.UnknownShard
	m.mux.start()
	// Raft 库自己的日志接到本程序的日志上，级别按本程序的规矩换算（见 raftLogLevel）：
	// 选举、切换主从这些过程只在 Debug 里输出，默认只看得到警告和错误。网络层只收警告以上。
	bridge := func(min hclog.Level) hclog.Logger {
		return hclog.New(&hclog.LoggerOptions{Output: slogWriter{log: o.Log}, Level: min, JSONFormat: true, DisableTime: true})
	}
	m.raftLog = bridge(hclog.Info)

	m.router = http.NewServeMux()
	m.router.HandleFunc("POST /v1/shard/{id}/apply", m.auth(m.handleApply))
	m.router.HandleFunc("GET /v1/shard/{id}/commit", m.auth(m.handleCommit))
	m.router.HandleFunc("POST /v1/shard/{id}/member", m.auth(m.handleMember))
	m.router.HandleFunc("POST /v1/shard/{id}/transfer", m.auth(m.handleTransfer))
	m.router.HandleFunc("GET /v1/shard/{id}/status", m.auth(m.handleStatus))
	m.router.HandleFunc("GET /v1/ping", m.auth(m.handlePing))
	m.router.HandleFunc("POST /v1/shard/{id}/scan", m.auth(m.handleScan))
	if o.Routes != nil {
		o.Routes(m)
	}
	m.client = &http.Client{
		Timeout: 15 * time.Second,
		// 节点之间的流量不走系统代理。空闲连接按主机留够：从节点上每个读请求都要问一次主节点、
		// 每个写请求都要转发一次，连接留少了就是不停地断开重连。
		Transport: &http.Transport{
			Proxy:                 nil,
			TLSClientConfig:       m.mux.cli,
			MaxIdleConns:          256,
			MaxIdleConnsPerHost:   128,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
		},
	}
	// 卷读写用的客户端：请求体可能是边收边转发的流、响应可能是几百兆的数据，所以不能有总超时。
	m.peer = &http.Client{Transport: &http.Transport{
		Proxy:                 nil,
		TLSClientConfig:       m.mux.cli,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		WriteBufferSize:       1 << 20,
		ReadBufferSize:        1 << 20,
	}}
	m.http = &http.Server{Handler: m.router, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		// 关闭时 Accept 会带着「连接已关闭」返回，是正常退出，不用记。
		if serr := m.http.Serve(&chanListener{c: m.mux.httpC, done: m.mux.done, addr: ln.Addr()}); serr != nil &&
			!errors.Is(serr, http.ErrServerClosed) && !errors.Is(serr, net.ErrClosed) {
			m.log.Warn("内部接口退出", "err", serr)
		}
	}()
	return m, nil
}

// Start 打开根分区的组并开始对内服务。first 为真表示「本机是全新启动、也没有配置初始成员」：
// 这时根分区还没有任何状态，自己单节点成群。配置了初始成员的，大家一起建群；
// 要加入已有集群的节点什么都不做，起来之后自己去联系主节点。
func (m *Manager) Start(first bool) error {
	if err := m.Ensure(Range{ID: Root, Kind: model.ShardRoot}, true); err != nil {
		return err
	}
	g := m.Group(Root)
	has, err := raft.HasExistingState(g.rs, g.rs, g.snaps)
	if err != nil {
		return fmt.Errorf("读取根分区的 Raft 状态失败: %w", err)
	}
	if has {
		return nil
	}
	var servers []raft.Server
	if len(m.peerAddrs) > 0 {
		ids := make([]string, 0, len(m.peerAddrs))
		for id := range m.peerAddrs {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			servers = append(servers, raft.Server{ID: raft.ServerID(id), Address: raft.ServerAddress(m.peerAddrs[id])})
		}
	} else if first {
		servers = append(servers, raft.Server{ID: raft.ServerID(m.id), Address: raft.ServerAddress(m.advert)})
	}
	if len(servers) == 0 {
		return nil
	}
	// 用 Raft 实例上的方法来建群：它除了写日志，还会把这份成员名单直接装进内存。
	// 包级函数 raft.BootstrapCluster 只写日志，已经起来的 Raft 实例不认识它，会一直以为「一个同伴都没有」。
	if ferr := g.r.BootstrapCluster(raft.Configuration{Servers: servers}); ferr.Error() != nil && !errors.Is(ferr.Error(), raft.ErrCantBootstrap) {
		return fmt.Errorf("初始化根分区失败: %w", ferr.Error())
	}
	m.log.Info("根分区已创建", "members", len(servers))
	return nil
}

// RegisterApplier 登记一类分区的状态机。必须在 Start 之前调。
func (m *Manager) RegisterApplier(kind string, a Applier) { m.appliers[kind] = a }

// Ensure 保证一个分区在本机有一个打开的组。keep 为假时先清掉引擎里这段范围的旧数据：
// 本机以前是别的分区的副本、留下过同一段范围的键，那些不属于这个分区。
// 已经打开的组原样保留：它的范围由它自己应用日志时调整，以根分区里登记的为准只是初值。
//
// 打开在锁外面做。打开一个日志多的分区要好几秒（Raft 启动时把上一份快照之后的日志逐条读一遍，见 openGroup），
// 这段时间里本机别的分区照常干活：Group 不用等它。
func (m *Manager) Ensure(rng Range, keep bool) error {
	m.mu.Lock()
	if g := m.groups[rng.ID]; g != nil {
		m.mu.Unlock()
		return nil
	}
	if w := m.opening[rng.ID]; w != nil {
		m.mu.Unlock()
		<-w.done
		return w.err
	}
	w := &openingGroup{done: make(chan struct{})}
	m.opening[rng.ID] = w
	m.mu.Unlock()

	var g *Group
	var err error
	if !keep {
		err = m.eng.Clear(rng)
	}
	if err == nil {
		started := time.Now()
		if g, err = m.openGroup(rng); err == nil {
			w.group = g
		}
		m.noteSlowOpen(rng, g, time.Since(started), err)
	}

	m.mu.Lock()
	delete(m.opening, rng.ID)
	w.err = err
	if err == nil && m.groups[rng.ID] == nil {
		m.groups[rng.ID] = g
	}
	m.mu.Unlock()
	close(w.done)
	return err
}

// noteSlowOpen 在打开一个分区用得久时记一条日志，带上 Raft 要从头读的日志条数和起 Raft 花的时间。
// 打开失败时 g 是 nil。
func (m *Manager) noteSlowOpen(rng Range, g *Group, took time.Duration, err error) {
	if took < slowOpen {
		return
	}
	logs, inRaft := 0, time.Duration(0)
	if g != nil {
		logs, inRaft = g.openLogs, g.openRaft
	}
	m.log.Warn("打开一个分区很慢", "shard", rng.ID, "took", took.Round(time.Millisecond).String(),
		"logs", logs, "inRaft", inRaft.Round(time.Millisecond).String(), "err", err)
}

// Drop 让本机不再当一个分区的副本：停掉它的组，删掉它的日志、快照和引擎里的数据。
// 这个分区还在打开的话，等它开完再关。
func (m *Manager) Drop(id uint64) error {
	m.mu.Lock()
	g := m.groups[id]
	delete(m.groups, id)
	w := m.opening[id]
	m.mu.Unlock()
	if w != nil {
		<-w.done
		if g == nil {
			g = w.group
		}
	}
	if g == nil {
		return nil
	}
	g.close()
	err := m.logs.drop(id)
	if cerr := m.eng.Clear(g.Range()); err == nil {
		err = cerr
	}
	if rerr := os.RemoveAll(g.dir); err == nil {
		err = rerr
	}
	return err
}

// Group 给出本机上某个分区的组；本机不是它的副本时为 nil。
func (m *Manager) Group(id uint64) *Group {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.groups[id]
}

// Groups 列出本机现在当着副本的全部分区。
func (m *Manager) Groups() []*Group {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Group, 0, len(m.groups))
	for _, g := range m.groups {
		out = append(out, g)
	}
	return out
}

func (m *Manager) ID() string      { return m.id }
func (m *Manager) Addr() string    { return m.advert }
func (m *Manager) Inner() string   { return m.inner }
func (m *Manager) Engine() *Engine { return m.eng }

// Handle 往内部端口上挂一个接口（带口令校验）。
func (m *Manager) Handle(pattern string, h http.HandlerFunc) { m.router.HandleFunc(pattern, m.auth(h)) }

// Close 停掉全部分区组、内部端口、日志库，关掉引擎。
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	groups := make([]*Group, 0, len(m.groups))
	for id, g := range m.groups {
		groups = append(groups, g)
		delete(m.groups, id)
	}
	m.mu.Unlock()
	for _, g := range groups {
		g.close()
	}
	// 先关多路复用的那条监听，再关 HTTP 服务：HTTP 服务要等它自己的接收循环退出才肯返回，
	// 而接收循环正卡在从多路复用里等新连接上。
	if m.mux != nil {
		_ = m.mux.Close()
	}
	if m.http != nil {
		_ = m.http.Close()
	}
	if m.logs != nil {
		_ = m.logs.Close()
	}
	if m.eng != nil {
		return m.eng.Close()
	}
	return nil
}

// ---- 读写 ----

// Propose 把一条写命令提交到一个分区，等到命令生效才返回。本机是它的副本就自己提交，
// 否则请它的任意一个副本转交。
func (m *Manager) Propose(ctx context.Context, shard uint64, cmd model.Command) (*model.Outcome, error) {
	cmd.At = time.Now()
	raw := cmd.Encode()
	if g := m.Group(shard); g != nil {
		res, err := g.apply(ctx, raw)
		if !errors.Is(err, model.ErrUnavailable) || g.isLeader() {
			return res, err
		}
	}
	return m.forwardTo(ctx, shard, raw)
}

// forwardTo 请一个分区的副本替本机把命令提交上去。本机不是这个分区的副本时走这条路。
func (m *Manager) forwardTo(ctx context.Context, shard uint64, raw []byte) (*model.Outcome, error) {
	if m.replicasOf == nil {
		return nil, model.ErrUnavailable
	}
	ids, err := m.replicasOf(ctx, shard)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", model.ErrUnavailable, err)
	}
	if len(ids) == 0 {
		return nil, model.ErrUnavailable
	}
	path := fmt.Sprintf("/v1/shard/%d/apply", shard)
	deadline := time.Now().Add(waitLeader)
	for {
		// 等的过程中本机把这个分区的组打开了（刚建群、刚被加进名单）：改为自己提交。
		if g := m.Group(shard); g != nil {
			if res, err := g.apply(ctx, raw); !errors.Is(err, model.ErrUnavailable) || g.isLeader() {
				return res, err
			}
		}
		for _, id := range ids {
			addr, err := m.ServerAddr(raft.ServerID(id))
			if err != nil {
				continue
			}
			var res model.Outcome
			st, err := m.post(ctx, string(addr), path, raw, 1, &res)
			if err == nil {
				return &res, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// 命令本身有问题（太大、格式不对）：换哪个节点都一样，直接报错
			if st == http.StatusRequestEntityTooLarge || st == http.StatusBadRequest {
				return nil, err
			}
		}
		if time.Now().After(deadline) {
			return nil, model.ErrUnavailable
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type barrierKey struct{}
type unalignedKey struct{ shard uint64 }
type noLeaderKey struct{ shard uint64 }

// Barrier 等本机追上一个分区已经提交的日志，并且记下「这个请求在这个分区上对齐过了」，之后同一个
// 请求里的 Read 不再对齐。
//
// 没对齐上（问不到主节点提交到哪了，或者本机两秒内没追上）就不记「对齐过」，改记「没对齐」：接下来
// 这个请求在这个分区上读本机一律回「本机现在读不了」。拿可能是旧的数据回话更糟——客户端刚写完的对象
// 会被回成不存在。上面收到「读不了」会去请别的节点读（见 store 的 query）。
func (m *Manager) Barrier(ctx context.Context, shard uint64) context.Context {
	g := m.Group(shard)
	if g == nil {
		return ctx
	}
	if err := g.Barrier(ctx); err != nil {
		ctx = context.WithValue(ctx, unalignedKey{shard}, true)
		if errors.Is(err, ErrNoLeader) {
			ctx = context.WithValue(ctx, noLeaderKey{shard}, true)
		}
		return ctx
	}
	done, _ := ctx.Value(barrierKey{}).(map[uint64]struct{})
	next := make(map[uint64]struct{}, len(done)+1)
	for id := range done {
		next[id] = struct{}{}
	}
	next[shard] = struct{}{}
	return context.WithValue(ctx, barrierKey{}, next)
}

func barriered(ctx context.Context, shard uint64) bool {
	done, _ := ctx.Value(barrierKey{}).(map[uint64]struct{})
	_, ok := done[shard]
	return ok
}

// NoLeader 说明这次对齐是不是因为「组里没有主节点能回答」没做成的（见 ErrNoLeader），对齐过又没做成才算。
// 调用方用它决定还要不要去问别的节点。
func NoLeader(ctx context.Context, shard uint64) bool {
	v, _ := ctx.Value(noLeaderKey{shard}).(bool)
	return v
}

// Read 在一个分区上读：先等本机追上主节点（这个请求已经对齐过就不再等），再开一个快照交给 fn。
// 快照里的内容是开始读那一刻的一致状态，读的过程中有写入也不受影响。
// 对齐不上时回 ErrNotReady，不读本机。
func (m *Manager) Read(ctx context.Context, shard uint64, fn func(*Reader) error) error {
	g := m.Group(shard)
	if g == nil || g.restoring.Load() {
		return ErrNotReady
	}
	if unaligned, _ := ctx.Value(unalignedKey{shard}).(bool); unaligned {
		return ErrNotReady
	}
	if !barriered(ctx, shard) {
		if NoLeader(ctx, shard) {
			// 这个请求刚问过主节点提交到哪了、等满了也没有一台答上来（见 Manager.Barrier）：再问一遍还是没人答，
			// 不让这个请求多等一轮。上面会去请别的节点读。
			return ErrNotReady
		}
		if err := g.Barrier(ctx); err != nil {
			return fmt.Errorf("%w: %w", ErrNotReady, err)
		}
	}
	return m.eng.view(g.Range(), fn)
}

// ReadLocal 和 Read 一样，只是不等本机追上主节点：给后台任务用，它们读到的旧一点没关系。
func (m *Manager) ReadLocal(shard uint64, fn func(*Reader) error) error {
	g := m.Group(shard)
	if g == nil || g.restoring.Load() {
		return ErrNotReady
	}
	return m.eng.view(g.Range(), fn)
}

// view 打开一个快照交给 fn，fn 返回后关掉。
func (e *Engine) view(rng Range, fn func(*Reader) error) error {
	r, err := e.Snapshot(rng)
	if err != nil {
		return err
	}
	defer r.Close()
	return fn(r)
}

// ---- 节点地址 ----

// addrCacheTTL 是节点地址的缓存时间。Raft 每次拨号前、从节点每次找主节点时都要解析地址，
// 每问一次查一次名册不划算；节点换地址后最多这么久生效。
const addrCacheTTL = 2 * time.Second

type addrEntry struct {
	addr string
	at   time.Time
}

// ServerAddr 按名册解析节点地址，同时是 Raft 的地址提供者。节点换了 IP 之后不用改配置。
func (m *Manager) ServerAddr(id raft.ServerID) (raft.ServerAddress, error) {
	// 自己这一号不用查名册：空白节点第一次启动时自己还没登记进名册，Raft 已经在找自己的地址了。
	// 查不到它也会退回用初始成员的地址，只是每次都在日志里告警一回。自己的对外地址是定死的，直接给。
	if string(id) == m.id && m.advert != "" {
		return raft.ServerAddress(m.advert), nil
	}
	if addr := m.cachedAddr(string(id)); addr != "" {
		return raft.ServerAddress(addr), nil
	}
	if m.resolveNode != nil {
		addr, err := m.resolveNode(string(id))
		if err == nil && addr != "" {
			m.cacheAddr(string(id), addr)
			return raft.ServerAddress(addr), nil
		}
	}
	if fallback := m.peerAddrs[string(id)]; fallback != "" {
		return raft.ServerAddress(fallback), nil
	}
	return "", fmt.Errorf("node %q is not in the registry", id)
}

func (m *Manager) cachedAddr(id string) string {
	m.addrMu.Lock()
	defer m.addrMu.Unlock()
	e, ok := m.addrs[id]
	if !ok || time.Since(e.at) > addrCacheTTL {
		return ""
	}
	return e.addr
}

func (m *Manager) cacheAddr(id, addr string) {
	m.addrMu.Lock()
	m.addrs[id] = addrEntry{addr: addr, at: time.Now()}
	m.addrMu.Unlock()
}

// candidates 给出「一个分区的请求可以先发给谁」：主节点、各个副本、加入地址，按这个顺序试。
func (m *Manager) candidates(ctx context.Context, shard uint64) []string {
	var out []string
	seen := map[string]bool{}
	add := func(addr string) {
		if addr != "" && !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
	if g := m.Group(shard); g != nil {
		if addr, ok := g.leaderAddr(); ok {
			add(addr)
		}
	}
	if m.replicasOf != nil {
		ids, _ := m.replicasOf(ctx, shard)
		for _, id := range ids {
			if addr, err := m.ServerAddr(raft.ServerID(id)); err == nil {
				add(string(addr))
			}
		}
	}
	add(m.bootstrap)
	return out
}

// ---- 成员管理 ----

// ChangeMember 改一个分区的成员。在哪个节点上调都行：请求会被转到这个分区的主节点上。
// 返回时变更已经生效（过半数落盘）；新加进来的副本要等它自己把日志追上，用 Status 去问它本人。
func (m *Manager) ChangeMember(ctx context.Context, shard uint64, ch MemberChange) error {
	raw, err := json.Marshal(ch)
	if err != nil {
		return err
	}
	return m.toLeader(ctx, shard, fmt.Sprintf("/v1/shard/%d/member", shard), raw)
}

// Transfer 把一个分区的主节点让给另一个成员。
func (m *Manager) Transfer(ctx context.Context, shard uint64, id, addr string) error {
	raw, err := json.Marshal(MemberChange{ID: id, Addr: addr})
	if err != nil {
		return err
	}
	return m.toLeader(ctx, shard, fmt.Sprintf("/v1/shard/%d/transfer", shard), raw)
}

func (m *Manager) toLeader(ctx context.Context, shard uint64, path string, raw []byte) error {
	deadline := time.Now().Add(waitLeader)
	for {
		for _, addr := range m.candidates(ctx, shard) {
			st, err := m.post(ctx, addr, path, raw, 0, nil)
			if err == nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// 变更本身不合法（名字不对、已经是成员）：换哪个节点都一样，直接报错
			if st == http.StatusBadRequest {
				return err
			}
		}
		if time.Now().After(deadline) {
			return model.ErrUnavailable
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Status 是一个分区的概况，给控制面看：谁是主节点、有哪些成员、本机应用到了哪。
type Status struct {
	Shard   uint64 `json:"shard"`
	Applied uint64 `json:"applied"`
	Leader  string `json:"leader"`
	Peers   []Peer `json:"peers"`
}

// ---- 内部端口上的 HTTP ----

func (m *Manager) auth(h http.HandlerFunc) http.HandlerFunc {
	want := "Bearer " + m.token
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func (m *Manager) handleApply(w http.ResponseWriter, r *http.Request) {
	shard, ok := pathID(r)
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxLog))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errBody{err.Error()})
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, errBody{"bad shard id"})
		return
	}
	g := m.Group(shard)
	hops, _ := strconv.Atoi(r.Header.Get(HeaderProxy)) // 这条命令已经被转了几手
	var res *model.Outcome
	switch {
	case g != nil && g.isLeader():
		res, err = g.applyLocal(r.Context(), raw)
	case g != nil:
		res, err = g.forward(r.Context(), raw, hops)
	default:
		// 本机不是这个分区的副本。第一次来的，替它找一个副本转过去；已经是转来的就不再往下转，免得绕圈。
		if hops > 0 {
			writeJSON(w, http.StatusServiceUnavailable, errBody{"not a replica of this shard"})
			return
		}
		res, err = m.forwardTo(r.Context(), shard, raw)
	}
	if err != nil {
		writeJSON(w, statusFor(err), errBody{err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *Manager) handleCommit(w http.ResponseWriter, r *http.Request) {
	shard, ok := pathID(r)
	if !ok {
		writeJSON(w, http.StatusNotFound, errBody{"bad shard id"})
		return
	}
	g := m.Group(shard)
	if g == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody{"not a replica of this shard"})
		return
	}
	// 来问的都是从节点上等着对齐的读请求：顺手把最新的提交位置送过去，省得它回去等下一轮定时器。
	if !g.isLeader() {
		// 自己不是主节点就不能拿自己的提交位置回话：它可能落后，照它对齐的读会读到旧数据。
		// 替问的人去问一声主节点；只转这一手（转过来的再转就是几台互相推），不知道主节点是谁、或者
		// 转过来才发现对方已经不是主节点，就说现在答不了。
		if r.URL.Query().Get("hop") != "" {
			writeJSON(w, http.StatusServiceUnavailable, errBody{"this node is not the leader"})
			return
		}
		addr, ok := g.leaderAddr()
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, errBody{"this node does not know the leader yet"})
			return
		}
		var relayed struct {
			Index uint64 `json:"index"`
		}
		if err := m.get(r.Context(), addr, r.URL.Path+"?hop=1", &relayed); err != nil {
			writeJSON(w, http.StatusBadGateway, errBody{err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, relayed)
		return
	}
	g.notifyCommit()
	writeJSON(w, http.StatusOK, struct {
		Index uint64 `json:"index"`
	}{Index: max(g.r.CommitIndex(), g.r.AppliedIndex())})
}

func (m *Manager) handleMember(w http.ResponseWriter, r *http.Request) {
	shard, ok := pathID(r)
	if !ok {
		writeJSON(w, http.StatusNotFound, errBody{"bad shard id"})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errBody{err.Error()})
		return
	}
	g := m.Group(shard)
	if g == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody{"not a replica of this shard"})
		return
	}
	if !g.isLeader() {
		m.relay(w, r, g, raw)
		return
	}
	var ch MemberChange
	if err := json.Unmarshal(raw, &ch); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody{err.Error()})
		return
	}
	if err := g.changeMember(ch, memberTimeout); err != nil {
		writeJSON(w, statusFor(err), errBody{err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (m *Manager) handleTransfer(w http.ResponseWriter, r *http.Request) {
	shard, ok := pathID(r)
	if !ok {
		writeJSON(w, http.StatusNotFound, errBody{"bad shard id"})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errBody{err.Error()})
		return
	}
	g := m.Group(shard)
	if g == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody{"not a replica of this shard"})
		return
	}
	if !g.isLeader() {
		m.relay(w, r, g, raw)
		return
	}
	var ch MemberChange
	if err := json.Unmarshal(raw, &ch); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody{err.Error()})
		return
	}
	// 转移最多等 memberTimeout：等不到主节点让位，多半是对方联系不上，把等待撤掉。
	fut := g.r.LeadershipTransferToServer(raft.ServerID(ch.ID), raft.ServerAddress(ch.Addr))
	timer := time.AfterFunc(memberTimeout, func() { fut.Error() })
	ferr := fut.Error()
	timer.Stop()
	if ferr != nil {
		writeJSON(w, statusFor(unavailable(ferr)), errBody{ferr.Error()})
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (m *Manager) handleStatus(w http.ResponseWriter, r *http.Request) {
	shard, ok := pathID(r)
	if !ok {
		writeJSON(w, http.StatusNotFound, errBody{"bad shard id"})
		return
	}
	g := m.Group(shard)
	if g == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody{"not a replica of this shard"})
		return
	}
	writeJSON(w, http.StatusOK, Status{Shard: shard, Applied: g.Applied(), Leader: g.Leader(), Peers: g.Peers()})
}

func (m *Manager) handlePing(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		ID   string `json:"id"`
		Addr string `json:"addr"`
	}{ID: m.id, Addr: m.advert})
}

// HeaderProxy 记着「这个请求已经被别的节点转了几手」：转过手的请求只能再往主节点送，不能再往下绕。
const HeaderProxy = "X-Arkos-Proxy"

// relay 把一个只该由主节点处理的请求转给主节点；不知道主节点是谁就回 503。
func (m *Manager) relay(w http.ResponseWriter, r *http.Request, g *Group, raw []byte) {
	addr, ok := g.leaderAddr()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, errBody{model.ErrUnavailable.Error()})
		return
	}
	st, err := m.post(r.Context(), addr, r.URL.Path, raw, 1, nil)
	if err != nil {
		if st == 0 {
			st = statusFor(err)
		}
		writeJSON(w, st, errBody{err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func pathID(r *http.Request) (uint64, bool) {
	var id uint64
	_, err := fmt.Sscanf(r.PathValue("id"), "%d", &id)
	return id, err == nil
}

// statusFor 给基础设施性质的错误挑状态码：等不到主节点是 503，其余按 502（上游出错了）。
func statusFor(err error) int {
	if errors.Is(err, model.ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

func (m *Manager) post(ctx context.Context, addr, path string, body []byte, hops int, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+m.token)
	req.Header.Set("Content-Type", "application/json")
	if hops > 0 {
		req.Header.Set(HeaderProxy, strconv.Itoa(hops))
	}
	resp, err := m.client.Do(req)
	return m.readResp(resp, err, out)
}

func (m *Manager) get(ctx context.Context, addr, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.token)
	resp, err := m.client.Do(req)
	_, err = m.readResp(resp, err, out)
	return err
}

// readResp 把一次内部调用的结果读出来：200 解 JSON，其它状态码把对方给的错误原因带回来。
func (m *Manager) readResp(resp *http.Response, err error, out any) (int, error) {
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e errBody
		decErr := json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&e)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
		if decErr != nil || e.Error == "" {
			return resp.StatusCode, fmt.Errorf("internal call: %s", resp.Status)
		}
		return resp.StatusCode, errors.New(e.Error)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
		return resp.StatusCode, nil
	}
	err = json.NewDecoder(resp.Body).Decode(out)
	// 把剩下的读完，这条连接才能留给下一次调用用；不读完，每次内部调用都要重新拨一条 TCP。
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
	return resp.StatusCode, err
}

type errBody struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
