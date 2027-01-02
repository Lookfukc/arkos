package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/objmeta"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
	"github.com/Lookfukc/arkos/internal/volume"
)

// Options 是打开存储核心的参数。
type Options struct {
	NodeID    string // 本机在集群里的名字：3 到 32 位，小写字母、数字、连字符
	Listen    string // 内部端口（节点之间来往）的监听地址
	Advertise string // 别的节点访问本机内部端口用的 host:port；空则自动探测
	Secret    string // 内部端口的口令，全集群一样
	Peers     []Peer // 第一次启动时一起建群的初始成员
	Join      string // 要加入的集群里任意一个节点的内部地址
	Replicas  int    // 目标副本数：分区和数据卷各存几份，1 到 3；0 表示 2
	Version   string
	// MemTableBytes 是元数据库内存表的大小；0 用默认的 64 MiB。
	MemTableBytes int64
	// MinFreePercent 是数据目录所在磁盘的剩余空间下限（百分比）：低于它时本机拒绝新写入；0 表示不限制。
	MinFreePercent int
	// DiskStats 取数据目录所在盘的容量和剩余空间；不设就用系统的。测试里换成不用真盘的。
	DiskStats func(path string) (total, free int64, err error)
}

// Peer 是第一次启动时一起建群的一个成员。
type Peer struct{ ID, Addr string }

// storageFormat 是数据目录和节点之间协议的格式版本。它写在数据目录的标记文件里（文件名和内容都带版本号），
// 节点入群时也要和集群比对：集群里所有节点用的必须是同一个格式版本。
const (
	storageFormat = 2
	markerFile    = "arkos.v2"
	markerText    = "arkos storage format v2\n"
	markerPrefix  = "arkos.v"
)

// Engine 是存储核心。上层只认 Engine 和 Meta：不碰 Raft，不碰卷。
//
//	元数据  按键的范围分成若干分区，每个分区一个 Raft 组，状态机是 Pebble（都在 <数据目录>/engine 里）。
//	数据    只追加的卷，在 <数据目录>/vols 里。
//	内部端口  节点之间用：所有分区的 Raft 和 HTTP 跑在同一个端口上。
type Engine struct {
	dir, id, adv, join, version string
	seed                        string            // 还不知道名册时先找它：加入地址，或者初始成员里排最前的那个
	peerAddrs                   map[string]string // 初始成员的地址表：建群选主之前名册还是空的，靠它兜底
	log                         *slog.Logger
	m                           *shard.Manager
	vols                        *volume.Store
	Meta                        Meta

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	lock   *dirLock

	replicas atomic.Int64
	// replicasSet 为真表示目标副本数是指定的（启动参数给了，或者在控制台设过），不再跟着节点数变；见 loadReplicas。
	replicasSet atomic.Bool
	diskTotal   atomic.Int64
	diskFree    atomic.Int64
	// minFree 是磁盘剩余空间下限（百分比），0 表示不限制。
	// diskLow 记着本机此刻是不是正处在「空间不足、拒写」的状态，只在状态变化的那一刻记日志。
	minFree int
	diskLow atomic.Bool
	// movedWait 是状态机回「归别的分区管了」之后最多重试多久；超过就回 ErrSplitting。打开之后不再变。
	movedWait time.Duration
	// diskStat 取数据目录所在盘的容量和剩余空间；打开之后不再变。
	diskStat func(path string) (total, free int64, err error)

	// shards 是根分区里登记的对象分区，按起点排好；shardsAt 是它刷新的时刻。
	// shardsFresh 为真时缓存不算数，下一次刷新要先对齐再读（见 forgetShards）。
	smu         sync.Mutex
	shards      []model.Shard
	shardsAt    time.Time
	shardsFresh bool
	// tab 是上一次读到的卷表（卷号 → 记录）和读到的时刻：往卷里追加、把数据段登记进元数据之前要看卷的状态（见 fence.go）。
	// tabNew 是读完那一份之后本机又建的卷，下一次读到的里面可能还没有它们。归 tabmu 管。
	tabmu  sync.Mutex
	tab    map[string]model.Volume
	tabAt  time.Time
	tabNew map[string]model.Volume
	// wake 请控制循环马上跑一轮（容量 1，重复触发只算一次）。
	wake chan struct{}

	// TouchKey / RecordTraffic 每个 S3 请求都会调：只在本地攒着，隔几秒合成一条命令提交。
	tmu     sync.Mutex
	touches map[string]time.Time
	traffic map[string]*TrafficBucket
	// trafficBy 是按「小时 · 桶 · 操作」分开的那一份，报表用。
	trafficBy map[string]*model.TrafficDetail
	timer     *time.Timer

	// 写卷：本机现在往里写的那个卷和它的副本地址。换卷的时候才换。
	wmu   sync.Mutex
	wvol  *volume.Vol
	wreps []string
	// voter 说明本机在根分区里有没有投票权：初始成员（最多三个）有，后来加入的没有。
	voter bool

	// voidq 是等着作废的数据段（各节点收到同一条日志后各自作废自己那一份，这里是发起方补发的一次通知）。
	voidq chan []model.Run
	// seals 是等着封口的卷（写失败、写满了：写路径上先记下来，控制循环去改记录）。
	seals map[string]bool
	semu  sync.Mutex
	// idx 是各卷的索引文件：每写一块记一行「谁的数据、在哪」，压实的时候靠它反查。
	imu sync.Mutex
	idx map[string]*os.File
	// inflight 是在途的写入各占了哪些卷（卷号 → 还没结束的写入数）。压实一个封口的卷之前要看它是 0：
	// 一次还没提交元数据的长上传，前面几块可能已经落在一个刚封口的卷里了。
	fmu      sync.Mutex
	inflight map[string]int
	// badv 是主副本报告过「有副本跟不上」的卷，控制循环要给它们换副本。
	bmu  sync.Mutex
	badv map[string]bool
	// started 是本机这一次启动的时刻。
	started time.Time
	// tick 记着几件不用每轮做的事（放弃过期的上传、压实、分裂……）上一次是什么时候做的。
	// 归 tickmu 管：心跳循环里也会问它（见 beat），不能去等控制循环的锁。
	tickmu sync.Mutex
	tick   map[string]time.Time
	// lag 记着哪些卷本机这一份比主副本短、是从什么时候看到的（见 checkTail）。归 lmu 管：
	// 心跳要读它，不能跟着控制循环的其它状态一起被锁住。
	lmu      sync.Mutex
	lag      map[string]time.Time
	watching map[string]bool // 哪些卷正有 watchTail 在核对，同一个卷同时只看一回
	// noQuorum 记着哪些分区刚刚确认过「副本凑不够多数派，选不出主节点」、是什么时候确认的，
	// 这之后一会儿之内的读写直接回「暂时不可用」（见 rpc.go 的 minorityMemo）。归 minmu 管。
	minmu    sync.Mutex
	noQuorum map[uint64]time.Time
	// measured 记着上一次量各个分区大小时它的 Churn 是多少：量一次要把整个分区读一遍，
	// 得靠它知道「自上次量过之后又写进来了多少」，够多了才再量（见 splitShards）。归 cmu 管。
	measured map[string]int64
	// fresh 记着刚分裂出来的分区：表里它的大小还是切之前的（左半是整个分区的，右半是 0）。
	// 等本机把它切开之后先量一遍，不看写入量也不到点（见 splitShards）。归 cmu 管。
	fresh map[string]bool
	// seen 是上一轮名册里各节点的状态（离线、回来要记日志，见 noteNodeChanges）。归 cmu 管。
	seen map[string]string
	// reach 记着本机起来的时候挨个探名册里的节点，哪些连得上（见 probePeers）；probed 说明探完了。
	// 归 lmu 管：是心跳循环写的。probeStarted 保证只探一回，它自己是原子的。
	reach        map[string]bool
	probed       bool
	probeStarted atomic.Bool
	// cmu 管控制循环自己的那几样（measured、fresh、seen、left、copying）。心跳循环不去拿它：
	// 控制循环被一件慢事卡住的时候，心跳还要照常发出去。
	cmu sync.Mutex
	// left 记着哪些卷的名单里已经没有本机、是从什么时候看到的（留一会儿再删本机那一份，见 localDuties）。
	// copying 是此刻正在后台拷的卷（一个卷同时只拷一份）。都归 cmu 管。
	left    map[string]time.Time
	copying map[string]bool
	// measuring 说明此刻有一个分区正在被量大小（一次只量一个：量要把整个分区读一遍）。
	measuring atomic.Bool
	// compacting 是此刻正在被压实的卷（一个节点一次只压一个）。
	compmu     sync.Mutex
	compacting map[string]bool
	// idle 记着每个还在写的卷上回看到本机这份是多长、从什么时候起就没再长过（见 sealIdleVolumes）。归 idmu 管。
	idmu sync.Mutex
	idle map[string]idleMark
	// leaving 说明本机正在被移出集群（或者已经移出）：不再接新的写入。
	leaving atomic.Bool
	// joined 说明本机已经在名册里（入群之后才去读设置里的目标副本数）。beatMu 让两头来的心跳一拍一拍地来。
	joined atomic.Bool
	// passes 是控制循环走到现在的次数（测试用它确认循环真的被卡住了）。
	passes atomic.Int64
	beatMu sync.Mutex
	// repairTurn 是这一轮补分区副本从名单里第几个开始（每轮往后挪一位，见 repairShards）。只有控制循环碰它。
	repairTurn int
	// removed 在本机发现自己已经被移出集群时关上，进程据此退出（见 Removed / Retire）。
	removed     chan struct{}
	removedOnce sync.Once
}

// Open 打开数据目录：目录锁、引擎、日志库、内部端口、根分区的组，并把心跳和控制循环跑起来。
// 之后调 Run 等到该退出的那一刻，调 Close 收干净。
func Open(dir string, o Options, log *slog.Logger) (*Engine, error) {
	if log == nil {
		log = slog.Default()
	}
	if o.Listen == "" {
		// 单机用不着别的节点来连：内部端口随便挑一个本机回环地址上的空闲端口。
		o.Listen = "127.0.0.1:0"
	}
	if o.Secret == "" {
		// 没配口令就现生成一个：这个进程活着的时候有效。
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		o.Secret = hex.EncodeToString(b)
	}
	needName := o.NodeID == ""
	rep := o.Replicas
	if rep == 0 {
		// 没指定：按建群时的节点数定（单机 1 份、多节点 2 份），以后跟着名册变，见 syncReplicas。
		rep = autoReplicas(len(o.Peers))
	}
	if rep < 1 || rep > 3 {
		return nil, fmt.Errorf("目标副本数只能是 1 到 3，现在是 %d", rep)
	}
	seen := map[string]bool{}
	for _, p := range o.Peers {
		if !model.ValidNodeID(p.ID) || p.Addr == "" {
			return nil, fmt.Errorf("初始成员 %s 的写法不对", p.ID)
		}
		if seen[p.ID] {
			return nil, fmt.Errorf("初始成员 %s 出现了两次", p.ID)
		}
		seen[p.ID] = true
	}

	lock, err := lockDir(dir)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*Engine, error) {
		lock.Close()
		return nil, err
	}
	if err := checkLayout(dir); err != nil {
		return fail(err)
	}
	if needName {
		// 单机不配节点名：替它起一个，记在数据目录里。
		var err error
		if o.NodeID, err = defaultNodeID(dir); err != nil {
			return fail(err)
		}
	}
	if !model.ValidNodeID(o.NodeID) {
		return fail(fmt.Errorf("节点名 %q 不合法：3 到 32 位，只能用小写字母、数字和连字符，开头是字母或数字", o.NodeID))
	}
	if o.MinFreePercent < 0 || o.MinFreePercent > 95 {
		return fail(fmt.Errorf("磁盘剩余空间下限 %d%% 不合法：取值范围是 0–95", o.MinFreePercent))
	}

	e := &Engine{
		dir: dir, id: o.NodeID, adv: o.Advertise, join: o.Join, version: o.Version, log: log, lock: lock, minFree: o.MinFreePercent,
		wake: make(chan struct{}, 1), touches: map[string]time.Time{}, traffic: map[string]*TrafficBucket{}, trafficBy: map[string]*model.TrafficDetail{},
		peerAddrs: map[string]string{},
		voidq:     make(chan []model.Run, 1024), seals: map[string]bool{}, idx: map[string]*os.File{},
		inflight: map[string]int{}, badv: map[string]bool{}, started: time.Now(),
		removed: make(chan struct{}), diskStat: diskStats, movedWait: waitShard,
	}
	if o.DiskStats != nil {
		e.diskStat = o.DiskStats
	}
	e.ctx, e.cancel = context.WithCancel(context.Background())
	e.replicas.Store(int64(rep))
	if o.Replicas != 0 {
		e.replicasSet.Store(true) // 指定了就按指定的来，不跟着节点数变
	}

	peers := make([]shard.InitialPeer, 0, len(o.Peers))
	for _, p := range o.Peers {
		peers = append(peers, shard.InitialPeer{ID: p.ID, Addr: p.Addr})
		e.peerAddrs[p.ID] = p.Addr
	}
	e.seed = o.Join
	if e.seed == "" && len(peers) > 0 {
		e.seed = peers[0].Addr
	}
	// 初始成员里排在前三个的是根分区的投票副本；再往后的和后来加入的一样，只存一份、不投票。
	for i, p := range peers {
		if p.ID == e.id {
			e.voter = i < 3
		}
	}
	if len(peers) == 0 && o.Join == "" {
		e.voter = true
	}
	// 卷要挂在内部端口上，内部端口又是分区管理器开的：所以先建卷（鉴权函数晚一点才被调用），再开管理器。
	e.vols, err = volume.Open(filepath.Join(dir, "vols"), e.id, log,
		func(r *http.Request) { e.m.Sign(r) },
		func(vol, addr string) { e.onBadReplica(vol, addr) })
	if err != nil {
		return fail(err)
	}
	e.m, err = shard.Open(shard.Options{
		ID: e.id, Listen: o.Listen, Advert: o.Advertise, Token: o.Secret, Root: dir,
		Peers: peers, Join: o.Join, Log: log, MemTableBytes: o.MemTableBytes,
		ReplicasOf:   e.replicasOf,
		ResolveNode:  e.resolveNode,
		UnknownShard: func() { e.poke() }, // 别的节点给本机还没打开的分区发来了连接：马上去看名单
		Routes: func(m *shard.Manager) {
			// 内部端口只收 TLS 连接：卷发给别的节点的请求也要走 TLS。这时还没有对外发过请求。
			e.vols.UseTLS(m.TLSClientConfig())
			e.vols.Register(m.Handle)
			m.Handle("POST /v1/store/read", e.handleRead)
			m.Handle("POST /v1/store/join", e.handleJoin)
		},
	})
	if err != nil {
		e.vols.Close()
		return fail(err)
	}
	e.m.RegisterApplier(model.ShardRoot, &rootApplier{Applier: root.NewApplier(), poke: e.poke})
	oa := objmeta.NewApplier(log)
	oa.Split = func(uint64, []byte, []byte) { e.poke() } // 新的分区按根分区里登记的名单打开，见 reconcileShards
	e.m.RegisterApplier(model.ShardObject, oa)
	// 没有初始成员、也不是来加入的：本机自己建群。配了初始成员的大家一起建；来加入的等主节点把自己加进去。
	if err := e.m.Start(len(peers) == 0 && o.Join == ""); err != nil {
		e.vols.Close()
		return fail(err)
	}
	e.Meta = &meta{e: e}
	e.vols.SetSelf(e.m.Addr())
	e.refreshDisk()
	// 心跳、控制循环、入群、作废通知从现在就开始跑（单机也要靠它们建第一个分区），到 Close 才停。
	e.wg.Add(3)
	go func() { defer e.wg.Done(); e.housekeeping(e.ctx) }()
	go func() { defer e.wg.Done(); e.liveness(e.ctx) }()
	go func() { defer e.wg.Done(); e.voidLoop(e.ctx) }()
	return e, nil
}

// checkLayout 认数据目录：旧版的、别的格式版本的、已经被移出集群的都不收；第一次使用的目录写上格式标记。
func checkLayout(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, removedFile)); err == nil {
		return fmt.Errorf("%s 是一个已经被移出集群的节点的数据目录（里面的数据已经清掉了）：要让它重新加入集群，先把这个目录删掉或换一个空目录", dir)
	}
	for _, old := range []string{"node.json", "arkos.db", "objects", "uploads", "chunks", "meta.db"} {
		if _, err := os.Stat(filepath.Join(dir, old)); err == nil {
			return fmt.Errorf("%s 是旧版 arkos 的数据目录：这一版换了存储结构，不读旧数据，请换一个空目录", dir)
		}
	}
	marker := filepath.Join(dir, markerFile)
	data, err := os.ReadFile(marker)
	switch {
	case err == nil:
		if string(data) != markerText {
			return fmt.Errorf("%s 里 %s 的内容不对（%q），不是完整的 v%d 格式标记：请从备份恢复这个目录，或者换一个空目录", dir, markerFile, strings.TrimSpace(string(data)), storageFormat)
		}
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	// 本版的标记不在。别的格式版本做过的目录不能接着用：那些文件这个版本读不了，接着写会把两种格式混在一起。
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if name := ent.Name(); !ent.IsDir() && strings.HasPrefix(name, markerPrefix) {
			return fmt.Errorf("%s 是 arkos %s 格式的数据目录：这个版本读写的是 %s 格式，请换用对应的版本，或者换一个空目录", dir, strings.TrimPrefix(name, markerPrefix), markerFile)
		}
	}
	return writeMarker(dir, marker)
}

// writeMarker 给第一次使用的数据目录写格式标记：落盘之后再读回来核对一遍。
func writeMarker(dir, marker string) error {
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(markerText)
	if serr := f.Sync(); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("写数据目录的格式标记 %s: %w", marker, werr)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync() // 有的系统上目录不能刷盘，这一步尽力而为
		_ = d.Close()
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != markerText {
		return fmt.Errorf("数据目录 %s 的格式标记写上去之后读回来不对（%q, %v）：请换一个空目录", dir, strings.TrimSpace(string(data)), err)
	}
	return nil
}

// Run 等到 ctx 结束：后台的事在 Open 里就已经开始跑了，ctx 一结束（进程要退了）就跟着停，Run 才返回。
// 进程退出之前还要调 Close 把它们收干净。
func (e *Engine) Run(ctx context.Context) {
	<-ctx.Done()
	e.cancel()
}

// Close 提交攒下的统计，关掉分区、卷和目录锁。
func (e *Engine) Close() error {
	e.cancel()
	e.wg.Wait()
	if e.Meta != nil {
		_ = e.Meta.Close()
	}
	var err error
	if e.m != nil {
		err = e.m.Close()
	}
	if e.vols != nil {
		if cerr := e.vols.Close(); err == nil {
			err = cerr
		}
	}
	e.closeIndexes()
	e.lock.Close()
	return err
}

func (e *Engine) Dir() string          { return e.dir }
func (e *Engine) NodeID() string       { return e.id }
func (e *Engine) InternalAddr() string { return e.m.Addr() }
func (e *Engine) Replicas() int        { return int(e.replicas.Load()) }
func (e *Engine) IsLeader() bool       { return e.rootLeader() == e.id }

// rootLeader 给出根分区的主节点是谁；现在没有就返回空串。
func (e *Engine) rootLeader() string {
	g := e.m.Group(shard.Root)
	if g == nil {
		return ""
	}
	return g.Leader()
}

// Barrier 让这个请求后面的读不再逐个对齐：在这里把根分区对齐一次。
func (e *Engine) Barrier(ctx context.Context) context.Context { return e.m.Barrier(ctx, shard.Root) }

func (e *Engine) poke() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) refreshDisk() {
	total, free, err := e.diskStat(e.dir)
	if err != nil {
		// 查不到就按「不知道」记：下游据此不再拿旧数字判断剩余空间够不够。
		e.diskTotal.Store(0)
		e.diskFree.Store(0)
		return
	}
	e.diskTotal.Store(total)
	e.diskFree.Store(free)
}

// readyWait 是就绪检查最多等多久：刚启动、刚换主节点时，追上主节点提交的日志要一点时间。
const readyWait = 2 * time.Second

// Ready 报告本机现在能不能对外服务：根分区有主节点，并且本机已经追上它提交的日志。
// 给就绪检查用（/readyz）；/healthz 只说明进程还在，不查这个。
func (e *Engine) Ready(ctx context.Context) bool {
	g := e.m.Group(shard.Root)
	if g == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, readyWait)
	defer cancel()
	return g.Aligned(ctx)
}

// diskNear 是「离下限这么近就现查一次」的余量（百分比）：剩余空间每一拍心跳才更新一次，
// 贴着下限写入时现查，免得一拍之内写过了头。
const diskNear = 2

// checkDiskRoom 在接收新写入之前看本机数据目录所在盘的剩余空间，低于下限（见 Options.MinFreePercent）就拒绝。
// 查不到盘的容量时不拦。
func (e *Engine) checkDiskRoom() error {
	if e.minFree <= 0 {
		return nil
	}
	total, free := e.diskTotal.Load(), e.diskFree.Load()
	if total <= 0 || diskBelow(total, free, e.minFree+diskNear) {
		e.refreshDisk()
		total, free = e.diskTotal.Load(), e.diskFree.Load()
	}
	low := total > 0 && diskBelow(total, free, e.minFree)
	e.noteDiskLow(low)
	if low {
		return model.ErrDiskLow
	}
	return nil
}

// diskBelow 报告剩余空间是不是不到容量的 percent。
func diskBelow(total, free int64, percent int) bool {
	return free*100 < total*int64(percent)
}

// noteDiskLow 在开始拒写、停止拒写这两个时刻各记一条日志，中间不重复。
func (e *Engine) noteDiskLow(low bool) {
	if e.diskLow.Swap(low) != low {
		if low {
			e.log.Warn("磁盘剩余空间低于下限，暂停接收新的写入", "percent", e.minFree)
		} else {
			e.log.Info("磁盘剩余空间回到下限之上，恢复接收写入", "percent", e.minFree)
		}
	}
}

// ---- 分区表 ----

// objectShards 给出对象分区的名单：根分区里登记的全部对象分区，按起点排好。最多缓存一秒。
// 缓存被标成「要重新对齐读」过（刚吃过 ErrMoved、或在等新的一段转为可用）就先对齐再读。
func (e *Engine) objectShards(ctx context.Context) ([]model.Shard, error) {
	e.smu.Lock()
	cached := time.Since(e.shardsAt) < time.Second && len(e.shards) > 0 && !e.shardsFresh
	list := e.shards
	e.smu.Unlock()
	if cached {
		return list, nil
	}
	if e.freshWanted() {
		return e.loadShardsFresh(ctx)
	}
	return e.loadShards(ctx)
}

// loadShards 不用缓存，直接读根分区，不对齐。给控制循环用（控制循环不能等对齐）；
// 平时的请求也走它，最多旧一秒。
func (e *Engine) loadShards(ctx context.Context) ([]model.Shard, error) {
	list, err := localRoot(e, root.ListShards)
	if err != nil {
		return nil, err
	}
	return e.keepShards(list), nil
}

// loadShardsFresh 不用缓存，对齐之后再读根分区，读到的分区表不会比刚才提交的旧。
// 刚分裂过的时候必须用它：本机那份根分区可能还没应用到「把范围切开」的那一条，
// 不对齐读到的还是分裂之前的分区表，按它去找分区，状态机只会一直回 ErrMoved。
// 本机对齐不上（刚起来、主节点刚换人）就请别的节点代读。
func (e *Engine) loadShardsFresh(ctx context.Context) ([]model.Shard, error) {
	list, err := alignedRoot(ctx, e, root.ListShards)
	if errors.Is(err, shard.ErrNotReady) {
		list, _, err = query[struct{}, []model.Shard](ctx, e, shard.Root, "ListShards", &struct{}{})
	}
	if err != nil {
		return nil, err
	}
	return e.keepShards(list), nil
}

// keepShards 记下刚读到的分区表（按起点排好），并去掉「要重新对齐读」的标记。
func (e *Engine) keepShards(list []model.Shard) []model.Shard {
	sort.Slice(list, func(i, j int) bool { return bytes.Compare(list[i].Start, list[j].Start) < 0 })
	e.smu.Lock()
	e.shards, e.shardsAt, e.shardsFresh = list, time.Now(), false
	e.smu.Unlock()
	return list
}

// bucketShardWait 是给请求用的，等到管着这个桶的对象分区可以用为止：
//   - 集群刚建起来的时候第一个对象分区要几秒钟才建好；
//   - 刚分裂过：桶归了新的那一段，而新的一段还没转为可用、手里的分区表也可能还是旧的。
//
// 这期间进来的请求等一等（顺手把控制循环叫醒），别直接回「暂时不可用」。控制循环自己不用它（会把自己等死）。
func (e *Engine) bucketShardWait(ctx context.Context, id uint64) (model.Shard, error) {
	deadline := time.Now().Add(waitShard)
	for {
		s, err := e.bucketShard(ctx, id)
		if err == nil && s.State == model.ShardReady {
			return s, nil
		}
		if err == nil {
			err = fmt.Errorf("分区 %s 还没转为可用（%s）: %w", s.ID, s.State, model.ErrUnavailable)
		}
		if time.Now().After(deadline) || (err != nil && !errors.Is(err, model.ErrUnavailable)) {
			return s, err
		}
		e.forgetShards() // 手里的分区表可能就是旧的：下一轮重新读
		e.poke()
		select {
		case <-ctx.Done():
			return model.Shard{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// forgetShards 让缓存的分区表作废，下一次读分区表先对齐、再去根分区拿。
// 调用它的人都是刚发现手里的分区表是旧的（状态机回了 ErrMoved，或者要等的那一段还没登记）：
// 紧接着不对齐再读一次，读到的多半还是本机那份没跟上的旧表，所以这一次必须对齐着读。
func (e *Engine) forgetShards() {
	e.smu.Lock()
	e.shardsAt, e.shardsFresh = time.Time{}, true
	e.smu.Unlock()
}

func (e *Engine) freshWanted() bool {
	e.smu.Lock()
	defer e.smu.Unlock()
	return e.shardsFresh
}

// shardOf 找出一个键归哪个对象分区管。
func shardOf(list []model.Shard, key []byte) (model.Shard, bool) {
	for _, s := range list {
		if s.Kind != model.ShardObject || len(s.Start) == 0 {
			continue
		}
		if bytes.Compare(key, s.Start) >= 0 && (len(s.End) == 0 || bytes.Compare(key, s.End) < 0) {
			return s, true
		}
	}
	return model.Shard{}, false
}

// bucketShard 找出一个桶的对象所在的分区。桶还没建的时候它将来会在哪个分区也算出来。
func (e *Engine) bucketShard(ctx context.Context, id uint64) (model.Shard, error) {
	lo := objmeta.UsageKey(id)
	list, err := e.objectShards(ctx)
	if err != nil {
		return model.Shard{}, err
	}
	// 桶的全部记录（用量、对象、上传）的键都以 UsageKey 开头，最后一个字节是 0：
	// 所以只要这个键本身落在某个分区里，整桶都在它里面（桶和桶之间不会在同一个 0 字节上分界）。
	s, ok := shardOf(list, lo)
	if !ok {
		// 名册可能是分裂之前的：重新读一次再找。
		if list, err = e.loadShardsFresh(ctx); err != nil {
			return model.Shard{}, err
		}
		if s, ok = shardOf(list, lo); !ok {
			return model.Shard{}, fmt.Errorf("没有分区管桶 %d: %w", id, model.ErrUnavailable)
		}
	}
	return s, nil
}

// shardID 把根分区里的分区编号（字符串）转成数字。
func shardID(s model.Shard) uint64 {
	var id uint64
	fmt.Sscanf(s.ID, "%d", &id)
	return id
}

func (e *Engine) shardRange(s model.Shard) shard.Range {
	return shard.Range{ID: shardID(s), Kind: model.ShardObject, Start: s.Start, End: s.End}
}

// ---- 节点名册（给分区管理器用的两个回调） ----

// seedNode 是「还不知道名册时先找它」的代称：加入地址，或者初始成员里排最前的那个。
const seedNode = "__seed__"

// waitShard 是请求等「管这个桶的分区」出现的最长时间（集群刚建起来、刚分裂的时候才会等）。
const waitShard = 15 * time.Second

func (e *Engine) replicasOf(ctx context.Context, sid uint64) ([]string, error) {
	if sid != shard.Root {
		list, err := e.loadShards(ctx)
		if err != nil {
			return nil, err
		}
		for _, s := range list {
			if shardID(s) == sid {
				return s.Replicas, nil
			}
		}
		return nil, fmt.Errorf("分区 %d 不存在: %w", sid, model.ErrUnavailable)
	}
	// 根分区每个节点都有一份：名单先放一个「入群地址」，名册读得到再补上各在线节点。
	// 自己还没入群时名册是空的，但凭这个地址一样能把命令转进去。
	ids := []string{seedNode}
	// 只读本机那一份名册：这个函数是分区管理器找主节点时调的，不能再走「先对齐再读」。
	if nodes, err := localRoot(e, root.ListNodes); err == nil {
		for _, n := range nodes {
			if n.Status == model.NodeOnline {
				ids = append(ids, n.ID)
			}
		}
	}
	return ids, nil
}

func (e *Engine) resolveNode(id string) (string, error) {
	if id == seedNode {
		if e.seed != "" {
			return e.seed, nil
		}
		return "", errors.New("没有可以入群的地址")
	}
	if a := e.peerAddrs[id]; a != "" {
		return a, nil
	}
	n, err := localRoot(e, func(r *shard.Reader) (model.Node, error) {
		x, ok, err := root.GetNode(r, id)
		if err != nil {
			return x, err
		}
		if !ok {
			return x, fs.ErrNotExist
		}
		return x, nil
	})
	if err != nil || n.Addr == "" {
		return "", fmt.Errorf("名册里没有节点 %s: %w", id, model.ErrUnavailable)
	}
	return n.Addr, nil
}
