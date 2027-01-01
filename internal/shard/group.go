package shard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"

	"github.com/Lookfukc/arkos/internal/model"
)

const (
	// maxBatchCommands 是一条合并日志里最多放几条命令，字节数另由 MaxLog 封顶。
	maxBatchCommands = 256

	// MaxLog 是一条 Raft 日志（一条命令，或者合并起来的一批）允许的最大字节数。
	// 内联对象最大 64 KiB，所以一批能带上好几条小命令。
	MaxLog = 256 << 10

	applyTimeout = 10 * time.Second
	waitLeader   = 10 * time.Second
	// passOnWait 是别人转来的命令最多等多久。发起的那台最多等 waitLeader，经手的每一手只等这么久，
	// 问不到就回「现在不行」，由转它来的那台接着想办法。
	passOnWait = 3 * time.Second
	// askWait 是向一台节点问「提交到哪了」最多等多久。问不到就换下一台。
	askWait = 600 * time.Millisecond
	// barrierWait 是一个从节点上的读「等本机追上主节点」最多等多久。平时是一次内网往返的事；主节点刚没了
	// 的时候要等新的主节点选出来（库默认一到两秒，磁盘慢的时候实测接近三秒），所以给到五秒：
	// 等得到就读，等不到才回「暂时不可用」。
	barrierWait = 5 * time.Second
	// leaderGoneWait 是读对齐的时候问「提交到哪了」，一台都没答上来时最多问多久。主节点没了之后选新的通常
	// 一两秒就完；问满还没有，多半是副本凑不够多数派、选不出来，这个读不用再等满 barrierWait。
	leaderGoneWait = 3 * time.Second
	// leaderGoneMemo 是一次「问满了也没有一台答上来」之后，组里还没有主节点时，再来的对齐直接回「没有主节点」
	// 的时长。没有它，选不出主节点的时候每个请求开头的那次对齐都要各等一遍 leaderGoneWait。用一次就往后顺延，
	// 直到组里记下主节点为止（见 leaderCommit）。
	leaderGoneMemo = 2 * time.Second
	// maxHops 是一条命令最多被节点转几手：发起的那台 → 加入地址 → 主节点，到顶就回「现在不行」。
	maxHops = 3
	// promoteWait 是等一个副本追上日志、再给它投票权的最长时间；没等到就报 ErrNotCaughtUp，下一轮再试。
	promoteWait = 4 * time.Second
	// 提交通道上同一时刻最多放在路上的批数，以及这些批的命令字节总数上限。满了就等最旧的一批，
	// 不然一个写入洪峰会把内存吃光。
	maxInflight      = 16
	maxInflightBytes = 32 << 20

	// slowOp 是「慢操作」的门槛：状态机上的一步——应用一批日志、日志落盘、拍快照——平时都是
	// 几毫秒到十几毫秒，超过它说明卡在盘上了。不到门槛的都不记，免得刷屏。
	slowOp = 200 * time.Millisecond

	// verySlow 是「卡住」的门槛：一次日志落盘或者应用一批日志到了一秒以上，外面是一批请求一起等着，
	// 这种要记成警告（超过 slowOp 的只记在 Debug 里）。
	verySlow = time.Second

	// commitNotifyEvery 是主节点「兜底」通知从节点「提交到哪了」的间隔上限，见 openGroup 里的说明。
	commitNotifyEvery = 5 * time.Millisecond

	// recheckEvery 是等对齐的请求「没人叫也自己再看一眼」的间隔，见 waitApplied。
	recheckEvery = 100 * time.Millisecond

	// 快照只在「日志攒多了」的时候拍，不按条数定时拍。
	//
	// 状态机本身就在引擎里存着，快照只有两处用得上：落后的副本追不上日志时要一份、日志已经不在了要一份。
	// 拍一次却要把整个分区读一遍再写一遍，内联对象多的分区一次就是几百 MB。库的默认做法是「离上次快照
	// 满 8192 条、每 30 秒看一次」：几万个 20 KiB 的对象就是每半分钟三个节点各把几百 MB 读写一遍，
	// 前面的写入全被挤慢（2026-12-18 实测：提交从 25 毫秒涨到 100 毫秒，大对象从 180 MiB/s 掉到 60）。
	// 所以库的定时快照关掉，由 snapshotLoop 按下面的规矩拍。
	snapshotCheckEvery = 15 * time.Second // 多久看一次「该不该拍」
	snapshotMinEntries = 1 << 14          // 条数不到这个数不看字节数：刚起头几条大命令不急着拍
	snapshotBytes      = 512 << 20        // 自上次快照以来日志攒到这么多就拍
	snapshotMaxEntries = 1 << 18          // 条数到了也拍：重启要把这些日志读一遍，时间要有个上限
	// trailingLogs 是拍完快照之后还留在盘上的日志条数：落后不多的副本补日志靠它，不够的话要发整份快照。
	trailingLogs = 10240
)

// Churn 报告本机打开这个组以来应用过的命令一共多少字节。它只增不减：删除、覆盖也照算，所以它不等于分区的
// 大小，只能当「这里写过了多少东西」用。量一个分区的大小要把整个分区读一遍，就得靠它来省着量
// （见 store 的 splitShards）；拍快照也按它来定（见 snapshotLoop）。
func (g *Group) Churn() int64 { return g.churn.Load() }

// Applier 是一个分区的状态机：在开着的事务里应用一条命令。
//
// 返回的 error 是「这条命令没生效」的业务结果（找不到桶、重名、配额超了……）；只有包了 model.Fatal 的
// 才说明这个副本已经不可信（磁盘满、IO 错误），状态机会停机。状态机里不能取当前时间、不能取随机数：
// 同一条日志在每个节点上算出来的结果必须一模一样。
type Applier interface {
	Apply(tx *Tx, index uint64, cmd model.Command) (any, error)
}

// pending 是排着队等提交的一条命令。ch 带缓冲：等结果的人先超时走了，提交的人也不会被堵住。
type pending struct {
	raw []byte
	ch  chan outcome
}

// outcome 是一条排队提交的命令最后拿到的结果。
type outcome struct {
	res *model.Outcome
	err error
}

// committer 是主节点上的提交队列。每条 Raft 日志都要落一次盘，一条一条提交的话，
// 这个分区每秒能提交的命令数就被「一次落盘的耗时」卡死了。所以同一时刻排着的命令合成一条日志，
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

// Peer 是分区的 Raft 组里的一个成员。
type Peer struct {
	ID    string `json:"id"`
	Addr  string `json:"addr"`
	Voter bool   `json:"voter"`
}

// MemberChange 是一次成员变更：加一个副本（投票或不投票）、去掉一个、把投票权收回来。
type MemberChange struct {
	Action string `json:"action"` // add | remove | demote
	ID     string `json:"id"`
	Addr   string `json:"addr,omitempty"`
	Voter  bool   `json:"voter,omitempty"`
}

// Group 是一个分区在本机的 Raft 组：Raft 实例、状态机、快照，以及在内部端口上应答的那一部分。
// 对外主要是四件事：Propose（提交一条写命令）、Barrier（读到最新）、Peers / ChangeMember（成员管理）。
type Group struct {
	m       *Manager
	applier Applier
	dir     string
	snaps   *raft.FileSnapshotStore
	log     *slog.Logger

	rng atomic.Pointer[Range] // 分区现在的范围：分裂之后会缩小

	rs    shardLogStore
	r     *raft.Raft
	trans raft.Transport
	net   *raft.NetworkTransport // 和 trans 是同一个对象；关它要按具体类型调

	applied atomic.Uint64 // 本机已经应用到的日志位置
	waited  time.Duration // 最近一条日志在「等它落盘」上花了多久；只有应用协程读写，慢日志用

	// done 关掉的时候通知这个组自己的后台循环（snapshotLoop）退出；closeOnce 保证它只关一次。
	done      chan struct{}
	closeOnce sync.Once
	// churn 是本机打开这个组以来应用过的命令字节总数。churnAtSnap 是最近一次拍快照时它是多少，
	// snapIndex 是那份快照标的位置：下次该不该拍，看的就是「从那儿到现在攒了多少」（见 shouldSnapshot）。
	churn       atomic.Int64
	churnAtSnap atomic.Int64
	snapIndex   atomic.Uint64

	// restoring 为真时引擎里这段范围正在被快照整体替换，新的读请求先等一等。
	restoring atomic.Bool
	// dumping 为真时这个分区的快照正在导出（Persist 在跑）。
	dumping atomic.Bool
	// halting 为真时状态机已经停机（进程正在退出），之后的日志一律不再应用。
	halting atomic.Bool

	// appliedCh 用来叫醒等对齐的请求：应用位置每往前走一步就关掉旧通道、换一个新的。
	// appliedWaiting 记着现在有人在等，没人等就不换通道，写路径上不白花功夫。
	appliedMu      sync.Mutex
	appliedCh      chan struct{}
	appliedWaiting atomic.Int32

	// commitCall 是正在进行的那一次「问主节点提交到哪了」，同时到的读请求共用。
	commitMu   sync.Mutex
	commitCall *commitCall
	// leaderGone 是上一次「问满了也没有一台答上来」（ErrNoLeader）是什么时候，纳秒时间戳，0 表示还没有过。
	leaderGone atomic.Int64
	// opened 是本机这次打开这个组的时间；hadLeader 为真表示打开之后它有过主节点。刚打开还没有主节点是正常的
	// （要一两秒才选得出来），不能当成选不出来（见 store 的 Engine.withoutLeader）。
	opened    time.Time
	hadLeader atomic.Bool

	// notifyPending 表示有人要求主节点「马上把提交位置告诉从节点」。同一时刻只做一次通知，
	// 做的过程中又来的要求并进去，见 notifyCommit。
	notifyPending atomic.Bool

	// barrierWarnAt 是上一次打「对齐等满超时」告警的时间，每个分区 10 秒最多打一条。
	barrierWarnAt atomic.Int64
	// unalignedWarnAt 是上一次打「没问到主节点」告警的时间，每个分区 1 秒最多打一条。
	unalignedWarnAt atomic.Int64

	// testHold 只给测试用：有值的时候应用线程每条日志都先停在这里，用来把「状态机还没跟上」摆出来。
	testHold atomic.Pointer[chan struct{}]

	// openLogs、openRaft 是这一次打开时 Raft 要从头读的日志条数和起 Raft 花的时间，只给「打开一个分区很慢」那条日志用。
	openLogs int
	openRaft time.Duration

	// cq 是主节点上的提交队列（见 committer）。
	cq committer
}

func (g *Group) ID() uint64   { return g.rng.Load().ID }
func (g *Group) Range() Range { return *g.rng.Load() }

// Applied 是本机应用到的日志序号。Raft 库自己记的那个更靠前时取它（见 caughtUp）。
func (g *Group) Applied() uint64 {
	n := g.applied.Load()
	if g.r != nil {
		if a := g.r.AppliedIndex(); a > n {
			n = a
		}
	}
	return n
}

func (g *Group) isLeader() bool { return g.r != nil && g.r.State() == raft.Leader }

// Progress 是本机在这个分区上的进度：状态机真正应用到了哪一条、日志里最后一条是哪一条。
// 给人看「还差多少条没应用」用这个，不用 Applied()：那个取的是和 Raft 库自己记的位置里靠后的一个。
// 主节点上台时补的空日志库不交给状态机：没应用的只剩这种空日志时，进度算跟上了。
func (g *Group) Progress() (applied, last uint64) {
	applied = g.applied.Load()
	if g.r == nil {
		return applied, applied
	}
	last = g.r.LastIndex()
	for i := applied + 1; i <= last && g.m.logs.isNoop(g.ID(), i); i++ {
		applied = i
	}
	return applied, last
}

// openGroup 起一个分区的 Raft 组。引擎里的数据要先和盘上的日志核对过（见 reconcile）。
func (m *Manager) openGroup(rng Range) (g *Group, err error) {
	applier := m.appliers[rng.Kind]
	if applier == nil {
		return nil, fmt.Errorf("分区 %d 的类型 %q 没有登记状态机", rng.ID, rng.Kind)
	}
	dir := filepath.Join(m.root, "shards", fmt.Sprintf("%016x", rng.ID))
	for _, d := range []string{dir, filepath.Join(dir, "snapshots"), filepath.Join(m.root, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	g = &Group{m: m, applier: applier, dir: dir, opened: time.Now(), appliedCh: make(chan struct{}), done: make(chan struct{}), log: m.log.With("shard", rng.ID)}
	g.rng.Store(&rng)
	g.rs = shardLogStore{s: m.logs, id: rng.ID, ahead: &readAhead{}}
	defer func() {
		if err != nil {
			g.close()
		}
	}()
	if g.snaps, err = raft.NewFileSnapshotStore(filepath.Join(dir, "snapshots"), 2, io.Discard); err != nil {
		return nil, err
	}
	if err = g.reconcile(); err != nil {
		return nil, err
	}
	// Raft 起来时要把上一份快照之后的日志从头读一遍；记下有多少条，打开得慢的时候日志里说得出原因。
	if last, lerr := g.rs.LastIndex(); lerr == nil {
		if since := g.snapIndex.Load(); last > since {
			g.openLogs = int(last - since)
		}
	}
	// 先在分流器上登记入口，再起传输层：这以后连进来的、带着这个分区编号的连接就都是给它的了。
	m.mux.tap(rng.ID)
	g.net = raft.NewNetworkTransportWithConfig(&raft.NetworkTransportConfig{
		Stream: &groupStream{m: m, id: rng.ID}, ServerAddressProvider: m,
		Logger: m.raftLog.With("shard", rng.ID), Timeout: 10 * time.Second, MaxPool: 3,
	})
	conf := raft.DefaultConfig()
	conf.LocalID = raft.ServerID(m.id)
	conf.Logger = m.raftLog.With("shard", rng.ID)
	// 提交超时是主节点把「提交到哪了」捎给从节点的间隔上限（每次在 0 到它之间取随机值）。日志本体是
	// 立刻复制过去的，但从节点要等到通知才知道它已经生效。每提交完一批，notifyCommit 会马上通知一次，
	// 这个定时器只是兜底（通知没发出去、或者从节点刚回来）。库默认 50 毫秒，这里取 5 毫秒，
	// 代价是主节点对每个从节点每秒多发两百来个不带数据的小请求。
	conf.CommitTimeout = commitNotifyEvery
	// 启动时不从快照恢复：状态机自己记着「应用到了哪」，并且和命令写在同一个批次里，重启后还在。
	// 库仍然会把「应用到了哪」对到快照的位置上，只重放快照之后的日志（见 reconcile）。
	conf.NoSnapshotRestoreOnStart = true
	// 库自己的定时快照关掉：门槛抬到到不了，什么时候拍由 snapshotLoop 说了算。
	conf.SnapshotInterval = time.Hour
	conf.SnapshotThreshold = math.MaxUint64
	conf.TrailingLogs = trailingLogs
	started := time.Now()
	if g.r, err = raft.NewRaft(conf, &groupFSM{g: g}, g.rs, g.rs, g.snaps, g.net); err != nil {
		g.close()
		return nil, err
	}
	g.openRaft = time.Since(started)
	go g.snapshotLoop()
	return g, nil
}

// reconcile 在起 Raft 之前核对引擎里的数据，保证它和盘上的日志接得上：引擎里记的「应用到了哪」
// 不比本机最新的快照旧，而且从它往后的日志都还在。
func (g *Group) reconcile() error {
	id := g.ID()
	snaps, err := g.snaps.List()
	if err != nil {
		return err
	}
	var latest *raft.SnapshotMeta
	if len(snaps) > 0 {
		latest = snaps[0]
		g.snapIndex.Store(latest.Index)
	}
	// 上一次恢复做到一半就崩溃了：引擎里这段范围的数据不可信，对着快照文件重来一遍。
	if target := g.m.eng.Restoring(id); target != 0 {
		if latest == nil || latest.Index < target {
			return fmt.Errorf("分区 %d 上次从快照恢复没有做完，而第 %d 条的快照文件已经不在了", id, target)
		}
		if err := g.loadSnapshot(latest); err != nil {
			return err
		}
	}
	// 引擎比快照旧（换过盘、或者从更早的备份恢复过）：用快照把数据补回来。
	if marker := g.m.eng.Marker(id); latest != nil && marker < latest.Index {
		if err := g.loadSnapshot(latest); err != nil {
			return err
		}
	}
	marker := g.m.eng.Marker(id)
	first, err := g.rs.FirstIndex()
	if err != nil {
		return err
	}
	if first > 1 && marker+1 < first {
		return fmt.Errorf("分区 %d 的元数据缺了一段日志：数据应用到了第 %d 条，本机的日志从第 %d 条开始；"+
			"请清掉这个节点的数据目录重新加入", id, marker, first)
	}
	g.applied.Store(marker)
	return nil
}

// loadSnapshot 把本机的一份快照文件灌进引擎。
func (g *Group) loadSnapshot(meta *raft.SnapshotMeta) error {
	_, r, err := g.snaps.Open(meta.ID)
	if err != nil {
		return fmt.Errorf("分区 %d 打开快照失败: %w", g.ID(), err)
	}
	_, index, rerr := g.m.eng.Restore(g.Range(), r)
	_ = r.Close()
	if rerr != nil {
		return fmt.Errorf("分区 %d 从快照恢复失败: %w", g.ID(), rerr)
	}
	g.applied.Store(index)
	g.log.Info("分区已从快照恢复", "applied", index)
	return nil
}

func (g *Group) close() {
	g.closeOnce.Do(func() { close(g.done) }) // 先让后台循环收手，再停 Raft
	if g.r != nil {
		if f := g.r.Shutdown(); f != nil {
			_ = f.Error()
		}
	}
	if g.net != nil {
		_ = g.net.Close()
	}
	g.m.mux.untap(g.ID())
}

// ---- 提交 ----

func (g *Group) apply(ctx context.Context, raw []byte) (*model.Outcome, error) {
	if g.isLeader() {
		res, err := g.applyLocal(ctx, raw)
		// 提交的一瞬间丢了主节点身份：交给新的主节点再来一次
		if !errors.Is(err, model.ErrUnavailable) || g.isLeader() {
			return res, err
		}
	}
	return g.forward(ctx, raw, 0)
}

// applyLocal 把一条写命令交给本机的 Raft 提交，等到本机应用完才返回。命令先排进提交队列：同一时刻排着的命令
// 会合成一条日志（见 committer），并发写入时一次落盘就摊到好几条命令上；只有一个写入方时不多等。
func (g *Group) applyLocal(ctx context.Context, raw []byte) (*model.Outcome, error) {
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
			return nil, model.ErrUnavailable
		}
		return nil, ctx.Err()
	}
}

// commitQueue 排空提交队列，同一时刻只有一个协程在做：取走这一刻排着的命令（有条数和字节数上限），
// 交给 commitAsync 提交，马上回来看队列里有没有新来的，直到排空。
//
// 最多有 maxInflight 批同时在路上，等上一批回音的时间里新来的命令照样能提交；Raft 自己保序，结果不会串。
// 上一批的日志还没落完盘时先等它落完：反正 Raft 落盘是排着队的，现在交出去也得排在后面；
// 等的这一会儿里到的命令会并进下一批，三个节点就都少落一次盘。落盘快的机器上这里几乎不等。
func (g *Group) commitQueue() {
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
			// 那一批没落盘就失败了（比如丢了主节点身份）就不用等了。
			if ch := g.m.logs.afterPersist(handed); ch != nil {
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
			if n > 0 && size+len(g.cq.q[n].raw) > MaxLog {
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
		handed = g.m.logs.persistSeq.Load()
		handDone = g.commitAsync(q, size)
		g.cq.mu.Unlock()
	}
}

// commitAsync 把一批命令提交出去，另起协程等结果、送结果；调用之后立刻返回，返回的通道在这一批有了结果后关闭。
// 调用时要持着 g.cq.mu。
func (g *Group) commitAsync(q []pending, size int) <-chan struct{} {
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

// commit 把排到的命令提交成一条日志，拿回每条命令各自的结果。只有一条就原样提交；有几条就装进一条 OpBatch 日志。
func (g *Group) commit(q []pending) ([]*model.Outcome, error) {
	raw := q[0].raw
	if len(q) > 1 {
		encs := make([][]byte, len(q))
		for i := range q {
			encs[i] = q[i].raw
		}
		batch := model.Command{Op: model.OpBatch, At: time.Now(), Head: model.EncodeBatch(encs)}
		raw = batch.Encode()
	}
	fut := g.r.Apply(raw, applyTimeout)
	if err := fut.Error(); err != nil {
		return nil, unavailable(err)
	}
	switch res := fut.Response().(type) {
	case *model.Outcome:
		return []*model.Outcome{res}, nil
	case model.OutcomeList:
		if len(res) == len(q) {
			return res, nil
		}
	}
	return nil, errors.New("raft: apply returned no result")
}

// unavailable 把 Raft 的「这次提交没成」翻译成对外的 503。
func unavailable(err error) error {
	switch {
	case errors.Is(err, raft.ErrNotLeader), errors.Is(err, raft.ErrLeadershipLost), errors.Is(err, raft.ErrRaftShutdown),
		errors.Is(err, raft.ErrEnqueueTimeout), errors.Is(err, raft.ErrLeadershipTransferInProgress):
		return model.ErrUnavailable
	}
	return err
}

// forward 把命令交给主节点。刚选举完或者本机刚启动时可能还不知道主节点是谁：本机自己发起的命令
// （hops 为 0）可以先发给加入地址、由收到的人转交；别的节点转来的只直接交给主节点，不再绕圈——
// 不然主节点还没选出来的时候，两台会把它互相推来推去，每一手都是一条新的 TCP 连接。
// 先问本机记着的主节点（不知道时问加入地址）；它不在了，再把各个副本、加入地址挨个问一遍，
// 谁当上了主节点谁答。转来转去都不行就等一会儿再试，最多等 waitLeader（别人转来的只等 passOnWait）。
func (g *Group) forward(ctx context.Context, raw []byte, hops int) (*model.Outcome, error) {
	if hops >= maxHops {
		return nil, model.ErrUnavailable
	}
	wait := waitLeader
	if hops > 0 {
		wait = passOnWait
	}
	deadline := time.Now().Add(wait)
	path := fmt.Sprintf("/v1/shard/%d/apply", g.ID())
	for round := 0; ; round++ {
		// 每一轮都重新看一眼主节点是谁：新的主节点选出来之后，下一轮就直接发给他。
		addrs := g.firstTargets(hops == 0)
		if round > 0 {
			addrs = append(addrs, g.otherTargets(ctx, addrs)...)
		}
		for _, addr := range addrs {
			var res model.Outcome
			st, err := g.m.post(ctx, addr, path, raw, hops+1, &res)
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

// firstTargets 是最先要问的地址：本机记着的主节点。主节点刚换人时这里记着的还是旧主节点，所以要留
// 问不到的后路（见 otherTargets）。allowBootstrap 是「不知道主节点时先问加入地址」。
func (g *Group) firstTargets(allowBootstrap bool) []string {
	var out []string
	if addr, ok := g.leaderAddr(); ok {
		out = append(out, addr)
	} else if allowBootstrap && g.m.bootstrap != "" {
		out = append(out, g.m.bootstrap)
	}
	return out
}

// otherTargets 是先问的那些问不到时接着问的：这个分区的各个副本和加入地址，去掉问过的和本机。
// 平时不走这一步，所以读路径上平时不多这一次查表。
func (g *Group) otherTargets(ctx context.Context, tried []string) []string {
	var out []string
	for _, addr := range g.m.candidates(ctx, g.ID()) {
		if addr == g.m.inner {
			continue
		}
		dup := false
		for _, t := range tried {
			dup = dup || t == addr
		}
		for _, t := range out {
			dup = dup || t == addr
		}
		if !dup {
			out = append(out, addr)
		}
	}
	return out
}

// ---- 状态机 ----

type groupFSM struct{ g *Group }

// halted 是状态机停机之后交回去的结果：等结果的人拿到它就知道这一条没有生效。
var halted = &model.Outcome{Err: &model.WireErr{Msg: "state machine halted"}}

func (f *groupFSM) Apply(l *raft.Log) interface{} {
	if l.Type != raft.LogCommand {
		return nil
	}
	g := f.g
	if g.halting.Load() {
		return halted
	}
	// 重启之后 Raft 库会把日志重新交过来（快照之后、引擎已经记下的那一段）。做过的不能再做一遍：
	// 建密钥、累计流量这类命令做两遍结果就错了。这里不能回头改「应用到了哪」：重放的序号都比它小。
	if l.Index <= g.applied.Load() {
		return &model.Outcome{}
	}
	cmd, _, err := model.DecodeCommand(l.Data)
	if err != nil {
		g.halt(fmt.Errorf("Raft 日志 %d 解析不了，本副本已经不可信: %w", l.Index, err))
		return halted
	}
	// 等这一条日志在本机落了盘再动状态机。主节点的日志是攒在后台写的（见 logStore.StoreLogs）；
	// 不等的话，状态机可能先记下一个断电之后日志里已经没有了的序号——重启以后这个序号会被当成「做过了」，
	// 以后新的日志再用到它就被吞掉了。日志已经在盘上的（从节点、重启后的重放）这里马上就过去。
	t0 := time.Now()
	if err := g.m.logs.waitDurable(g.m.logs.ctx, g.ID(), l.Index); err != nil {
		g.halt(fmt.Errorf("等第 %d 条日志落盘: %w", l.Index, err))
		return halted
	}
	g.waited = time.Since(t0) // 只有应用协程会走到这里，直接记在组上
	if h := g.testHold.Load(); h != nil {
		<-*h
	}
	res := g.applyLog(l.Index, &cmd)
	g.setApplied(l.Index)
	if d := time.Since(t0); d > slowOp {
		// 到了秒级就在警告里也说一声：这时候外面是一批请求一起卡住，光看 Debug 里的记录找不到它。
		lvl := slog.LevelDebug
		if d >= verySlow {
			lvl = slog.LevelWarn
		}
		g.log.Log(context.Background(), lvl, "应用一批日志很慢", "op", cmd.Op, "items", len(res), "ms", d.Milliseconds(),
			"durableMs", g.waited.Milliseconds(), "txMs", (d - g.waited).Milliseconds())
	}
	if cmd.Op == model.OpBatch {
		return model.OutcomeList(res)
	}
	return res[0]
}

// StoreConfiguration 是 Raft 库在成员变更的日志生效时调的——它对这类日志不调 Apply。这里同样要记
// 「应用到了哪」：对齐时拿主节点的提交位置比，漏记一条，从节点上的读请求就一直白等到超时（见 Barrier）。
func (f *groupFSM) StoreConfiguration(index uint64, _ raft.Configuration) {
	f.g.setApplied(index)
}

// caughtUp 说的是本机是不是已经应用到了 index 或之后。只看本机状态机真正做到的位置。
// Raft 库自己记的「应用到了哪」不能用：processLogs 把一批日志交给应用线程，转头就把那批的最后一条
// 记成已应用（hashicorp/raft raft.go 的 processLogs 末尾），状态机这时可能还没动——信它，刚写到主节点的
// 数据马上从别的节点读就会读到旧的。库不交给状态机的只有主节点一上台补的那条空日志：index 和它
// 下面还没应用的几条都是空日志时，等到它也没有意义，就算到了。
func (g *Group) caughtUp(index uint64) bool {
	done := g.applied.Load()
	for i := done + 1; i <= index; i++ {
		if !g.m.logs.isNoop(g.ID(), i) {
			return false // 这一条还没应用，库迟早把它交给状态机
		}
	}
	return true
}

// applyLog 在一个批次里应用一条日志，记下「应用到了哪」。里面某条命令出了预期内的错误（找不到、重名、配额）
// 只撤它自己写过的键，它前后的命令照常生效；磁盘满、IO 错误、日志本身解析不了这类说明本副本已经和别的节点
// 对不上的错误，整条不提交并停机。
func (g *Group) applyLog(index uint64, cmd *model.Command) []*model.Outcome {
	var cmds []model.Command
	if cmd.Op == model.OpBatch {
		// 先把每一条都解开再动引擎：日志本身有问题的话，不能带着半截去改数据。
		raws, err := model.DecodeBatch(cmd.Head)
		if err == nil && len(raws) == 0 {
			err = errors.New("里面一条命令都没有")
		}
		if err == nil {
			cmds = make([]model.Command, len(raws))
			for i, raw := range raws {
				if cmds[i], _, err = model.DecodeCommand(raw); err != nil {
					g.halt(fmt.Errorf("Raft 日志 %d 的第 %d 条解析不了，本副本已经不可信: %w", index, i, err))
					return []*model.Outcome{halted}
				}
			}
		}
		if err != nil {
			g.halt(fmt.Errorf("Raft 日志 %d 是一条合并日志，但解不开，本副本已经不可信: %w", index, err))
			return []*model.Outcome{halted}
		}
	} else {
		cmds = []model.Command{*cmd}
	}
	// 结果只有主节点用得着（要带回给提交的人）。别的节点上也照常算，只是不编成 JSON。
	want := g.isLeader()
	outs := make([]*model.Outcome, len(cmds))
	if want {
		for i := range outs {
			outs[i] = &model.Outcome{}
		}
	}
	tx := g.m.eng.newTx(g.Range())
	defer tx.Discard()
	// applied 记下每条命令是不是真的生效了：提交之后要把生效的告诉状态机（见 AfterCommitter）。
	applied := make([]bool, len(cmds))
	for i := range cmds {
		if cmds[i].Op == model.OpNoop {
			// 空命令只是为了让日志往前走（新分区试试能不能提交）：不碰状态机，状态机也不用认识它。
			if want {
				outs[i] = &model.Outcome{}
			}
			continue
		}
		tx.Begin()
		v, err := g.applier.Apply(tx, index, cmds[i])
		var fatal *model.FatalError
		if errors.As(err, &fatal) {
			g.halt(fmt.Errorf("状态机应用日志 %d（op %d）失败，本副本已经不可信: %w", index, cmds[i].Op, err))
			return []*model.Outcome{halted}
		}
		if err != nil {
			// 这一条没生效：只撤回它自己写过的键。
			tx.Rollback()
			if want {
				outs[i] = model.Rejected(err)
			}
			continue
		}
		applied[i] = true
		if want {
			outs[i] = model.OK(v)
		}
	}
	if err := tx.Commit(index); err != nil {
		g.halt(fmt.Errorf("状态机提交日志 %d 失败，本副本已经不可信: %w", index, err))
		return []*model.Outcome{halted}
	}
	g.churn.Add(int64(len(cmd.Head) + len(cmd.Data)))
	if end := tx.Resized(); len(end) != 0 {
		nr := g.Range()
		nr.End = append([]byte(nil), end...)
		g.rng.Store(&nr)
		g.log.Info("分区已缩小", "end", fmt.Sprintf("%x", nr.End))
	}
	if ac, ok := g.applier.(AfterCommitter); ok {
		for i := range cmds {
			if applied[i] {
				ac.AfterCommit(index, i, cmds[i])
			}
		}
	}
	return outs
}

// halt 让整个进程退出：这个副本已经和别的节点对不上了，带着错的数据继续跑只会更糟。
func (g *Group) halt(err error) {
	g.halting.Store(true)
	g.m.halt(fmt.Errorf("分区 %d: %w", g.ID(), err))
}

// ---- 快照与恢复 ----

// snapshotLoop 隔一阵看一眼该不该拍快照，该拍就拍。每个副本各拍各的，用不着和主节点对表：
// 要不要拍看的是自己手里的日志。
func (g *Group) snapshotLoop() {
	t := time.NewTicker(snapshotCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-g.done:
			return
		case <-t.C:
		}
		if g.halting.Load() || !g.shouldSnapshot() {
			continue
		}
		t0 := time.Now()
		f := g.r.Snapshot()
		err := f.Error()
		if err == nil {
			if meta, r, oerr := f.Open(); oerr == nil {
				_ = r.Close()
				g.snapIndex.Store(meta.Index)
				g.churnAtSnap.Store(g.churn.Load())
				g.log.Info("分区拍了快照", "index", meta.Index, "bytes", meta.Size, "ms", time.Since(t0).Milliseconds())
			} else {
				err = oerr
			}
		}
		if err != nil && !errors.Is(err, raft.ErrNothingNewToSnapshot) {
			g.log.Warn("拍快照失败", "err", err)
		}
	}
}

// shouldSnapshot 说明现在该不该拍：离上一份快照日志不够长就不拍；够长了再看字节数——内联对象多的分区
// 几万条就攒了几百 MB，只有元数据的分区几万条才几 MB，按同一个条数一刀切不合理。条数另有一个上限，
// 不然只有元数据的分区会一直不拍，重启回放日志没完。
func (g *Group) shouldSnapshot() bool {
	delta := g.r.LastIndex() - g.snapIndex.Load()
	if delta < snapshotMinEntries {
		return false
	}
	if delta >= snapshotMaxEntries {
		return true
	}
	return g.churn.Load()-g.churnAtSnap.Load() >= snapshotBytes
}

// Snapshot 不在这里导出：它在状态机线程上执行，导出期间新日志应用不了，读请求的对齐也跟着等。
// 这里只交出一个句柄，真正的导出放到 Persist 里做，那是 Raft 库另起的协程。
func (f *groupFSM) Snapshot() (raft.FSMSnapshot, error) { return &groupSnapshot{g: f.g}, nil }

type groupSnapshot struct{ g *Group }

// Persist 把这个分区的键值导出成一份流交给 Raft 去存。
//
// 导出是在 Raft 另起的协程里做的，这时候状态机已经又往前应用了一些，所以导出来的内容不早于
// Raft 给这份快照标的序号。流里带着引擎自己记的「应用到了哪」，收到的人按它对齐；
// 内容新一点不会出错（之后的日志会被跳过）；反过来内容比序号旧才会丢日志，那种情况不会出现。
func (s *groupSnapshot) Persist(sink raft.SnapshotSink) error {
	g := s.g
	g.dumping.Store(true)
	defer g.dumping.Store(false)
	t0 := time.Now()
	// 先把引擎里记的位置落盘，并且保证它不早于这份快照的序号：收到快照的人要靠它跳过重放的日志。
	// 这一次落盘同时把之前所有没落盘的提交都带下去了。
	// 位置取导出开始时的 applied：它一定不早于 Raft 给这份快照标的序号（序号在状态机线程上取，导出在它之后）。
	index := g.applied.Load()
	if err := g.m.eng.pinMarker(g.ID(), index); err != nil {
		sink.Cancel()
		return err
	}
	// 限速写（见 pacer.go）：导出慢一点没关系，它在自己的协程里；日志落盘被它挤住才是事故。
	if err := g.m.eng.Dump(g.Range(), index, &pacer{w: sink}); err != nil {
		sink.Cancel()
		return err
	}
	if err := sink.Close(); err != nil {
		return err
	}
	if d := time.Since(t0); d > slowOp {
		g.log.Debug("拍快照很慢", "ms", d.Milliseconds(), "applied", index)
	}
	return nil
}

// Release 是 Raft 库在快照发送完之后调用的，这里没有要释放的东西。
func (s *groupSnapshot) Release() {}

// Restore 用主节点发来的快照整体替换这个分区在本机的数据，之后的日志接着在它上面回放。
// 恢复期间这段范围不能读：新的读请求会被告知「正在恢复」，恢复开始之前就在读的请求看着的是恢复之前的状态。
func (f *groupFSM) Restore(r io.ReadCloser) error {
	g := f.g
	defer r.Close()
	g.restoring.Store(true)
	defer g.restoring.Store(false)
	// 本机的数据已经不比这份快照旧时，Restore 只看文件头、不读剩下的内容。
	_, now, err := g.m.eng.Restore(g.Range(), r)
	if err != nil {
		return fmt.Errorf("分区 %d 从快照恢复失败: %w", g.ID(), err)
	}
	// 快照里记着「应用到了哪」，本机的进度跟着对齐：不然恢复之后第一次对齐会白等到下一条日志。
	g.setApplied(now)
	g.log.Info("分区已从快照恢复", "applied", now)
	return nil
}

// ---- 读对齐 ----

// Barrier 等本机追上主节点已经提交的日志，保证在从节点上读到的不会比客户端刚写完的旧。
// 在主节点上什么都不用做（写命令回包之前主节点自己已经应用了它）；从节点上问不到主节点提交到哪了、
// 或者 barrierWait 之内没追上，就回错误——调用方不拿本机可能已有的旧数据回话，而是请别的节点读。
func (g *Group) Barrier(ctx context.Context) error {
	if g.isLeader() {
		if traceReads {
			g.log.Info("读在主节点上", "applied", g.applied.Load(), "commit", g.r.CommitIndex(), "last", g.r.LastIndex())
		}
		return nil
	}
	t0 := time.Now()
	ctx, cancel := context.WithTimeout(ctx, barrierWait)
	defer cancel()
	// 这个分区只有本机一票时主节点只能是本机：刚重启那一小会儿还没当上，等它当上，不把读拒掉。
	if g.soleVoter() {
		err := g.awaitLeadership(ctx)
		if traceReads {
			g.log.Info("等本机当上主节点", "err", err, "us", time.Since(t0).Microseconds())
		}
		return err
	}
	target, err := g.leaderCommit(ctx)
	if err != nil {
		g.warnUnaligned(err)
	}
	if err == nil {
		if err = g.waitApplied(ctx, target); err != nil && ctx.Err() != nil {
			g.warnSlowBarrier(target)
		}
	}
	if traceReads {
		g.log.Info("读对齐", "target", target, "err", err, "applied", g.applied.Load(), "raftApplied", g.r.AppliedIndex(),
			"last", g.r.LastIndex(), "leader", g.Leader(), "us", time.Since(t0).Microseconds())
	}
	return err
}

// soleVoter 说的是这个分区的投票副本只有本机一台。
func (g *Group) soleVoter() bool {
	servers := g.r.GetConfiguration().Configuration().Servers
	return len(servers) == 1 && string(servers[0].ID) == g.m.id
}

// Aligned 报告本机此刻能不能替这个分区服务：本机是主节点，或者已经追上主节点提交的日志。
// 最多等 ctx 这么久；问不到主节点、没追上都是 false。给就绪探针用，不记日志。
func (g *Group) Aligned(ctx context.Context) bool {
	if g.r == nil || !g.HadLeader() {
		// 这个组打开之后还没有过主节点：刚启动，或者还没入群。
		return false
	}
	if g.isLeader() {
		return true
	}
	if g.soleVoter() {
		return g.awaitLeadership(ctx) == nil
	}
	target, err := g.leaderCommit(ctx)
	if err != nil {
		return false
	}
	return g.waitApplied(ctx, target) == nil
}

// awaitLeadership 等本机当上主节点，最多等到 ctx 结束。
func (g *Group) awaitLeadership(ctx context.Context) error {
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for !g.isLeader() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %v", model.ErrUnavailable, ctx.Err())
		case <-t.C:
		}
	}
	return nil
}

// traceReads：设了 ARKOS_TRACE_READS 就把每一次读对齐打进日志，用来排查「刚写完就从别的节点读不到」。
var traceReads = os.Getenv("ARKOS_TRACE_READS") != ""

// warnUnaligned 是「这次读在本机对齐不上」时的告警：主节点联系不上，或者本机落后太多、两秒没追上。
// 这次的读会交给别的节点做（见 Manager.Read）。每个分区每秒最多告警一回，免得主节点不在的时候刷屏。
func (g *Group) warnUnaligned(err error) {
	const every = time.Second
	if last := g.unalignedWarnAt.Load(); last > 0 && time.Since(time.Unix(0, last)) < every {
		return
	}
	g.unalignedWarnAt.Store(time.Now().UnixNano())
	g.log.Warn("这次读在本机对齐不上，交给别的节点读",
		"err", err, "leader", g.Leader(), "applied", g.applied.Load(), "last", g.r.LastIndex())
}

// warnSlowBarrier 是对齐等满超时时的告警。Raft 自己记的应用位置已经不比 target 小、而这里记的还小，
// 就是这里漏记了；两个都不比 target 小、last 也够，说明等的那一下刚好错过；last 比 target 小，
// 是主节点的日志还没送到本机。
func (g *Group) warnSlowBarrier(target uint64) {
	const every = 10 * time.Second
	if last := g.barrierWarnAt.Load(); last > 0 && time.Since(time.Unix(0, last)) < every {
		return
	}
	g.barrierWarnAt.Store(time.Now().UnixNano())
	applied := g.applied.Load()
	kind := "none"
	var next raft.Log
	if err := (shardLogStore{s: g.m.logs, id: g.ID()}).GetLog(applied+1, &next); err == nil {
		kind = fmt.Sprintf("%d (%s)", next.Type, logTypeName(next.Type))
	}
	g.log.Warn("等本机追上主节点超时，这次读没有对齐", "target", target, "applied", applied,
		"raftApplied", g.r.AppliedIndex(), "last", g.r.LastIndex(), "next", kind)
}

func logTypeName(t raft.LogType) string {
	switch t {
	case raft.LogCommand:
		return "command"
	case raft.LogNoop:
		return "noop"
	case raft.LogAddPeerDeprecated:
		return "add-peer"
	case raft.LogRemovePeerDeprecated:
		return "remove-peer"
	case raft.LogBarrier:
		return "barrier"
	case raft.LogConfiguration:
		return "configuration"
	}
	return "unknown"
}

// setApplied 记下本机应用到了哪，并叫醒所有在等对齐的请求。只往前走：重启后重放的日志里，
// 有比引擎已经记下的那一条更早的。
func (g *Group) setApplied(index uint64) {
	for cur := g.applied.Load(); index > cur; cur = g.applied.Load() {
		if g.applied.CompareAndSwap(cur, index) {
			break
		}
	}
	if g.appliedWaiting.Load() == 0 {
		return
	}
	g.appliedMu.Lock()
	close(g.appliedCh)
	g.appliedCh = make(chan struct{})
	g.appliedMu.Unlock()
}

// waitApplied 等本机应用到 index 或之后。靠应用线程换通道来叫醒，不轮询；只有 Raft 库自己往前走了、
// 没人来叫的情况（主节点换了之后补的那条空日志），每 100 毫秒自己再看一眼。
func (g *Group) waitApplied(ctx context.Context, index uint64) error {
	for {
		g.appliedMu.Lock()
		ch := g.appliedCh
		if g.caughtUp(index) {
			g.appliedMu.Unlock()
			return nil
		}
		g.appliedWaiting.Add(1)
		g.appliedMu.Unlock()
		// 报上名之后再核一遍：应用线程可能刚好在报名之前看了一眼「没人在等」就没换通道。
		if g.caughtUp(index) {
			g.appliedWaiting.Add(-1)
			return nil
		}
		var err error
		select {
		case <-ch:
		case <-time.After(recheckEvery):
		case <-ctx.Done():
			err = ctx.Err()
		}
		g.appliedWaiting.Add(-1)
		if err != nil {
			return err
		}
	}
}

// ---- 主节点提交位置的通知 ----

// commitCall 是一次「问主节点提交到哪了」。读请求每个都要对齐一次，高并发时各问各的，
// 从节点到主节点之间就全是重复的小请求；同时到的请求共用一次询问。
type commitCall struct {
	done  chan struct{}
	index uint64
	err   error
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
func (g *Group) leaderCommit(ctx context.Context) (uint64, error) {
	// 刚问满了也没人答、组里到现在还没记下主节点：不用再问一遍。记下主节点了（选出新的了，或者原来的回来了）
	// 就不走这条，照旧去问——问到的提交位置才是对齐要用的。
	if gone := g.leaderGone.Load(); gone != 0 && g.Leader() == "" && time.Since(time.Unix(0, gone)) < leaderGoneMemo {
		g.leaderGone.Store(time.Now().UnixNano())
		return 0, ErrNoLeader
	}
	g.commitMu.Lock()
	first := g.commitCall
	g.commitMu.Unlock()
	if first != nil {
		_, err := first.result(ctx)
		if errors.Is(err, ErrNoLeader) {
			// 那一次已经问满 leaderGoneWait、一台都没答上来：再问一遍还是没人答，不用让这个请求再多等一轮。
			return 0, err
		}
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
	if errors.Is(err, ErrNoLeader) {
		g.leaderGone.Store(time.Now().UnixNano())
	}
	c.finish(index, err)
	return index, err
}

// fetchCommit 向主节点要它当前的提交位置。超时自己带，不跟着发起人那个请求走：
// 发起人的连接断了，共用这次询问的其它请求不该跟着失败。
//
// 先问本机记着的主节点。主节点刚换人时这里记着的还是旧主节点，它已经不在了，所以问不到就按
// 「各个副本、加入地址」挨个问：谁当上了主节点谁答，别的会替着去问一声（见 Manager.handleCommit）。
// 每台最多等 askWait，一共不超过 barrierWait：主节点没了之后选新的要一到两秒，这段时间里一遍一遍地问，
// 谁当上了谁答。leaderGoneWait 之内一台都没答上来，就是选不出来（比如两台的集群停了一台），回 ErrNoLeader，
// 不占着这个请求等到 barrierWait。
func (g *Group) fetchCommit(ctx context.Context) (uint64, error) {
	if g.isLeader() {
		return max(g.r.CommitIndex(), g.r.AppliedIndex()), nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), barrierWait)
	defer cancel()
	asking := time.Now()
	path := fmt.Sprintf("/v1/shard/%d/commit", g.ID())
	var last error = model.ErrUnavailable
	for round := 0; ctx.Err() == nil; round++ {
		if time.Since(asking) >= leaderGoneWait {
			return 0, ErrNoLeader
		}
		if round > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(recheckEvery):
			}
		}
		// 每一轮都重新看一眼主节点是谁（同 forward）。
		addrs := g.firstTargets(true)
		if round > 0 {
			addrs = append(addrs, g.otherTargets(ctx, addrs)...)
		}
		for _, addr := range addrs {
			if time.Since(asking) >= leaderGoneWait {
				return 0, ErrNoLeader
			}
			attempt, done := context.WithTimeout(ctx, askWait)
			var body struct {
				Index uint64 `json:"index"`
			}
			err := g.m.get(attempt, addr, path, &body)
			done()
			if err == nil {
				return body.Index, nil
			}
			last = err
			if ctx.Err() != nil {
				break
			}
		}
	}
	return 0, last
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
func (g *Group) notifyCommit() {
	if !g.isLeader() {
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
func (g *Group) leaderAddr() (string, bool) {
	if g.r == nil {
		return "", false
	}
	_, id := g.r.LeaderWithID()
	if id == "" {
		return "", false
	}
	if string(id) == g.m.id {
		return g.m.inner, true
	}
	addr, err := g.m.ServerAddr(id)
	return string(addr), err == nil && addr != ""
}

// ---- 成员管理 ----

// Leader 给出主节点的名字；还不知道时是空的。
func (g *Group) Leader() string {
	_, id := g.r.LeaderWithID()
	if id != "" {
		g.hadLeader.Store(true)
	}
	return string(id)
}

// HadLeader 说明本机这次打开这个组之后它有没有过主节点（自己当过也算）。OpenSince 是打开的时间。
func (g *Group) HadLeader() bool {
	return g.hadLeader.Load() || (g.r != nil && g.r.State() == raft.Leader)
}

// OpenSince 给出本机这次打开这个组的时间。
func (g *Group) OpenSince() time.Time { return g.opened }

// Peers 列出这个分区现在的成员。
func (g *Group) Peers() []Peer {
	fut := g.r.GetConfiguration()
	if fut.Error() != nil {
		return nil
	}
	servers := fut.Configuration().Servers
	out := make([]Peer, 0, len(servers))
	for _, s := range servers {
		out = append(out, Peer{ID: string(s.ID), Addr: string(s.Address), Voter: s.Suffrage == raft.Voter})
	}
	return out
}

// changeMember 只能在主节点上调。变更生效（过半数落盘）才返回；新副本要等它自己把日志追上，
// 调用方用 Status 去问它本人。
func (g *Group) changeMember(ch MemberChange, timeout time.Duration) error {
	id, addr := raft.ServerID(ch.ID), raft.ServerAddress(ch.Addr)
	var fut raft.Future
	switch ch.Action {
	case "add":
		if ch.Voter {
			// 不投票的副本要提成有投票权的，先确认它把日志追上了
			ctx, cancel := context.WithTimeout(context.Background(), promoteWait+2*time.Second)
			err := g.awaitCaughtUp(ctx, ch.ID, ch.Addr)
			cancel()
			if err != nil {
				return err
			}
			fut = g.r.AddVoter(id, addr, 0, timeout)
		} else {
			fut = g.r.AddNonvoter(id, addr, 0, timeout)
		}
	case "remove":
		fut = g.r.RemoveServer(id, 0, timeout)
	case "demote":
		fut = g.r.DemoteVoter(id, 0, timeout)
	default:
		return fmt.Errorf("unknown member action %q", ch.Action)
	}
	if err := fut.Error(); err != nil {
		return unavailable(err)
	}
	return nil
}

// ErrNotCaughtUp：要提成的副本还没把日志追上，过一会儿再试。
var ErrNotCaughtUp = errors.New("replica has not caught up yet")

// awaitCaughtUp 等一个不投票的副本把日志追上。投票权一给，凑多数派就要算上它：它要是还没跟上
// （组还没打开、快照还在收），主节点什么都提交不了，还会因为凑不齐多数派下台，之后谁都选不上。
// 它应用到的位置差不多贴着本机的最后一条日志才算跟上（差着的那些是正在路上、还没来得及应用的；
// 真没跟上的要落后成千上万条，还在收快照的时候更是差着整个分区）。
func (g *Group) awaitCaughtUp(ctx context.Context, _ string, addr string) error {
	deadline := time.Now().Add(promoteWait)
	for addr != "" {
		var st Status
		if err := g.m.get(ctx, addr, fmt.Sprintf("/v1/shard/%d/status", g.ID()), &st); err == nil && st.Applied+256 >= g.r.LastIndex() {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
	return ErrNotCaughtUp
}
