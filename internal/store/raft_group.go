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
	"regexp"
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
	opTouch = "touch" // 攒批的「密钥最近使用时间 + 流量统计」
	opBatch = "batch" // 同一时刻排着的几条命令合成的一条日志，见 commitQueue
	// maxBatchCommands 是一条合并日志里最多放几条命令。字节数另由 maxCommandSize 封顶。
	maxBatchCommands = 256

	applyTimeout   = 10 * time.Second
	waitLeader     = 10 * time.Second
	maxCommandSize = 8 << 20
	// 提交通道上同一时刻最多放在路上的批数，以及这些批的命令字节总数上限。满了就等最旧的一批，
	// 不然一个写入洪峰会把内存吃光。
	maxInflight      = 16
	maxInflightBytes = 32 << 20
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

// batchResult 是一条合并日志（opBatch）应用之后的结果：里面每条命令各有一份，顺序和日志里一样。
// 它只在内存里从状态机交回提交的人，不落盘、不走网络。
type batchResult struct {
	Items []*applyResult
}

// outcome 是一条排队提交的命令最后拿到的结果。
type outcome struct {
	res *applyResult
	err error
}

// pending 是排着队等提交的一条命令。ch 带缓冲：等结果的人先超时走了，提交的人也不会被堵住。
type pending struct {
	raw []byte
	ch  chan outcome
}

// committer 是主节点上的提交队列。每条 Raft 日志都要落一次盘，一条一条提交的话，
// 整个集群每秒能提交的命令数就被「一次落盘的耗时」卡死了。所以同一时刻排着的命令合成一条日志，
// 一次落盘摊到几条命令上；只有一个协程在排空队列，别的人把命令放进来等结果就行。
// 提交一批不用等上一批的结果：Raft 按提交的先后顺序应用日志，结果各自送回各自等的人。
type committer struct {
	mu     sync.Mutex
	q      []pending  // 排着等提交的命令
	busy   bool       // 已经有一个协程在排空队列
	flying []inflight // 已经提交出去、还没拿到结果的批，按提交先后排
	bytes  int        // 这些批的命令字节总数
}

// inflight 是已经提交出去、还没拿到结果的一批。done 在结果送完之后关闭。
type inflight struct {
	done chan struct{}
	size int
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
	waited  time.Duration // 最近一条日志在「等它落盘」上花了多久；只有应用协程读写，慢日志用

	// appliedCh 用来叫醒等对齐的请求：应用位置每往前走一步就关掉旧通道、换一个新的。
	// appliedWaiting 记着现在有人在等，没人等就不换通道，写路径上不白花功夫。
	appliedMu      sync.Mutex
	appliedCh      chan struct{}
	appliedWaiting atomic.Int32

	// commitCall 是正在进行的那一次「问主节点提交到哪了」，同时到的读请求共用。
	commitMu   sync.Mutex
	commitCall *commitCall

	// notifyPending 表示有人要求主节点「马上把提交位置告诉从节点」。同一时刻只做一次通知，
	// 做的过程中又来的要求并进去，见 notifyCommit。
	notifyPending atomic.Bool

	// cq 是主节点上的提交队列（见 committer）。
	cq committer

	// batched 是本机应用过的合并日志里一共有多少条命令，只用来观察合并的效果。
	batched atomic.Uint64

	// addrs 是名册里节点地址的缓存（ServerAddr）。
	addrMu sync.Mutex
	addrs  map[string]addrEntry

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
		router:    http.NewServeMux(),
		appliedCh: make(chan struct{}),
		client: &http.Client{
			Timeout: 15 * time.Second,
			// 节点之间的流量不走系统代理。空闲连接按主机留够：从节点上每个读请求都要问一次主节点、
			// 每个写请求都要转发一次，连接留少了就是不停地断开重连。
			Transport: &http.Transport{
				Proxy:                 nil,
				MaxIdleConns:          256,
				MaxIdleConnsPerHost:   128,
				IdleConnTimeout:       90 * time.Second,
				ResponseHeaderTimeout: 15 * time.Second,
			},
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
	g.sm.startCheckpoints(g.log)
	roMeta, err2 := openMeta(g.metaPath, true)
	if err2 != nil {
		err = err2
		return nil, err
	}
	g.ro.Store(roMeta)
	// 元数据库里记着「应用到了哪」。Raft 库启动时并不看它：没有快照时会把日志从第一条起重新交给状态机，
	// 状态机靠这个数认出已经做过的那些（见 applyCommand）。
	g.applied.Store(persistedApplied(g.sm))
	if g.rs, err = openRaftStore(filepath.Join(raftDir, "raft.db")); err != nil {
		return nil, err
	}
	if err = g.rs.startCheckpoints(g.log); err != nil {
		return nil, err
	}
	g.rs.slow = func(n int, d time.Duration) {
		g.log.Debug("Raft 日志落盘很慢", "entries", n, "ms", d.Milliseconds())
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

	// Raft 库自己的日志接到本程序的日志上，级别按本程序的规矩换算（见 raftLogLevel）：
	// 选举、切换主从这些过程只在 Debug 里输出，默认只看得到警告和错误。网络层只收警告以上。
	bridge := func(min hclog.Level) hclog.Logger {
		return hclog.New(&hclog.LoggerOptions{Output: slogWriter{log: o.log}, Level: min, JSONFormat: true, DisableTime: true})
	}
	g.trans = raft.NewNetworkTransportWithConfig(&raft.NetworkTransportConfig{
		Stream: g.mux, ServerAddressProvider: g, Logger: bridge(hclog.Warn),
		Timeout: 10 * time.Second, MaxPool: 3,
	})
	conf := raft.DefaultConfig()
	conf.LocalID = raft.ServerID(o.id)
	conf.Logger = bridge(hclog.Info)
	// 提交超时是主节点把「提交到哪了」捎给从节点的间隔上限（每次在 0 到它之间取随机值）。日志本体是
	// 立刻复制过去的，但从节点要等到通知才知道它已经生效。每提交完一批，notifyCommit 会马上通知一次，
	// 这个定时器只是兜底（通知没发出去、或者从节点刚回来）。库默认 50 毫秒，这里取 5 毫秒，
	// 代价是主节点对每个从节点每秒多发两百来个不带数据的小请求。
	conf.CommitTimeout = commitNotifyEvery
	if g.r, err = raft.NewRaft(conf, &metaFSM{g: g}, g.rs, g.rs, snaps, g.trans); err != nil {
		return nil, err
	}
	// 日志库有两件事要问 Raft：本机现在是不是主节点（主节点的日志不等落盘，见 raftStore.StoreLogs），
	// 以及日志落盘出错时怎么办（停掉整个节点）。
	g.rs.isLeader = func() bool { return g.r.State() == raft.Leader }
	g.rs.onFail = g.halt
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
		// 关闭时 Accept 会带着「连接已关闭」返回，是正常退出，不用记。
		if serr := g.http.Serve(&chanListener{c: g.mux.httpC, done: g.mux.done, addr: ln.Addr()}); serr != nil &&
			!errors.Is(serr, http.ErrServerClosed) && !errors.Is(serr, net.ErrClosed) {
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
	var head command
	_ = json.Unmarshal(l.Data, &head)
	t0 := time.Now()
	if head.Op == opBatch {
		res := &batchResult{}
		if err := f.g.applyBatch(l.Index, &head, res, t0); err != nil {
			// 出错返回时整个事务都没提交，每一条都算没生效；后面还没轮到的那几条编号还是空的，先补上再写错误。
			for i, item := range res.Items {
				if item == nil {
					res.Items[i] = &applyResult{}
				}
				res.Items[i].Err = &wireErr{Msg: "state machine halted"}
			}
			f.g.halt(err)
		}
		f.g.slowApply(head.Op, len(res.Items), t0)
		return res
	}
	res := &applyResult{}
	if err := f.g.applyCommand(l.Index, l.Data, res, t0); err != nil {
		res.Err = &wireErr{Msg: "state machine halted"}
		f.g.halt(err)
	}
	f.g.slowApply(head.Op, 1, t0)
	return res
}

// slowOp 是「慢操作」的门槛：状态机上的一步——应用一批日志、日志落盘、拍快照——平时都是
// 几毫秒到十几毫秒，超过它说明卡在盘上了（检查点、快照、别的进程抢盘）。不到门槛的都不记，免得刷屏。
const slowOp = 200 * time.Millisecond

// sizeMiB 是一个文件当前有多大（MiB）；文件不存在算 0。
func sizeMiB(path string) float64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return float64(st.Size()) / (1 << 20)
}

// slowApply 在这一步（应用一批日志）超过 slowOp 时记一条 Debug 日志：带上是哪个操作、等日志落盘和写数据库各用了多久，
// 以及元数据库和它的预写日志有多大（预写日志特别大，说明这一次提交顺手做了一次很大的检查点）。
// 虚拟机、容器里的磁盘偶尔停顿是常有的事，所以默认不显示，排查卡顿时把日志级别调到 debug 再看。
func (g *raftGroup) slowApply(op string, n int, t0 time.Time) {
	d := time.Since(t0)
	if d > slowOp {
		g.log.Debug("应用一批日志很慢", "op", op, "items", n, "ms", d.Milliseconds(),
			"durableMs", g.waited.Milliseconds(), "txMs", (d - g.waited).Milliseconds(),
			"walMiB", sizeMiB(g.metaPath+"-wal"), "dbMiB", sizeMiB(g.metaPath))
	}
}

// waitLogDurable 等这一条日志在本机落了盘再动状态机。主节点的日志是攒在后台写的（见 raftStore.StoreLogs）；
// 不等的话，状态机可能先记下一个断电之后日志里已经没有了的序号——重启以后这个序号会被当成「做过了」而跳过，
// 以后新的日志再用到它就被吞掉了。日志已经在盘上的（从节点、重启后的重放）这里马上就过去。
func (g *raftGroup) waitLogDurable(index uint64) error {
	if err := g.rs.waitDurable(index); err != nil {
		return fmt.Errorf("等第 %d 条日志落盘: %w", index, err)
	}
	return nil
}

// applyCommand 在一个事务里应用一条命令并记下「应用到了哪」。预期内的错误（找不到、重名、配额）
// 回滚后原样交给调用方；磁盘满、IO 错误这类说明本副本已经和别的节点对不上的错误，直接停机。
func (g *raftGroup) applyCommand(index uint64, raw []byte, res *applyResult, t0 time.Time) error {
	// 重启之后 Raft 库会把日志重新交过来（没有快照时是从第一条开始）。元数据库里已经有的那部分不能再做一遍：
	// 建密钥、累计流量这类命令做两遍结果就错了。只把「应用到了哪」往前推，让等对齐的请求放行。
	// 这里不能回头改「应用到了哪」：重放的编号都比它小，写回去反而把它拉低了，后面的重放就挡不住。
	if index <= g.applied.Load() {
		return nil
	}
	if err := g.waitLogDurable(index); err != nil {
		return err
	}
	g.waited = time.Since(t0) // 只有应用协程会走到这里，直接记在组上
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
		if err := applySingle(ctx, m, &cmd, res); err != nil {
			return err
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
		g.setApplied(index)
		return nil
	}
	res.Freed = m.freed
	g.setApplied(index)
	if g.onFree != nil && len(m.freed) > 0 {
		g.onFree(m.freed)
	}
	return nil
}

// applyOne 在开着的事务里应用一条命令，结果写进 res。返回的错要么是预期内的业务结果（调用方回滚后交给提议的人），
// 要么说明本副本已经不可信（见 fatalApply）。
func applySingle(ctx context.Context, m *sqliteMeta, cmd *command, res *applyResult) error {
	if cmd.Op == opTouch {
		return applyTouch(ctx, m, cmd.Args)
	}
	back, ret, err := applyMeta(ctx, m, cmd.Op, cmd.Args)
	if err != nil {
		return err
	}
	if back != nil {
		res.Args, _ = json.Marshal(back)
	}
	if ret != nil {
		res.Ret, _ = json.Marshal(ret)
	}
	return nil
}

// applyBatch 在一个事务里应用一条合并日志。里面某条命令出了预期内的错误（找不到、重名、配额）只回滚那一条，
// 它前后的命令照常生效；磁盘满、IO 错误、日志本身解析不了这类说明本副本已经和别的节点对不上的错误，整条回滚并停机。
func (g *raftGroup) applyBatch(index uint64, cmd *command, res *batchResult, t0 time.Time) error {
	if index <= g.applied.Load() {
		return nil
	}
	if err := g.waitLogDurable(index); err != nil {
		return err
	}
	g.waited = time.Since(t0)
	var items []json.RawMessage
	if err := json.Unmarshal(cmd.Args, &items); err != nil {
		return fmt.Errorf("Raft 日志 %d 解析不了，本副本已经不可信: %w", index, err)
	}
	if len(items) == 0 {
		return fmt.Errorf("Raft 日志 %d 是一条空的合并日志，本副本已经不可信", index)
	}
	// 先把每一条都解开再开事务：日志本身有问题的话，不能带着半截去动元数据库。
	cmds := make([]command, len(items))
	for i, raw := range items {
		if err := json.Unmarshal(raw, &cmds[i]); err != nil {
			return fmt.Errorf("Raft 日志 %d 的第 %d 条解析不了，本副本已经不可信: %w", index, i, err)
		}
	}
	m := g.sm
	ctx := context.Background()
	m.freed = nil
	res.Items = make([]*applyResult, len(items))
	for i := range res.Items {
		res.Items[i] = &applyResult{}
	}
	freedAt := make([]int, len(items)+1)
	err := m.write(ctx, func(tx *sql.Tx) error {
		m.tx = tx
		oldQ := m.q
		m.q = tx
		defer func() {
			m.tx = nil
			m.q = oldQ
		}()
		for i := range cmds {
			freedAt[i] = len(m.freed)
			m.at = cmds[i].At
			mark := len(m.freed)
			if _, err := tx.ExecContext(ctx, "SAVEPOINT cmd"); err != nil {
				return err
			}
			err := applySingle(ctx, m, &cmds[i], res.Items[i])
			if err == nil {
				_, err = tx.ExecContext(ctx, "RELEASE cmd")
				if err != nil {
					return err
				}
				continue
			}
			// 这一条没生效：只回滚它自己，它记下的「被释放的块」也不算数。
			// 回滚不了（连保存点都没了）说明整个事务已经被 SQLite 自动回滚：要把原来那个错一起带上，
			// 不然停机日志里只剩「no such savepoint」，查不出是哪条语句、什么原因。
			if _, rerr := tx.ExecContext(ctx, "ROLLBACK TO cmd"); rerr != nil {
				return fmt.Errorf("第 %d 条（%s）出错 %v 之后回滚保存点失败: %w", i, cmds[i].Op, err, rerr)
			}
			if _, rerr := tx.ExecContext(ctx, "RELEASE cmd"); rerr != nil {
				return rerr
			}
			if fatalApply(err) {
				return err
			}
			m.freed = m.freed[:mark]
			res.Items[i].Err = encodeErr(err)
		}
		freedAt[len(items)] = len(m.freed)
		_, err := tx.ExecContext(ctx, `INSERT INTO raft_state (key, value) VALUES ('applied', ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, strconv.FormatUint(index, 10))
		return err
	})
	if err != nil {
		if fatalApply(err) {
			return fmt.Errorf("状态机应用日志 %d（batch）失败，本副本已经不可信: %w", index, err)
		}
		for _, item := range res.Items {
			item.Err = encodeErr(err)
		}
		g.setApplied(index)
		return nil
	}
	for i := range res.Items {
		res.Items[i].Freed = m.freed[freedAt[i]:freedAt[i+1]]
	}
	g.setApplied(index)
	g.batched.Add(uint64(len(items)))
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

// Snapshot 不在这里复制：它在状态机线程上执行，复制期间新日志应用不了，读请求的对齐也跟着等。
// 这里只交出一个句柄，真正的复制放到 Persist 里做，那是 Raft 库另起的协程。
func (f *metaFSM) Snapshot() (raft.FSMSnapshot, error) { return &metaSnapshot{g: f.g}, nil }

type metaSnapshot struct{ g *raftGroup }

// Persist 把当前的元数据库整体复制一份（VACUUM INTO）再交给 Raft 去存。
//
// 复制是在 Raft 另起的协程里做的，这时候状态机已经又往前应用了一些，所以复制出来的内容不早于
// Raft 给这份快照标的序号。元数据库自己记着「应用到了哪」，重放已经做过的日志会被跳过
// （见 applyCommand），内容新一点不会出错；反过来内容比序号旧才会丢日志，那种情况不会出现。
//
// 复制用的是单独打开的一条连接：不占状态机的写连接，也不占读请求用的那些。
func (s *metaSnapshot) Persist(sink raft.SnapshotSink) error {
	t0 := time.Now()
	path, err := s.g.snapshot()
	if err != nil {
		sink.Cancel()
		return err
	}
	defer os.Remove(path)
	f, err := os.Open(path)
	if err != nil {
		sink.Cancel()
		return err
	}
	defer f.Close()
	copied := time.Since(t0)
	if _, err := io.Copy(sink, f); err != nil {
		sink.Cancel()
		return err
	}
	if err := sink.Close(); err != nil {
		return err
	}
	if d := time.Since(t0); d > slowOp {
		st, _ := f.Stat()
		s.g.log.Debug("拍快照很慢", "copyMs", copied.Milliseconds(), "totalMs", d.Milliseconds(), "bytes", st.Size())
	}
	return nil
}

// snapshot 把当前的元数据库整体复制一份（VACUUM INTO），返回新文件的路径，删文件由调用方负责。
func (g *raftGroup) snapshot() (string, error) {
	path := filepath.Join(g.root, "tmp", fmt.Sprintf("snap-%016x.db", time.Now().UnixNano()))
	m, err := openMetaForCopy(g.metaPath)
	if err != nil {
		return "", err
	}
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if _, err := m.db.ExecContext(ctx, `VACUUM INTO `+sqlQuote(filepath.ToSlash(path))); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func (s *metaSnapshot) Release() {}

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
		g.log.Error("从快照恢复元数据失败", "err", err)
		return fmt.Errorf("从快照恢复元数据失败: %w", err)
	}
	var sm *sqliteMeta
	if sm, err = openMeta(g.metaPath, false); err == nil {
		var roMeta *sqliteMeta
		if roMeta, err = openMeta(g.metaPath, true); err == nil {
			// 快照里记着「应用到了哪」，本机的进度跟着对齐：不然恢复之后第一次对齐会白等到下一条日志
			idx := persistedApplied(sm)
			sm.startCheckpoints(g.log)
			g.setApplied(idx)
			g.sm = sm
			g.ro.Store(roMeta)
			g.log.Info("已从快照恢复元数据", "applied", idx)
			return nil
		}
		_ = sm.Close()
	}
	g.reopenMeta()
	g.log.Error("换上快照后重新打开元数据库失败", "err", err)
	return fmt.Errorf("换上快照后重新打开元数据库失败: %w", err)
}

// persistedApplied 读出元数据库里记的「应用到了哪」。没记过（全新的库）按 0 算。
func persistedApplied(m *sqliteMeta) uint64 {
	var s string
	if err := m.q.QueryRowContext(context.Background(), `SELECT value FROM raft_state WHERE key = 'applied'`).Scan(&s); err != nil {
		return 0
	}
	idx, _ := strconv.ParseUint(s, 10, 64)
	return idx
}

// reopenMeta 在换库失败之后尽力把两条连接重新打开，别让节点带着关掉的连接继续跑。
func (g *raftGroup) reopenMeta() {
	if sm, err := openMeta(g.metaPath, false); err == nil {
		sm.startCheckpoints(g.log)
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

// applyLocal 把一条写命令交给本机的 Raft 提交，等到本机应用完才返回。命令先排进提交队列：同一时刻排着的命令
// 会合成一条日志（见 committer），并发写入时一次落盘就摊到好几条命令上；只有一个写入方时不多等。
func (g *raftGroup) applyLocal(ctx context.Context, raw []byte) (*applyResult, error) {
	p := pending{raw: raw, ch: make(chan outcome, 1)}
	g.cq.mu.Lock()
	g.cq.q = append(g.cq.q, p)
	mine := !g.cq.busy
	g.cq.busy = true
	g.cq.mu.Unlock()
	if mine {
		go g.commitQueue()
	}
	// 多数派不回音时队列那一头不会结束，这里到点按「没有主节点」处理
	limited, cancel := context.WithTimeout(ctx, applyTimeout)
	defer cancel()
	select {
	case o := <-p.ch:
		return o.res, o.err
	case <-limited.Done():
		if ctx.Err() == nil {
			return nil, ErrUnavailable
		}
		return nil, ctx.Err()
	}
}

// commitQueue 排空提交队列，同一时刻只有一个协程在做：取走这一刻排着的命令（有条数和字节数上限），
// 交给 commitAsync 提交，马上回来看队列里有没有新来的，直到排空。
//
// 以前是提交一批、等它有了结果再取下一批，一批的往返时间（主节点落盘、从节点落盘回音、应用）全串在一起：
// 并发少的时候一批只有一两条，吞吐就被卡在「每秒能跑完几个往返」上。现在最多有 maxInflight 批同时在路上，
// 等上一批回音的时间里新来的命令照样能提交；Raft 自己保序，结果不会串。
func (g *raftGroup) commitQueue() {
	// 本轮交出去的批：handed 是交出去那一刻的落盘轮次，handDone 在那一批有了结果时关闭。
	var handed uint64
	var handDone <-chan struct{}
	for {
		g.cq.mu.Lock()
		// 路上的批次满了：等最旧的一批。等的时候新来的命令只是排队，不会没人管。
		var wait chan struct{}
		if len(g.cq.flying) >= maxInflight || g.cq.bytes >= maxInflightBytes {
			wait = g.cq.flying[0].done
		}
		if wait != nil {
			g.cq.mu.Unlock()
			<-wait
			continue
		}
		if handDone != nil {
			// 上一批的日志还没落完盘：等它落完再排下一批。反正 Raft 落盘是一批一批排队的，现在交出去也得排在后面；
			// 等的这一会儿里到的命令会并进下一批，三个节点就都少落一次盘。落盘快的机器上这里几乎不等。
			// 那一批没落盘就失败了（比如丢了主节点身份）就不用等了。
			if ch := g.rs.afterPersist(handed); ch != nil {
				g.cq.mu.Unlock()
				select {
				case <-ch:
				case <-handDone:
				}
				continue
			}
		}
		n, size := 0, 0
		for n < len(g.cq.q) && n < maxBatchCommands {
			// 头一条不管多大都带上：不然超大的命令会永远排在队首
			if n > 0 && size+len(g.cq.q[n].raw) > maxCommandSize {
				break
			}
			size += len(g.cq.q[n].raw)
			n++
		}
		if n == 0 {
			g.cq.busy = false
			g.cq.mu.Unlock()
			return
		}
		q := g.cq.q[:n]
		g.cq.q = g.cq.q[n:]
		handed = g.rs.persistSeq.Load()
		handDone = g.commitAsync(q, size)
		g.cq.mu.Unlock()
	}
}

// commitAsync 把一批命令提交出去，另起协程等结果、送结果；调用之后立刻返回，返回的通道在这一批有了结果后关闭。
// 调用时要持着 g.cq.mu。
func (g *raftGroup) commitAsync(q []pending, size int) <-chan struct{} {
	fl := inflight{done: make(chan struct{}), size: size}
	g.cq.flying = append(g.cq.flying, fl)
	g.cq.bytes += size
	go func() {
		results, err := g.commit(q)
		g.notifyCommit()
		for i := range q {
			var o outcome
			if err != nil {
				o.err = err
			} else {
				o.res = results[i]
			}
			q[i].ch <- o
		}
		g.cq.mu.Lock()
		for i := range g.cq.flying {
			if g.cq.flying[i].done == fl.done {
				g.cq.flying = append(g.cq.flying[:i], g.cq.flying[i+1:]...)
				g.cq.bytes -= size
				break
			}
		}
		g.cq.mu.Unlock()
		// 最后才关：等在 done 上的人醒来时，这一批已经从路上撤掉。
		close(fl.done)
	}()
	return fl.done
}

// commit 把排到的命令提交成一条日志，拿回每条命令各自的结果。只有一条就原样提交，日志的格式和以前一样；
// 有几条就装进一条 opBatch 日志。
func (g *raftGroup) commit(q []pending) ([]*applyResult, error) {
	raw, err := q[0].raw, error(nil)
	if len(q) > 1 {
		items := make([]json.RawMessage, len(q))
		for i := range q {
			items[i] = q[i].raw
		}
		args, merr := json.Marshal(items)
		err = merr
		if err == nil {
			raw, err = json.Marshal(command{Op: opBatch, At: now(), Args: args})
		}
	}
	if err != nil {
		return nil, err
	}
	fut := g.r.Apply(raw, applyTimeout)
	if err := fut.Error(); err != nil {
		return nil, unavailable(err)
	}
	switch res := fut.Response().(type) {
	case *applyResult:
		return []*applyResult{res}, nil
	case *batchResult:
		if len(res.Items) == len(q) {
			return res.Items, nil
		}
	}
	return nil, errors.New("raft: apply returned no result")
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

// Barrier 等本机追上主节点已经提交的日志，保证在从节点上读到的不会比客户端刚写完的旧。
// 在主节点上什么都不用做；联系不上主节点就放行，调用方照常读本机已有的数据。
func (g *raftGroup) Barrier(ctx context.Context) error {
	if g.isLeader() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	target, err := g.leaderCommit(ctx)
	if err != nil {
		return err
	}
	return g.waitApplied(ctx, target)
}

// setApplied 记下本机应用到了哪，并叫醒所有在等对齐的请求。
func (g *raftGroup) setApplied(index uint64) {
	g.applied.Store(index)
	if g.appliedWaiting.Load() == 0 {
		return
	}
	g.appliedMu.Lock()
	close(g.appliedCh)
	g.appliedCh = make(chan struct{})
	g.appliedMu.Unlock()
}

// waitApplied 等本机应用到 index 或之后。靠应用线程换通道来叫醒，不轮询。
func (g *raftGroup) waitApplied(ctx context.Context, index uint64) error {
	for {
		g.appliedMu.Lock()
		ch := g.appliedCh
		if g.applied.Load() >= index {
			g.appliedMu.Unlock()
			return nil
		}
		g.appliedWaiting.Add(1)
		g.appliedMu.Unlock()
		// 报上名之后再核一遍：应用线程可能刚好在报名之前看了一眼「没人在等」就没换通道。
		if g.applied.Load() >= index {
			g.appliedWaiting.Add(-1)
			return nil
		}
		var err error
		select {
		case <-ch:
		case <-ctx.Done():
			err = ctx.Err()
		}
		g.appliedWaiting.Add(-1)
		if err != nil {
			return err
		}
	}
}

// commitCall 是一次「问主节点提交到哪了」。读请求每个都要对齐一次，高并发时各问各的，
// 从节点到主节点之间就全是重复的小请求；同时到的请求共用一次询问。
type commitCall struct {
	done  chan struct{}
	index uint64
	err   error
}

type addrEntry struct {
	addr string
	at   time.Time
}

func (c *commitCall) finish(index uint64, err error) {
	c.index, c.err = index, err
	close(c.done)
}

// result 等这次询问结束并取结果；等的人自己超时或被取消就带着自己的原因返回。
func (c *commitCall) result(ctx context.Context) (uint64, error) {
	select {
	case <-c.done:
		return c.index, c.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// leaderCommit 问主节点现在提交到哪了。
//
// 分两步：到的时候要是已经有一次询问在路上，先等它结束，但不用它的结果——它出发在我到之前，
// 可能还没算上我来之前那一刻刚提交的写，拿它当对齐目标会读到旧数据。然后再发起（或搭上）
// 一次新的，这一次出发在我到之后，结果才作数。
func (g *raftGroup) leaderCommit(ctx context.Context) (uint64, error) {
	g.commitMu.Lock()
	first := g.commitCall
	g.commitMu.Unlock()
	if first != nil {
		_, _ = first.result(ctx)
	}

	g.commitMu.Lock()
	c := g.commitCall
	mine := c == nil
	if mine {
		c = &commitCall{done: make(chan struct{})}
		g.commitCall = c
	}
	g.commitMu.Unlock()
	if !mine {
		return c.result(ctx)
	}
	index, err := g.fetchCommit(ctx)
	g.commitMu.Lock()
	g.commitCall = nil
	g.commitMu.Unlock()
	c.finish(index, err)
	return index, err
}

// fetchCommit 向主节点要它当前的提交位置。超时自己带，不跟着发起人那个请求走：
// 发起人的连接断了，共用这次询问的其它请求不该跟着失败。
func (g *raftGroup) fetchCommit(ctx context.Context) (uint64, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	addr, ok := g.leaderAddr()
	if !ok {
		addr, ok = g.bootstrap, g.bootstrap != ""
	}
	if !ok {
		return 0, ErrUnavailable
	}
	var body struct {
		Index uint64 `json:"index"`
	}
	if err := g.get(ctx, addr, "/v1/cluster/commit", &body); err != nil {
		return 0, err
	}
	return body.Index, nil
}

// handleCommit 报出本机已知的提交位置。
func (g *raftGroup) handleCommit(w http.ResponseWriter, _ *http.Request) {
	// 来问的都是从节点上等着对齐的读请求：顺手把最新的提交位置送过去，省得它回去等下一轮定时器。
	g.notifyCommit()
	writeJSON(w, http.StatusOK, struct {
		Index uint64 `json:"index"`
	}{Index: max(g.r.CommitIndex(), g.r.AppliedIndex())})
}

// notifyCommit 让主节点马上把「提交到哪了」告诉从节点。
//
// 日志一写进来就复制给从节点了，但从节点要等主节点说了「这条已经生效」才能应用，读请求才看得到。
// Raft 库只在两个时机捎这句话：有新日志要发的时候，和每隔 commitNotifyEvery 的定时器。定时器是兜底，
// 不是及时通知：从节点上的读请求紧跟在一次写入之后，就得干等下一轮。
//
// 这里借库里现成的「确认自己还是主节点」（VerifyLeader）：它会让每个从节点的复制协程立刻发一轮请求，
// 请求里带着最新的提交位置。一次通知对所有从节点都有效，所以同时只做一次，做的过程中又来的要求并进去，
// 等这一次结束再做一次。主节点凑不齐多数派时这一次会一直等下去，通知就停了：读请求照旧可以等定时器，
// 从节点回来之后自动接上。
func (g *raftGroup) notifyCommit() {
	if g.r == nil || g.r.State() != raft.Leader {
		return
	}
	if !g.notifyPending.CompareAndSwap(false, true) {
		return
	}
	go func() {
		for g.notifyPending.CompareAndSwap(true, false) {
			if len(g.r.GetConfiguration().Configuration().Servers) > 1 {
				_ = g.r.VerifyLeader().Error()
			}
		}
	}()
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

// addrCacheTTL 是节点地址的缓存时间。Raft 每次拨号前、从节点每次找主节点时都要解析地址，
// 名册在元数据库里，每问一次查一次库不划算；节点换地址后最多这么久生效。
const addrCacheTTL = 2 * time.Second

// commitNotifyEvery 是主节点「兜底」通知从节点「提交到哪了」的间隔上限，见 newRaftGroup 里的说明。
const commitNotifyEvery = 5 * time.Millisecond

// ServerAddr 按名册解析节点地址。节点换了 IP 之后不用改配置。
func (g *raftGroup) ServerAddr(id raft.ServerID) (raft.ServerAddress, error) {
	// 自己这一号不用查名册：空白节点第一次启动时自己还没登记进名册，Raft 已经在找自己的地址了。
	// 查不到它也会退回用拨号地址，只是每次都在日志里告警一回。自己的对外地址是定好的，直接给。
	if string(id) == g.id && g.advert != "" {
		return raft.ServerAddress(g.advert), nil
	}
	if addr := g.cachedAddr(string(id)); addr != "" {
		return raft.ServerAddress(addr), nil
	}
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
	g.cacheAddr(string(id), addr)
	return raft.ServerAddress(addr), nil
}

func (g *raftGroup) cachedAddr(id string) string {
	g.addrMu.Lock()
	defer g.addrMu.Unlock()
	e, ok := g.addrs[id]
	if !ok || time.Since(e.at) > addrCacheTTL {
		return ""
	}
	return e.addr
}

func (g *raftGroup) cacheAddr(id, addr string) {
	g.addrMu.Lock()
	if g.addrs == nil {
		g.addrs = make(map[string]addrEntry)
	}
	g.addrs[id] = addrEntry{addr: addr, at: time.Now()}
	g.addrMu.Unlock()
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

// slogWriter 把 hclog（Raft 库用的日志接口）的输出接到本程序的日志上。
// hclog 一条日志写成一行 JSON，这里拆开再按本程序的级别记：时间和格式只由本程序的日志器决定一次。
type slogWriter struct {
	log *slog.Logger
}

func (w slogWriter) Write(p []byte) (int, error) {
	msg, level, pairs, err := parseHclog(p)
	if err != nil {
		w.log.Warn("Raft 库的日志不是一行 JSON", "line", strings.TrimRight(string(p), "\r\n"))
		return len(p), nil
	}
	// 消息里留了占位符的，把库塞在键值对里的参数按顺序填回去，读起来才是一句完整的话；填过的不再单独带出来。
	msg, pairs = fillPlaceholders(msg, pairs)
	args := make([]any, 0, 2*len(pairs))
	for _, kv := range pairs {
		args = append(args, kv.key, kv.val)
	}
	w.log.Log(context.Background(), raftLogLevel(level, msg), msg, args...)
	return len(p), nil
}

// hclogPair 是 Raft 库的一条日志里带的一对键值。
type hclogPair struct {
	key string
	val any
}

// parseHclog 拆开 hclog 写出的一行 JSON：消息（@message）、级别（@level）和其余的键值对，键值对保持原来的顺序。
func parseHclog(p []byte) (msg, level string, pairs []hclogPair, err error) {
	dec := json.NewDecoder(bytes.NewReader(p))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		if err != nil {
			return "", "", nil, err
		}
		return "", "", nil, errors.New("不是 JSON 对象")
	}
	for dec.More() {
		// 对象的键要用 Token 读：进了逐个记号的模式，再对它用 Decode 会报「不在值的开头」。
		tok, err := dec.Token()
		if err != nil {
			return "", "", nil, err
		}
		key, _ := tok.(string)
		var val any
		if err := dec.Decode(&val); err != nil {
			return "", "", nil, err
		}
		switch key {
		case "@message":
			msg, _ = val.(string)
		case "@level":
			level, _ = val.(string)
		default:
			if !strings.HasPrefix(key, "@") {
				pairs = append(pairs, hclogPair{key, val})
			}
		}
	}
	if msg == "" && level == "" {
		return "", "", nil, errors.New("里面没有消息和级别")
	}
	return msg, level, pairs, nil
}

// placeholder 匹配 Raft 库在消息里留的占位符（%s、%d、%v、%q）。
var placeholder = regexp.MustCompile(`%[sdvq]`)

// fillPlaceholders 把消息里的占位符依次换成库带来的参数，返回填好的消息和没用到的键值对。
// hclog 不替库填占位符，而是把参数塞进键值对里：一个参数自成一对（键和值是同一个内容），
// 或者前一个参数当键、后一个当值凑成一对。这两种形状才认；对不上就原样留着，宁可不好看也不填错。
func fillPlaceholders(msg string, pairs []hclogPair) (string, []hclogPair) {
	var values []any
	switch n := len(placeholder.FindAllStringIndex(msg, -1)); {
	case n == 0:
		return msg, pairs
	case n == len(pairs):
		for _, kv := range pairs {
			values = append(values, kv.val)
		}
	case n == 2*len(pairs):
		for _, kv := range pairs {
			values = append(values, kv.key, kv.val)
		}
	default:
		return msg, pairs
	}
	i := 0
	msg = placeholder.ReplaceAllStringFunc(msg, func(string) string {
		v, _ := values[i].(string)
		i++
		return v
	})
	return msg, nil
}

// raftLogLevel 把 Raft 库的日志级别换成本程序的。库里的「信息」说的是启动、选举、切换主从这类过程，
// 对使用者是内部细节，记到 Debug（默认的 Info 级别下不显示）；警告和错误原样保留。
// 例外是「心跳超时，开始选举」：节点每次启动、还没听到主节点的心跳时都会报这一条，单节点集群更是每次都有，
// 它是正常流程，也记到 Debug。
func raftLogLevel(level, msg string) slog.Level {
	switch {
	case strings.EqualFold(level, "error"):
		return slog.LevelError
	case strings.EqualFold(level, "warn"):
		if strings.HasPrefix(msg, "heartbeat timeout reached, starting election") {
			return slog.LevelDebug
		}
		return slog.LevelWarn
	}
	return slog.LevelDebug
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
