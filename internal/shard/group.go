package shard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"

	"arkos/internal/model"
)

const (
	// maxBatchCommands 是一条合并日志里最多放几条命令，字节数另由 MaxLog 封顶。
	maxBatchCommands = 256

	// MaxLog 是一条 Raft 日志（一条命令，或者合并起来的一批）允许的最大字节数。
	// 内联对象最大 64 KiB，所以一批能带上好几条小命令。
	MaxLog = 256 << 10

	applyTimeout = 10 * time.Second
	waitLeader   = 10 * time.Second
	// 提交通道上同一时刻最多放在路上的批数，以及这些批的命令字节总数上限。满了就等最旧的一批，
	// 不然一个写入洪峰会把内存吃光。
	maxInflight      = 16
	maxInflightBytes = 32 << 20

	// slowOp 是「慢操作」的门槛：状态机上的一步——应用一批日志、日志落盘、拍快照——平时都是
	// 几毫秒到十几毫秒，超过它说明卡在盘上了。不到门槛的都不记，免得刷屏。
	slowOp = 200 * time.Millisecond

	// commitNotifyEvery 是主节点「兜底」通知从节点「提交到哪了」的间隔上限，见 openGroup 里的说明。
	commitNotifyEvery = 5 * time.Millisecond

	// snapshotInterval / snapshotThreshold 是拍快照的间隔和门槛：隔这么久、并且应用了这么多条日志之后才拍。
	snapshotInterval  = 30 * time.Second
	snapshotThreshold = 8192
	// trailingLogs 是拍完快照之后还留在盘上的日志条数：新副本追日志、落后不多的副本补日志都靠它，
	// 不够的话主节点要发整份快照。
	trailingLogs = 10240
)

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

	// restoring 为真时引擎里这段范围正在被快照整体替换，新的读请求先等一等。
	restoring atomic.Bool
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

	// notifyPending 表示有人要求主节点「马上把提交位置告诉从节点」。同一时刻只做一次通知，
	// 做的过程中又来的要求并进去，见 notifyCommit。
	notifyPending atomic.Bool

	// cq 是主节点上的提交队列（见 committer）。
	cq committer
}

func (g *Group) ID() uint64      { return g.rng.Load().ID }
func (g *Group) Range() Range    { return *g.rng.Load() }
func (g *Group) Applied() uint64 { return g.applied.Load() }

func (g *Group) isLeader() bool { return g.r != nil && g.r.State() == raft.Leader }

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
	g = &Group{m: m, applier: applier, dir: dir, appliedCh: make(chan struct{}), log: m.log.With("shard", rng.ID)}
	g.rng.Store(&rng)
	g.rs = shardLogStore{s: m.logs, id: rng.ID}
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
	conf.SnapshotInterval = snapshotInterval
	conf.SnapshotThreshold = snapshotThreshold
	conf.TrailingLogs = trailingLogs
	if g.r, err = raft.NewRaft(conf, &groupFSM{g: g}, g.rs, g.rs, g.snaps, g.net); err != nil {
		g.close()
		return nil, err
	}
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
	return g.forward(ctx, raw, false)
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

// forward 把命令交给主节点。刚选举完或者本机刚启动时可能还不知道主节点是谁，那就先发给加入地址，
// 由收到的人转交；转来转去都不行就等一会儿再试，最多等 waitLeader。
// proxy 为 true 表示「这条命令是别的节点转来的」：只直接交给主节点，不再绕圈。
func (g *Group) forward(ctx context.Context, raw []byte, proxy bool) (*model.Outcome, error) {
	deadline := time.Now().Add(waitLeader)
	path := fmt.Sprintf("/v1/shard/%d/apply", g.ID())
	for {
		addr, ok := g.leaderAddr()
		if !ok && !proxy {
			addr, ok = g.m.bootstrap, g.m.bootstrap != ""
		}
		if ok {
			var res model.Outcome
			st, err := g.m.post(ctx, addr, path, raw, proxy, &res)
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
		if proxy || time.Now().After(deadline) {
			return nil, model.ErrUnavailable
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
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
	res := g.applyLog(l.Index, &cmd)
	g.setApplied(l.Index)
	if d := time.Since(t0); d > slowOp {
		g.log.Debug("应用一批日志很慢", "op", cmd.Op, "items", len(res), "ms", d.Milliseconds(),
			"durableMs", g.waited.Milliseconds(), "txMs", (d - g.waited).Milliseconds())
	}
	if cmd.Op == model.OpBatch {
		return model.OutcomeList(res)
	}
	return res[0]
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
	t0 := time.Now()
	// 先把引擎里记的位置落盘，并且保证它不早于这份快照的序号：收到快照的人要靠它跳过重放的日志。
	// 这一次落盘同时把之前所有没落盘的提交都带下去了。
	// 位置取导出开始时的 applied：它一定不早于 Raft 给这份快照标的序号（序号在状态机线程上取，导出在它之后）。
	index := g.applied.Load()
	if err := g.m.eng.pinMarker(g.ID(), index); err != nil {
		sink.Cancel()
		return err
	}
	if err := g.m.eng.Dump(g.Range(), index, sink); err != nil {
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
	// 本机的数据已经不比这份快照旧时，Restore 只把流读掉。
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
// 在主节点上什么都不用做；联系不上主节点就放行，调用方照常读本机已有的数据。
func (g *Group) Barrier(ctx context.Context) error {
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
func (g *Group) setApplied(index uint64) {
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
func (g *Group) waitApplied(ctx context.Context, index uint64) error {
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
func (g *Group) fetchCommit(ctx context.Context) (uint64, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	addr, ok := g.leaderAddr()
	if !ok {
		addr, ok = g.m.bootstrap, g.m.bootstrap != ""
	}
	if !ok {
		return 0, model.ErrUnavailable
	}
	var body struct {
		Index uint64 `json:"index"`
	}
	if err := g.m.get(ctx, addr, fmt.Sprintf("/v1/shard/%d/commit", g.ID()), &body); err != nil {
		return 0, err
	}
	return body.Index, nil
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
	return string(id)
}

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
