// Package store 是 arkos 的存储核心。对外给上层（S3 接口、管理接口）两样东西：
// Engine——上传、下载、删除、列目录这些操作；Engine.Meta——元数据的读写口。
//
// 一个节点上，元数据是 SQLite 里的一个库，数据是 chunks/ 目录下按内容编号存放的块文件。
// 多个节点组成集群时，元数据写入经 Raft 复制到多数派（见 raft_group.go、cluster_meta.go），
// 数据块在提交元数据之前就先写到足够多的节点上，之后由控制器补副本、清垃圾（见 cluster.go）。
// 设计说明见 docs/design-cluster.md。
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"arkos/internal/chunk"
)

// Options 是打开一个节点要给的配置。零值就是一个单节点集群：内部端口在 127.0.0.1 上随便挑一个，
// 口令自动生成，副本数 1。多节点怎么配见 docs/design-cluster.md 第 8、9 节。
type Options struct {
	NodeID    string      // 节点名；空则沿用 node.json 里登记的，第一次启动时用主机名
	Listen    string      // 内部端口的监听地址；空则 127.0.0.1:0
	Advertise string      // 告诉其它节点的内部地址 host:port；空则按监听地址自动算
	Secret    string      // 节点间口令；空则第一次启动时生成并存进 node.json
	Peers     []Peer      // 首次启动时的初始成员（每个节点填同一份）
	Join      string      // 加入已有集群：填现有任意一个节点的内部地址
	Replicas  int         // 副本数 1–3；只在集群第一次形成时写进设置，之后改设置
	Version   string      // 版本号，登记到节点名册
	Halt      func(error) // 状态机遇到没法继续的错误时调用；空则记日志后 panic
}

const (
	settingReplicas = "replicas"
	maxReplicas     = 3
	maxVoters       = 3                // 最多这么多个节点带投票权（元数据靠它们容错）
	heartbeatEvery  = 5 * time.Second  // 每隔这么久报一次心跳、跑一轮控制器
	offlineAfter    = 15 * time.Second // 这么久没有心跳就算离线
	joinWait        = 60 * time.Second // 加入集群最多等这么久
	controlTimeout  = 30 * time.Second // 控制器一轮的时限
	auditFirst      = 2 * time.Minute  // 启动后第一次巡检
	auditEvery      = 10 * time.Minute // 之后每次巡检
	badReportEvery  = 30 * time.Second // 同一个坏副本隔这么久才再通报一次
)

// Engine 是存储核心：元数据（Meta）加上本机的数据块目录，再加上让它们连起来的那部分——
// 写入时先把块放到足够多的节点上再提交元数据，读取时按块清单挑一个副本读，后台再由控制器补副本、清垃圾。
// 上层只认 Engine 和 Meta，不碰 Raft，也不碰块文件。
type Engine struct {
	root string
	tmp  string
	id   string // 本机节点名
	ver  string

	// Meta 是元数据的读写口。写在主节点提交，读之前自动对齐；调用方不用关心自己在哪个节点上。
	Meta Meta

	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup
	log  *slog.Logger
	lock *os.File
	ch   *chunk.Store
	g    *raftGroup

	replicas atomic.Int64
	gc       chan []FreedChunk // 等着从本机删掉的块
	bad      sync.Map          // 读的时候发现坏掉的副本「块/节点」→ 上次通报的时间

	// placed 是「节点 → 最近一次心跳之后本机又放上去的数据量」，挑副本节点时算负载用（见 nodeLoad）。
	placeMu sync.Mutex
	placed  map[string]placedMark

	diskTotal  atomic.Int64
	diskFree   atomic.Int64
	chunkBytes atomic.Int64

	// 控制器两件事各自的游标：上一轮处理到的块编号。控制器只在主节点上、由心跳那一个线程跑，不用加锁。
	repairAfter string
	trimAfter   string
	// 补不了的块上次是什么时候报过的：同一个块十分钟内只在日志里出现一次
	unfixable sync.Map // 块编号 → time.Time
}

// Open 打开（必要时初始化）一个节点的数据目录。同一个目录同时只允许一个 arkos 进程使用。
// 要加入已有集群的节点会在这里等到加入成功；加不上就返回错误，进程退出后靠重启策略再试。
func Open(dir string, o Options, log *slog.Logger) (*Engine, error) {
	if log == nil {
		log = slog.Default()
	}
	if o.Replicas < 0 || o.Replicas > maxReplicas {
		return nil, fmt.Errorf("副本数只能是 1–%d", maxReplicas)
	}
	if o.Join != "" && len(o.Peers) > 0 {
		return nil, errors.New("ARKOS_PEERS 和 ARKOS_JOIN 只能设一个：前者是第一次一起启动，后者是加入已有集群")
	}
	if o.Join != "" && !validAddr(o.Join) {
		return nil, fmt.Errorf("ARKOS_JOIN=%s 不是合法的「主机:端口」", o.Join)
	}
	for _, p := range o.Peers {
		if !ValidNodeID(p.ID) || !validAddr(p.Addr) {
			return nil, fmt.Errorf("ARKOS_PEERS 里的 %s=%s 不合法（应为 节点名=主机:端口）", p.ID, p.Addr)
		}
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	if err := checkLayout(root); err != nil {
		return nil, err
	}
	id, err := nodeName(root, o.NodeID)
	if err != nil {
		return nil, err
	}
	if len(o.Peers) > 0 {
		if o.NodeID == "" {
			return nil, errors.New("配置了 ARKOS_PEERS 就必须设置 ARKOS_NODE_ID，和列表里的一个名字对应")
		}
		found := false
		for _, p := range o.Peers {
			found = found || p.ID == id
		}
		if !found {
			return nil, fmt.Errorf("ARKOS_NODE_ID=%s 不在 ARKOS_PEERS 里", id)
		}
	}

	e := &Engine{
		root: root, tmp: filepath.Join(root, "tmp"), id: id, ver: o.Version, log: log,
		gc: make(chan []FreedChunk, 256),
	}
	e.ctx, e.stop = context.WithCancel(context.Background())
	if err := e.acquireLock(); err != nil {
		e.stop()
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = e.Close()
		}
	}()

	for _, d := range []string{filepath.Join(root, "chunks"), e.tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if err := cleanDir(e.tmp); err != nil {
		return nil, err
	}
	secret, err := loadSecret(root, id, o.Secret, len(o.Peers) > 0 || o.Join != "")
	if err != nil {
		return nil, err
	}
	if e.ch, err = chunk.Open(filepath.Join(root, "chunks"), e.tmp, id, secret, log); err != nil {
		return nil, err
	}
	listen := o.Listen
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	e.g, err = newRaftGroup(raftOptions{
		id: id, listen: listen, advert: o.Advertise, token: secret, root: root,
		peers: o.Peers, join: o.Join, log: log, halt: o.Halt, routes: e.mount,
	})
	if err != nil {
		return nil, err
	}
	e.Meta = newClusterMeta(e.g)
	e.g.onFree = e.enqueueFree

	// 空白节点配了加入地址：先加入，再谈别的。加入之后集群里的设置和数据会复制过来。
	joined := false
	if o.Join != "" && e.g.fresh.Load() {
		if err := e.joinCluster(o.Join); err != nil {
			return nil, err
		}
		joined = true
	}
	if err := e.initSettings(o, joined); err != nil {
		return nil, err
	}
	if err := e.registerSelf(); err != nil {
		return nil, err
	}
	ok = true
	return e, nil
}

// Run 起后台的几摊事（心跳、控制器、巡检、清理、攒批统计的提交、例行清理）并一直跑到 ctx 结束。
func (e *Engine) Run(ctx context.Context) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		select {
		case <-ctx.Done():
		case <-e.ctx.Done():
		}
		e.stop()
	}()
	e.wg.Add(3)
	go func() { defer e.wg.Done(); e.nodeLoop() }()
	go func() { defer e.wg.Done(); e.gcLoop() }()
	go func() { defer e.wg.Done(); e.auditLoop() }()
	e.Housekeeping(e.ctx)
}

// Close 停掉后台任务、提交攒下的统计、关掉元数据集群并释放目录锁。
func (e *Engine) Close() error {
	if e.stop != nil {
		e.stop()
	}
	if e.Meta != nil {
		_ = e.Meta.Close()
	}
	if e.g != nil {
		_ = e.g.Close()
	}
	e.wg.Wait()
	return e.releaseLock()
}

// Dir 返回数据目录。管理口用它查磁盘用量。
func (e *Engine) Dir() string { return e.root }

// NodeID 返回本机的节点名。
func (e *Engine) NodeID() string { return e.id }

// InternalAddr 返回本机内部端口的地址（其它节点访问本机用的 host:port）。
func (e *Engine) InternalAddr() string { return e.g.advert }

// IsLeader 说明本机此刻是不是元数据集群的主节点。
func (e *Engine) IsLeader() bool { return e.g.isLeader() }

// LeaderID 返回当前元数据主节点的节点名；正在选主时返回空串。
func (e *Engine) LeaderID() string {
	_, id := e.g.r.LeaderWithID()
	return string(id)
}

// Replicas 返回当前的数据块副本数。
func (e *Engine) Replicas() int { return int(e.replicas.Load()) }

// SetReplicas 改副本数（1–maxReplicas）。新的副本数立刻生效：每个节点下一次心跳时读到它，
// 控制器下一轮就按它补副本或去掉多余的。
func (e *Engine) SetReplicas(ctx context.Context, n int) error {
	if n < 1 || n > maxReplicas {
		return fmt.Errorf("副本数只能是 1–%d", maxReplicas)
	}
	if err := e.Meta.SetSetting(ctx, settingReplicas, strconv.Itoa(n)); err != nil {
		return err
	}
	e.replicas.Store(int64(n))
	return nil
}

// Barrier 等本机追上主节点已经提交的日志。S3 层和管理接口在每个请求的入口调一次，
// 这次请求里之后的读都能看到集群最新的数据；联系不上主节点时照样放行（读本机已有的）。
func (e *Engine) Barrier(ctx context.Context) {
	_ = e.g.Barrier(ctx)
}

// alignOnce 给直接调用 Engine 方法的调用方用（S3 层和管理接口在请求入口已经做过这一步）：
// 这次调用开头的读要看到集群最新的数据，所以先对齐一次；之后的读不再各对齐一遍。
// 中间要是有写入，写入本身就是提交到主节点、等它生效之后才返回的，所以写完再读也读得到。
func (e *Engine) alignOnce(ctx context.Context) context.Context {
	if ctx.Value(barrierKey{}) == bool(true) {
		return ctx
	}
	e.Barrier(ctx)
	return WithBarrier(ctx)
}

// ---- 启动时的几步 ----

// initSettings 读出（集群第一次形成时写下）集群级的设置。
// 加入进来的节点只读不写：它刚加入时可能还没收到主节点的数据，这时写默认值会把集群原来的设置盖掉。
func (e *Engine) initSettings(o Options, joined bool) error {
	v, err := e.Meta.GetSetting(e.ctx, settingReplicas)
	if err == nil {
		n, perr := strconv.Atoi(v)
		if perr != nil || n < 1 || n > maxReplicas {
			return fmt.Errorf("设置 %s 的值 %q 不合法", settingReplicas, v)
		}
		e.replicas.Store(int64(n))
		return nil
	}
	if !errors.Is(err, ErrSettingNotFound) {
		return err
	}
	if joined {
		return errors.New("加入集群之后读不到副本数设置，请重启再试")
	}
	n := o.Replicas
	if n == 0 {
		n = 1
		if len(o.Peers) > 1 {
			n = 2
		}
	}
	if err := e.Meta.SetSetting(e.ctx, settingReplicas, strconv.Itoa(n)); err != nil {
		return err
	}
	e.replicas.Store(int64(n))
	return nil
}

// registerSelf 把本机登记进节点名册。带不带投票权沿用名册里已有的值；第一次登记时，投票成员还不够数就带上。
func (e *Engine) registerSelf() error {
	me, err := e.Meta.GetNode(e.ctx, e.id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	voter := me.Voter
	if me.ID == "" {
		nodes, err := e.Meta.ListNodes(e.ctx)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if n.Voter {
				voter = false
				break
			}
		}
		if len(nodes) < maxVoters {
			voter = true
		}
	}
	me = Node{
		ID: e.id, Addr: e.g.advert, Hostname: hostname(), Version: e.ver,
		StartedAt: now(), LastSeen: now(), Status: NodeOnline, Voter: voter,
	}
	return e.Meta.UpsertNode(e.ctx, me)
}

// ---- 后台的几摊事 ----

// nodeLoop 每隔 heartbeatEvery 报一次心跳，顺带把名册和自己的真实身份对一遍；
// 主节点上再接着跑一轮控制器。磁盘用量另有时钟，量得慢，不用每 5 秒一次。
func (e *Engine) nodeLoop() {
	e.measure()
	hb := time.NewTicker(heartbeatEvery)
	ms := time.NewTicker(time.Minute)
	defer hb.Stop()
	defer ms.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-hb.C:
			e.heartbeat()
		case <-ms.C:
			e.measure()
		}
	}
}

// measure 量一下本机磁盘和数据量，下一次心跳时带出去。
func (e *Engine) measure() {
	total, free, err := e.ch.Disk()
	if err != nil {
		e.log.Warn("读取磁盘容量失败", "err", err)
		return
	}
	_, used, err := e.ch.List()
	if err != nil {
		e.log.Warn("统计数据块占用失败", "err", err)
		return
	}
	e.diskTotal.Store(total)
	e.diskFree.Store(free)
	e.chunkBytes.Store(used)
}

func (e *Engine) heartbeat() {
	ctx, cancel := context.WithTimeout(e.ctx, 4*time.Second)
	defer cancel()
	_ = e.Meta.Heartbeat(ctx, e.id, e.diskTotal.Load(), e.diskFree.Load(), e.chunkBytes.Load())
	e.syncVoter(ctx)
	if v, err := e.Meta.GetSetting(ctx, settingReplicas); err == nil {
		if n, perr := strconv.Atoi(v); perr == nil && n >= 1 && n <= maxReplicas {
			e.replicas.Store(int64(n))
		}
	}
	cancel()
	if e.g.isLeader() {
		e.control()
	}
}

// syncVoter 看看 Raft 的成员表里自己到底有没有投票权，和名册不一致就改过来。
// 有投票权的节点永久损坏之后，是在控制台把顶替它的新节点设成带投票权的，名册以 Raft 为准。
func (e *Engine) syncVoter(ctx context.Context) {
	f := e.g.r.GetConfiguration()
	voter := false
	for _, s := range f.Configuration().Servers {
		if string(s.ID) == e.id {
			voter = s.Suffrage == raftVoter
		}
	}
	me, err := e.Meta.GetNode(ctx, e.id)
	if err != nil || me.Voter == voter {
		return
	}
	_ = e.Meta.SetNodeVoter(ctx, e.id, voter)
}

// gcLoop 把元数据那边释放掉的块从本机删掉。
func (e *Engine) gcLoop() {
	for {
		select {
		case <-e.ctx.Done():
			return
		case list := <-e.gc:
			e.freeLocal(list)
		}
	}
}

// enqueueFree 是状态机的回调：每应用一条释放了块的日志就来一次。它在应用线程里跑，所以只入队不干活；
// 队排满了也不管，那些块留到巡检时一并清掉。
func (e *Engine) enqueueFree(list []FreedChunk) {
	select {
	case e.gc <- list:
	default:
	}
}

// freeLocal 删掉本机那份。只删保护期之外的文件：同一份数据正好在重写时，旧内容被释放，
// 新旧两份是同一个文件路径，刚写过（或刚被沿用）的那份不能删，留给巡检去认。
func (e *Engine) freeLocal(list []FreedChunk) {
	for _, f := range list {
		if slices.Contains(f.Nodes, e.id) {
			e.ch.RemoveStale(f.ID, chunk.Grace)
		}
	}
}

// auditLoop 定时巡检本机的块目录：对照元数据里「应该在我这里的块」，多的删、缺的报。
func (e *Engine) auditLoop() {
	t := time.NewTimer(auditFirst)
	defer t.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-t.C:
		}
		e.audit()
		t.Reset(auditEvery)
	}
}

// Housekeeping 每小时清一次过期的登录会话和太旧的操作日志，一直跑到 ctx 结束。
func (e *Engine) Housekeeping(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c, cancel := context.WithTimeout(ctx, time.Minute)
			if _, err := e.Meta.DeleteExpiredSessions(c, now()); err != nil {
				e.log.Warn("清理过期会话失败", "err", err)
			}
			if _, err := e.Meta.PruneLogs(c, now().AddDate(0, 0, -180)); err != nil {
				e.log.Warn("清理操作日志失败", "err", err)
			}
			cancel()
		}
	}
}

// ---- 目录锁、身份文件、布局检查 ----

// lockName 是目录锁的文件名。两个进程不能同时打开一个数据目录：块文件和元数据库都会被写坏。
const lockName = ".arkos.lock"

func (e *Engine) acquireLock() error {
	path := filepath.Join(e.root, lockName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return fmt.Errorf("数据目录 %s 已经被另一个 arkos 进程使用", e.root)
	}
	e.lock = f
	return nil
}

func (e *Engine) releaseLock() error {
	if e.lock == nil {
		return nil
	}
	err := e.lock.Close()
	e.lock = nil
	return err
}

// checkLayout 认一下数据目录是不是旧版单机版的格式。旧版的目录里没有 node.json，有它的旧库和旧对象目录。
// 新核心不读旧数据，也不动它：原样留在那里，提示使用者备份后清空。
func checkLayout(root string) error {
	if _, err := os.Stat(filepath.Join(root, "node.json")); err == nil {
		return nil
	}
	for _, name := range []string{"arkos.db", "objects", "uploads"} {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			return fmt.Errorf("%w：数据目录 %s 是旧版单机版的格式，新版不读旧数据；请把它整个备份到别处，清空后再启动", ErrLegacyLayout, root)
		}
	}
	return nil
}

// identity 存在 node.json 里：节点名是它在集群里的身份，口令是节点之间互相认人的凭据。
type identity struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

func loadIdentity(root string) identity {
	var f identity
	if b, err := os.ReadFile(filepath.Join(root, "node.json")); err == nil {
		_ = json.Unmarshal(b, &f)
	}
	return f
}

func saveIdentity(root string, f identity) error {
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	// 先写同目录下的临时文件再改名：写到一半断电也不会留下半截身份文件
	tmp := filepath.Join(root, "node.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(root, "node.json"))
}

// nodeName 定下本机的节点名：显式配置的 > node.json 里登记的 > 主机名。
// 数据目录登记过别的名字时拒绝打开：换了名字，集群里别的节点就不认识这个目录了。
func nodeName(root, explicit string) (string, error) {
	saved := loadIdentity(root)
	id := explicit
	if id == "" {
		id = saved.ID
	}
	if id == "" {
		id = hostname()
	}
	if !ValidNodeID(id) {
		return "", fmt.Errorf("节点名 %q 不合法（只能用字母、数字、点、下划线、连字符，最长 63 个字符），请用 ARKOS_NODE_ID 指定", id)
	}
	if saved.ID != "" && saved.ID != id {
		return "", fmt.Errorf("数据目录 %s 登记的节点名是 %s，不能改成 %s；确实要换名字请换一个空的数据目录", root, saved.ID, id)
	}
	return id, nil
}

// loadSecret 定下节点间口令：显式配置的 > node.json 里登记的 > 现生成一个。
// 多节点必须显式配置：每个节点各生成各的，互相认不了人。
func loadSecret(root, id, explicit string, multi bool) (string, error) {
	saved := loadIdentity(root)
	secret := explicit
	if secret == "" {
		secret = saved.Secret
	}
	if secret == "" {
		if multi {
			return "", errors.New("多节点必须显式设置 ARKOS_CLUSTER_SECRET，所有节点填同一个值")
		}
		secret = newID()
	}
	if saved.ID != id || saved.Secret != secret {
		if err := saveIdentity(root, identity{ID: id, Secret: secret}); err != nil {
			return "", err
		}
	}
	return secret, nil
}

// cleanDir 清空一个目录（只认普通文件和符号链接，里面还有子目录说明它不是我们管的地方）。
func cleanDir(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, en := range ents {
		if en.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, en.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// ---- 小工具 ----

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "arkos"
	}
	return h
}

// validAddr 判断 s 是不是合法的「主机:端口」。端口必须是数字。
func validAddr(s string) bool {
	host, port, err := net.SplitHostPort(s)
	if err != nil || host == "" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n < 65536
}

// listenHost 给出「告诉别人的地址」里该填的主机：监听在某个具体 IP 上就用它；
// 监听在所有网卡上（空或 0.0.0.0）就用探测到的本机 IP，探测不到退回 127.0.0.1。
func listenHost(listen string, detect func() string) string {
	host, _, err := net.SplitHostPort(listen)
	if err == nil && host != "" {
		if ip := net.ParseIP(host); ip == nil || !ip.IsUnspecified() {
			return host
		}
	}
	if ip := detect(); ip != "" {
		return ip
	}
	return "127.0.0.1"
}

// localIPv4 找一块能对外通信的网卡上的 IPv4 地址。先看网卡列表，挑第一个非回环的；
// 没有就向一个外部地址「连」一下（不会真的发包），看系统选了哪块网卡。
func localIPv4() string {
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP != nil {
				if ip4 := ipn.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
					return ip4.String()
				}
			}
		}
	}
	c, err := net.DialTimeout("tcp", "8.8.8.8:80", 300*time.Millisecond)
	if err != nil {
		return ""
	}
	defer c.Close()
	if addr, ok := c.LocalAddr().(*net.TCPAddr); ok && addr.IP != nil {
		return addr.IP.String()
	}
	return ""
}

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func now() time.Time { return time.Now().UTC().Truncate(time.Millisecond) }

// ---- 错误 ----

// S3Error 是可以原样回给 S3 客户端的错误：HTTP 状态码、S3 错误码、说明。
type S3Error struct {
	Status  int
	Code    string
	Message string
}

func (e *S3Error) Error() string { return e.Code + ": " + e.Message }

func s3Error(status int, code, msg string) *S3Error {
	return &S3Error{Status: status, Code: code, Message: msg}
}

// AsS3Error 取出 err 里的 S3Error；不是的话 ok 为 false。
func AsS3Error(err error) (*S3Error, bool) {
	var se *S3Error
	if errors.As(err, &se) {
		return se, true
	}
	return nil, false
}
