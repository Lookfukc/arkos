package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/objmeta"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
	"github.com/Lookfukc/arkos/internal/volume"
)

// ---- 控制循环 ----
//
// 两条循环各跑各的，都是每隔几秒一轮（有节点入群、有新分区、有卷要封口的时候会被叫醒）：
//
//	心跳（liveness）  自己还没进名册就登记（加入已有集群的，向对方发请求）；刷新名册里自己这一行
//	                  （磁盘、卷占的空间、最近一次心跳的时间）。这一条必须准时：别的节点超过
//	                  offlineAfter 没听到本机的心跳，就把本机当成离线的了。
//	收拾（pass）      开分区：根分区里登记了本机的分区，本机还没有组的就打开；然后每个节点做自己那份的事
//	                  （补拷卷、删不要的卷、封口、放弃过期的上传）；根分区的主节点多做几件：判离线、
//	                  建第一个分区、补分区和卷的副本、封掉没人写的卷、分裂、压实。
//
// 两条不合并成一条：收拾的事里有的很重（拷一个几个 GiB 的卷），挤在一起心跳就会迟到。

const (
	passEvery    = 5 * time.Second  // 控制循环多久跑一轮、心跳多久发一次
	beatBudget   = 5 * time.Second  // 一拍心跳最多花多久：发不出去就等下一拍
	offlineAfter = 15 * time.Second // 名册里的节点多久没心跳算离线（心跳也是每 passEvery 一次）
	removeAfter  = 10 * time.Minute // 节点离线多久才把它从分区、卷的名单里摘掉（早点回来就不用换人）
	maxVoters    = 3                // 一个分区最多几个有投票权的副本
	// assembleWait 是刚起群时「等根分区的成员都上线再建第一个对象分区」最多等多久。
	assembleWait = time.Minute
	// 起来之后探别的节点：最多探多久（见 probePeers），每次连多久、连不上隔多久再连。
	probeWindow  = 3 * time.Second
	probeTimeout = time.Second
	probeRetry   = 300 * time.Millisecond
	// trafficKeepDays 是流量记录留多少天（见 tidyRoot）。
	trafficKeepDays = 400
	// shardRepairBudget 是一轮里补分区副本这件事总共最多花的时间，shardChangeBudget 是其中给一个分区的。
	shardRepairBudget = 10 * time.Second
	shardChangeBudget = 3 * time.Second
	// slowStep 是后台整理的一步慢到要记一条日志的时长。节点刚起来那一阵「什么都不动」靠这条查。
	slowStep = 2 * time.Second
	// dropAfter 是卷的副本名单里去掉本机之后，本机这一份留多久再删（见 localDuties）。
	dropAfter = 5 * time.Minute
	// copyBudget 是后台拷一张卷最多花多久：几个 GiB 的卷在慢盘上也要拷得完。
	copyBudget = 2 * time.Hour
)

// shardCopies 是一个元数据分区要留在几台节点上。分区的多数派靠有投票权的副本来凑，两台凑不出容错：
// 只有两份、又各有一票时，任何一台停了这个分区就既不能写也不能读，要等那台回来。所以只要目标副本数
// 不是 1，节点够 3 台就留 3 份（都投票）；目标副本数只管数据卷。
func (e *Engine) shardCopies(nodes int) int {
	if e.Replicas() <= 1 {
		return min(1, nodes)
	}
	return min(maxVoters, nodes)
}

func (e *Engine) housekeeping(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		e.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-time.After(passEvery):
		}
	}
}

func (e *Engine) pass(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	e.passes.Add(1)
	// 入群和心跳在 liveness 里发。还没入群就先催一拍（测试会直接调 pass）；入不了群没什么可收拾的。
	if !e.joined.Load() {
		e.beat(ctx)
		if !e.joined.Load() {
			return
		}
	}
	// 「正在移出」的时候照常干自己的活，别人还要从本机拷数据，只是不再接新的写入（见 PutObject）。
	// 名册里是「已移出」的情况在 beat 里收工（进程据此退出，见 topology.go 的 Removed）。
	if e.leaving.Load() && e.every("leaving-note", time.Hour) {
		e.log.Warn("本机正在被移出集群：手上的数据挪到别的节点之后进程会退出")
	}
	e.probePeersOnce(ctx)
	e.noteNodeChanges()
	// 目标副本数：在别的节点上改过设置的、或者节点加减之后按节点数定的，都要在补副本之前对一遍（见 loadReplicas）。
	e.loadReplicas(ctx)
	e.step("reconcileShards", func() { e.reconcileShards(ctx) })
	e.step("localDuties", func() { e.localDuties(ctx) })
	e.step("releaseStuckCompactions", func() { e.releaseStuckCompactions(ctx) })
	if e.rootLeader() == e.id {
		e.step("leaderDuties", func() { e.leaderDuties(ctx) })
	}
}

// step 做后台整理的一步并计时，慢的记一条。
func (e *Engine) step(name string, fn func()) {
	started := time.Now()
	fn()
	if d := time.Since(started); d >= slowStep {
		e.log.Debug("后台整理的一步很慢", "step", name, "took", d.Round(time.Millisecond).String())
	}
}

// liveness 是心跳循环：每一拍入群、刷磁盘余量、发心跳。它和收拾的循环分开：收拾的事里有的很重
// （拷一个几个 GiB 的卷），挤在同一个循环里心跳就会迟到，别的节点超过 offlineAfter 没听到心跳就把本机
// 当成离线的了，把本机上的卷都挪走——活着的节点被当成死的，比修得慢糟糕得多。
func (e *Engine) liveness(ctx context.Context) {
	t := time.NewTicker(passEvery)
	defer t.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		e.beat(ctx)
		if d := time.Since(started); d >= slowStep {
			e.log.Debug("一拍心跳很慢", "took", d.Round(time.Millisecond).String())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// beat 发一拍心跳。一拍自己带限时，这一下发不出去就等下一拍，不占着不放。
// 控制循环也会调它（见 pass），beatMu 让两头来的拍子一个一个来。
func (e *Engine) beat(parent context.Context) {
	e.beatMu.Lock()
	defer e.beatMu.Unlock()
	ctx, cancel := context.WithTimeout(parent, beatBudget)
	defer cancel()
	if err := e.ensureJoined(ctx); err != nil {
		var refused *shard.StatusError
		if errors.As(err, &refused) && refused.Status == http.StatusConflict {
			// 对方拒了入群（存储格式不一样）：重试多少次结果都一样，记一条错误让人看见，第一回记、之后每十分钟记一次。
			if e.every("join-refused", 10*time.Minute) {
				e.log.Error("入群被拒，本机和要加入的集群存储格式不一样：集群里所有节点要用同一个大版本的 arkos", "err", err)
			}
			return
		}
		if errors.Is(err, shard.ErrPeerKeyMismatch) {
			// 对面节点的口令和本机不一样：TLS 握手就过不去。重试多少次结果都一样，第一回记、之后每十分钟记一次。
			if e.every("join-secret", 10*time.Minute) {
				e.log.Error("入群没连上：本机和要加入的集群口令（ARKOS_CLUSTER_SECRET）不一致，所有节点要写成同一个值", "err", err)
			}
			return
		}
		e.log.Debug("还没入群，下一拍再试", "err", err)
		return
	}
	e.refreshDisk()
	// 名册里本机是「已移出」：集群已经不要本机的数据了，收工（进程据此退出，见 topology.go 的 Removed）。
	if e.selfStatus(ctx) == model.NodeRemoved {
		e.noteRemoved()
		return
	}
	if err := e.heartbeat(ctx); err != nil {
		e.log.Debug("心跳没记上", "err", err)
	}
	e.probePeersOnce(ctx)
}

// probePeersOnce 在本机这一次启动之后探一遍名册里的其它节点，只探一回。
func (e *Engine) probePeersOnce(ctx context.Context) {
	if time.Since(e.started) >= offlineAfter || !e.probeStarted.Swap(true) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, probeWindow)
	defer cancel()
	e.probePeers(ctx)
}

// probePeers 挨个探名册里心跳已经旧了的节点：连得上它的内部口就算在。各节点是陆续启动的，连不上就隔一会儿
// 再连，探了一阵还是连不上才算不在。结果记进 reach，给 alive 用；之后的在线与否看心跳。
func (e *Engine) probePeers(ctx context.Context) {
	nodes, err := e.nodeTable(ctx)
	if err != nil {
		return
	}
	targets := make(map[string]string)
	for _, n := range nodes {
		if n.ID != e.id && n.Status == model.NodeOnline && time.Since(n.LastSeen) > offlineAfter {
			targets[n.ID] = n.Addr
		}
	}
	reach := probeAddrs(ctx, targets)
	e.lmu.Lock()
	e.reach = reach
	e.probed = true
	e.lmu.Unlock()
}

// probeAddrs 挨个连这些地址（节点名 → 内部地址），连得上的才算在。同时探；连不上就隔一会儿再连，
// 到 ctx 结束还连不上才算不在。
func probeAddrs(ctx context.Context, targets map[string]string) map[string]bool {
	var mu sync.Mutex
	var wg sync.WaitGroup
	reach := make(map[string]bool, len(targets))
	for id, addr := range targets {
		wg.Add(1)
		go func(addr, id string) {
			defer wg.Done()
			for {
				if c, err := net.DialTimeout("tcp", addr, probeTimeout); err == nil {
					c.Close()
					mu.Lock()
					reach[id] = true
					mu.Unlock()
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(probeRetry):
				}
			}
		}(addr, id)
	}
	wg.Wait()
	return reach
}

// every 说明叫 name 的那件费事的事这一轮要不要做（每隔 interval 做一次）。
// 心跳循环里也会问，所以它用自己的锁，不等控制循环。
func (e *Engine) every(name string, interval time.Duration) bool {
	e.tickmu.Lock()
	defer e.tickmu.Unlock()
	if t, ok := e.tick[name]; ok && time.Since(t) < interval {
		return false
	}
	if e.tick == nil {
		e.tick = map[string]time.Time{}
	}
	e.tick[name] = time.Now()
	return true
}

// ---- 1. 入群 ----

type joinArgs struct {
	ID       string `json:"id"`
	Addr     string `json:"addr"`
	Hostname string `json:"hostname"`
	Version  string `json:"version"`
	// Format 是入群节点的存储格式版本（storageFormat）；旧版本不带这一项，读出来是 0。
	Format int `json:"format"`
}

// ensureJoined 确认本机在名册里。自己建群的直接登记；加入已有集群的向加入地址发请求，由对方登记并把自己加进根分区。
func (e *Engine) ensureJoined(ctx context.Context) error {
	in, err := localRoot(e, func(r *shard.Reader) (bool, error) {
		_, ok, err := root.GetNode(r, e.id)
		return ok, err
	})
	if err == nil && in {
		if !e.joined.Load() {
			e.joined.Store(true)
			e.loadReplicas(ctx) // 控制台改过的目标副本数记在设置里，以它为准
		}
		return nil
	}
	if e.join == "" {
		return e.registerSelf(ctx)
	}
	body, _ := json.Marshal(joinArgs{ID: e.id, Addr: e.m.Addr(), Hostname: hostname(), Version: e.version, Format: storageFormat})
	_, err = e.m.Request(ctx, e.join, http.MethodPost, "/v1/store/join", body)
	return err
}

// selfStatus 读名册里本机那一行的状态；还没登记返回空串。
func (e *Engine) selfStatus(ctx context.Context) string {
	st, err := localRoot(e, func(r *shard.Reader) (string, error) {
		n, ok, err := root.GetNode(r, e.id)
		if err != nil || !ok {
			return "", err
		}
		if n.Status == model.NodeRemoving {
			e.leaving.Store(true)
		}
		return n.Status, nil
	})
	if err != nil {
		return ""
	}
	return st
}

func (e *Engine) registerSelf(ctx context.Context) error {
	return proposeRoot(ctx, e, root.OpUpsertNode, root.NodeHead{N: e.selfNode()}, nil)
}

func (e *Engine) selfNode() model.Node {
	return model.Node{
		ID: e.id, Addr: e.m.Addr(), Hostname: hostname(), Version: e.version,
		StartedAt: e.started, LastSeen: now(), Status: model.NodeOnline, Voter: e.votesInRoot(),
		DiskTotal: e.diskTotal.Load(), DiskFree: e.diskFree.Load(), VolBytes: e.vols.Bytes(),
	}
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

// handleJoin：POST /v1/store/join。收到请求的节点把对方加进根分区（不投票的副本）并登记进名册。
func (e *Engine) handleJoin(w http.ResponseWriter, r *http.Request) {
	var in joinArgs
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in) != nil || !model.ValidNodeID(in.ID) || in.Addr == "" {
		writeErr(w, http.StatusBadRequest, errors.New("join request is malformed"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	// 存储格式不一样的节点不能进同一个集群：它们互相读不了对方的数据文件。旧版本不带格式版本（0），它们用的也是 v2。
	if in.Format != 0 && in.Format != storageFormat {
		err := fmt.Errorf("storage format mismatch: this cluster runs format v%d, node %s runs v%d; every node must run the same storage format", storageFormat, in.ID, in.Format)
		e.log.Error("节点入群被拒：存储格式和本集群不一样", "node", in.ID, "format", in.Format, "ours", storageFormat)
		writeErr(w, http.StatusConflict, err)
		return
	}
	if err := e.admit(ctx, in); err != nil {
		e.log.Warn("节点入群没办成", "node", in.ID, "err", err)
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	e.poke()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (e *Engine) admit(ctx context.Context, in joinArgs) error {
	if g := e.m.Group(shard.Root); g != nil && !slices.ContainsFunc(g.Peers(), func(p shard.Peer) bool { return p.ID == in.ID }) {
		if err := e.m.ChangeMember(ctx, shard.Root, shard.MemberChange{Action: "add", ID: in.ID, Addr: in.Addr, Voter: false}); err != nil {
			return fmt.Errorf("add %s to the root shard: %w", in.ID, err)
		}
	}
	known, err := localRoot(e, func(r *shard.Reader) (bool, error) {
		_, ok, err := root.GetNode(r, in.ID)
		return ok, err
	})
	if err == nil && known {
		return nil // 名册里已经有它：它自己会心跳，别把它启动时刻冲掉
	}
	return proposeRoot(ctx, e, root.OpUpsertNode, root.NodeHead{N: model.Node{
		ID: in.ID, Addr: in.Addr, Hostname: in.Hostname, Version: in.Version,
		LastSeen: now(), Status: model.NodeOnline,
	}}, nil)
}

// ---- 2. 心跳 ----

func (e *Engine) heartbeat(ctx context.Context) error {
	return proposeRoot(ctx, e, root.OpHeartbeat, root.HeartbeatHead{
		ID: e.id, DiskTotal: e.diskTotal.Load(), DiskFree: e.diskFree.Load(), VolBytes: e.vols.Bytes(), Behind: e.lagging(),
	}, nil)
}

// ---- 3. 打开分区 ----

// reconcileShards 让本机打开根分区里登记了本机的那些分区；名单里已经没有本机的，组关掉。
func (e *Engine) reconcileShards(ctx context.Context) {
	list, err := e.loadShards(ctx)
	if err != nil {
		return
	}
	addrs, _ := e.nodeAddrs(ctx)
	for _, s := range list {
		id := shardID(s)
		g := e.m.Group(id)
		if !slices.Contains(s.Replicas, e.id) {
			if g != nil {
				if err := e.m.Drop(id); err != nil {
					e.log.Warn("关分区失败", "shard", id, "err", err)
				}
			}
			continue
		}
		if g != nil {
			continue
		}
		if e.overlapsOpen(s) {
			continue // 刚分裂出来的右半：本机管着的那半还没切开，先不建（见 split.go）
		}
		if err := e.m.Ensure(e.shardRange(s), true); err != nil {
			e.log.Warn("打开分区失败", "shard", id, "err", err)
			continue
		}
		if slices.Index(s.Replicas, e.id) != 0 {
			continue // 建群由名单里排最前的那个节点做，其余的只打开等着
		}
		peers := make([]shard.Peer, 0, len(s.Replicas))
		for i, nid := range s.Replicas {
			peers = append(peers, shard.Peer{ID: nid, Addr: addrs[nid], Voter: i < s.Voters})
		}
		if err := e.m.Bootstrap(id, peers); err != nil {
			e.log.Debug("分区建群没办成（多半是已经建过了）", "shard", id, "err", err)
		}
	}
}

// ---- 4a. 每个节点自己做的事 ----

// volumeDuty 是本机这一轮对一张卷要做的事。
type volumeDuty int

const (
	dutyNone      volumeDuty = iota // 什么都不做
	dutyRetire                      // 本机是它的副本：把还活着的数据搬走（见 retireVolume）
	dutyDrop                        // 本机不是它的副本：把本机这一份删掉
	dutyResync                      // 本机该有一份却没有，或者缺了一段：从别的副本拷
	dutyCheckTail                   // 本机是副本、有这一份：核对是不是和主副本一样长
	dutyDropLater                   // 名单里刚没有本机：留一会儿再删
	dutyWaitCopy                    // 该有一份却没有，可它刚建、还在写：先等主副本推过来
)

// volumeDutyFor 按卷表里这张卷（v）、本机是不是它的副本（名单里有没有 self）、本机有没有这一份（have）、
// 本机是不是正在被移出（leaving）、本机这一份是不是缺了一段（behind），说出本机该做什么。
//
// 本机是主副本的卷什么都不做：记录都从主副本推出去，主副本这一份不会比谁短。以前主副本也会被当成
// 落后的副本去「补尾巴」「整卷重拷」，结果把自己的文件换成了副本那一份，还没推出去的尾巴跟着丢了。
func volumeDutyFor(v model.Volume, self string, have, leaving, behind bool) volumeDuty {
	mine := slices.Contains(v.Replicas, self)
	switch {
	case v.State == model.VolRetiring && mine:
		return dutyRetire
	case v.State == model.VolRetiring && have:
		return dutyDrop
	case v.Primary == self && have:
		return dutyNone
	case !mine:
		if have {
			return dutyDropLater
		}
		return dutyNone
	case leaving:
		// 本机正在被移出：不再往本机拷新的卷，只等着别人把本机现有的拷走。
		return dutyNone
	case !have && (v.State != model.VolOpen || time.Since(v.Created) > compactWait):
		// 本机该有一份却没有。还在写的卷先等主副本推；等了一阵还没有（多半是建卷的时候本机正好不在），就整卷拷。
		return dutyResync
	case !have:
		return dutyWaitCopy
	case behind:
		return dutyResync
	}
	return dutyCheckTail
}

func (e *Engine) localDuties(ctx context.Context) {
	vols, err := localRoot(e, root.ListVolumes)
	if err != nil {
		return
	}
	e.step("volumes", func() {
		for _, v := range vols {
			mine := slices.Contains(v.Replicas, e.id)
			have := e.vols.Has(v.ID)
			if !mine || v.State == model.VolRetiring {
				e.clearLag(v.ID)
			}
			if mine {
				e.clearOffList(v.ID)
			}
			if v.Primary == e.id && have && v.State != model.VolRetiring {
				// 本机是主副本：记录都从本机推出去，本机这一份不会比谁短。背上的「短了」「缺了一段」都去掉。
				e.clearLag(v.ID)
				e.vols.ClearBehind(v.ID)
			}
			if v.Primary != e.id && e.vols.Owns(v.ID) && v.State != model.VolRetiring {
				// 卷表里写着别的节点才是主副本，本机却也在往这个卷里写：两边都当自己是主副本。以卷表为准——
				// 本机停止往里写，这一份整个换成主副本那一份。两边各写各的还互相推，两边这份都会对不上。
				e.log.Error("卷表里本机不是这个卷的主副本，本机却在往里写：停止写入，换成主副本那一份", "vol", v.ID, "primary", v.Primary)
				e.vols.Relinquish(v.ID, fmt.Errorf("卷表里 %s 才是卷 %s 的主副本", v.Primary, v.ID))
				if have {
					e.resyncVolume(ctx, v, true)
				}
				continue
			}
			switch volumeDutyFor(v, e.id, have, e.leaving.Load(), e.vols.Behind(v.ID)) {
			case dutyRetire:
				e.retireVolume(ctx, v)
			case dutyDrop:
				e.dropVolume(v.ID)
			case dutyResync:
				e.resyncVolume(ctx, v, false)
			case dutyCheckTail:
				// 本机有这个卷：核对它是不是真的和主副本一样长（见 checkTail）。
				e.checkTail(ctx, v)
			case dutyDropLater:
				// 名单里已经没有本机（副本换人了）：本机这一份删掉。先留一会儿再删——名单刚改的那一会儿新副本
				// 多半还没拷完，本机要是被误判成离线了，名单还会改回来；这会儿就删，这个卷可能一份在线的都不剩了。
				if v.Primary == e.id {
					// 卷表里本机是主副本、名单里却没有本机：两处不一致，这一份不能删，等根分区的主节点把名单改对。
					if e.every("stuck:"+v.ID, time.Hour) {
						e.log.Warn("卷表里本机是主副本，名单里却没有本机：先不删本机这一份", "vol", v.ID)
					}
					continue
				}
				if time.Since(e.offListSince(v.ID)) >= dropAfter {
					e.dropVolume(v.ID)
					e.clearOffList(v.ID)
				}
			}
		}
	})
	e.semu.Lock()
	waiting := make([]string, 0, len(e.seals))
	for id := range e.seals {
		waiting = append(waiting, id)
	}
	e.semu.Unlock()
	e.step("seals", func() {
		for _, id := range waiting {
			e.sealVolume(ctx, id)
		}
	})
	e.step("sweepVolumes", func() { e.sweepVolumes(vols) })
	e.step("sealIdleVolumes", func() { e.sealIdleVolumes(ctx, vols) })
	// 压实看的是「本机是不是这个卷的主副本」，和根分区谁是主节点没关系，所以每台都跑。卷的主副本是
	// 建它的那台节点自己，只让根分区的主节点跑的话，别的节点建的卷封了口也永远没人压、地方一直占着。
	e.step("compactVolumes", func() { e.compactVolumes(ctx) })
	e.step("expireUploads", func() { e.expireUploads(ctx) })
	e.bmu.Lock()
	flagged := len(e.badv) > 0
	e.bmu.Unlock()
	if flagged {
		e.step("repairVolumes(mine)", func() { e.repairVolumes(ctx, true) })
	}
	// 量大小、分裂按的是「本机是不是这个分区的主节点」，和根分区谁是主节点没关系，所以每台都跑。
	// 放在根分区的主节点那里跑的话，两边的主节点不是同一台时（整群重启之后多半如此），刚分出来的
	// 分区在表里就一直量不出大小。
	e.step("splitShards", func() { e.splitShards(ctx) })
}

// sweepVolumes 删掉本机上卷表里已经没有的卷文件。正常情况下不会有（名单里少了本机的时候上面就删了），
// 这是兜底：删到一半崩了、或者记录先没了文件还在，都不能让那块磁盘一直占着。
// 刚建不久的文件不动：建卷的时候文件先落地、记录晚一步才提交，正在写的那个卷也在表里了。
func (e *Engine) sweepVolumes(vols []model.Volume) {
	known := make(map[string]bool, len(vols))
	for _, v := range vols {
		known[v.ID] = true
	}
	for _, id := range e.vols.List() {
		if known[id] || e.writing(id) {
			continue
		}
		if mt := e.vols.ModTime(id); !mt.IsZero() && time.Since(mt) < compactWait {
			continue
		}
		e.log.Warn("卷表里没有这个卷，可本机有它的文件：删掉", "vol", id)
		e.dropVolume(id)
	}
}

// dropVolume 删掉本机上一个卷（文件和索引）。
func (e *Engine) dropVolume(id string) {
	e.closeIndex(id)
	os.Remove(indexPath(e.dir, id))
	if err := e.vols.Remove(id); err != nil && !os.IsNotExist(err) {
		e.log.Warn("删卷失败", "vol", id, "err", err)
	}
}

// offListSince 是卷的名单里上一回开始没有本机的时刻（归 cmu 管）。clearOffList 把它清掉。
func (e *Engine) offListSince(vol string) time.Time {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	if t, ok := e.left[vol]; ok {
		return t
	}
	if e.left == nil {
		e.left = map[string]time.Time{}
	}
	e.left[vol] = time.Now()
	return e.left[vol]
}

func (e *Engine) clearOffList(vol string) {
	e.cmu.Lock()
	delete(e.left, vol)
	e.cmu.Unlock()
}

// beginCopy 记下「本机正在后台拷这张卷」，已经在拷就返回假；endCopy 结束这一回。
func (e *Engine) beginCopy(vol string) bool {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	if e.copying == nil {
		e.copying = map[string]bool{}
	}
	if e.copying[vol] {
		return false
	}
	e.copying[vol] = true
	return true
}

func (e *Engine) endCopy(vol string) {
	e.cmu.Lock()
	delete(e.copying, vol)
	e.cmu.Unlock()
}

// resyncVolume 把卷从别的副本整卷拷过来：本机该有一份却没有，或者中间缺了一段（refit 为真是把本机这一份
// 整个换掉）。在后台拷，不占控制循环的这一轮：拷一个几个 GiB 的卷要几十秒，挡在那一轮里心跳都发不出去。
// 同一个卷一分钟最多起一次，没拷完不重复起：拷一次要传完整个卷，失败了还一轮一轮地重试没有意义。
func (e *Engine) resyncVolume(ctx context.Context, v model.Volume, refit bool) {
	if v.Primary == e.id && e.vols.Has(v.ID) {
		// 本机是主副本：它的记录都是从本机推出去的，本机这一份就是基准，不能拿副本那一份来换。
		e.log.Error("想拿别处的卷来换掉本机主副本的这一份，没有做", "vol", v.ID, "refit", refit)
		return
	}
	if !e.every("resync:"+v.ID, time.Minute) || !e.beginCopy(v.ID) {
		return
	}
	src := e.replicaAddr(ctx, v)
	if src == "" {
		e.endCopy(v.ID)
		return
	}
	go func() {
		defer e.endCopy(v.ID)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), copyBudget)
		defer cancel()
		var err error
		if refit {
			err = e.vols.Refit(ctx, src, v.ID)
		} else {
			err = e.vols.Sync(ctx, src, v.ID)
		}
		switch {
		case err == nil:
			e.log.Info("补拷卷拷完了", "vol", v.ID, "from", src, "refit", refit)
		case errors.Is(err, volume.ErrGone):
			// 来源上已经没有这个卷（它那边刚清掉了一个退场的卷，或者本机的名册还没跟上）。
			// 等下一轮：要么别的来源有，要么名单改了、本机不再需要它。
			e.log.Info("要拷的卷在来源节点上已经没有了，稍后再试", "vol", v.ID, "from", src)
		case errors.Is(err, context.Canceled):
		default:
			e.log.Warn("补拷卷没办成，下一轮再试", "vol", v.ID, "from", src, "refit", refit, "err", err)
		}
	}()
}

const (
	// tailWait 是「本机这一份比主副本短」要连续多久才算数：正在写的卷，一批记录推到副本要一点时间，
	// 刚短的先不报。短满这么久还短，才随心跳报上去（见 lagging）。
	tailWait = 15 * time.Second
	// askWait 是短了多久就让主副本把差的推过来。比 tailWait 早：节点刚回来那一阵它的副本都是短的，
	// 早一点补，多半补完了还没到该报的时候。
	askWait = 5 * time.Second
	// refitAfter 是短了多久还没补上就改成整卷重新拷。
	refitAfter = 5 * time.Minute
	// sealedCheck 是封了口的卷多久核对一次条数：不会再写进去，核对过一次就一直是对的。
	sealedCheck = 5 * time.Minute
)

// checkTail 核对名单里的副本是不是真的全：拿本机这一份和主副本比条数，短了就补。
// 副本被换出去又换回来的时候，本机可能还留着换出去之前的那一份：文件是完好的，只是短了一截，
// 既不算「没有」也不算「缺了一段」，不核对就一直短着——主副本这时坏了，短的那部分数据就没了。
// 正在写的卷每一轮核对一次（一个小请求）；短了一小会儿就先让主副本把缺的推过来（只传差的那一截），
// 补齐了马上把「短了」的记录去掉（见 watchTail）；过了几分钟还短就整卷重新拷。
// 短着的卷数随心跳报上去（见 lagging），集群概况里看得见。
func (e *Engine) checkTail(ctx context.Context, v model.Volume) {
	if v.Primary == e.id {
		e.noteLag(v.ID, 0) // 本机是主副本：不会比谁短
		return
	}
	wait := tailWait
	if v.State != model.VolOpen {
		wait = 0 // 封了口的卷不会再长，短了就是真的短了
	}
	if !e.every("tail:"+v.ID, wait) {
		return
	}
	src := e.replicaAddr(ctx, v)
	if src == "" {
		e.noteLag(v.ID, 0) // 没有别的在线副本可比，说不上短不短
		return
	}
	gap, err := e.vols.Gap(ctx, src, v.ID)
	if err != nil {
		if errors.Is(err, volume.ErrGone) {
			e.noteLag(v.ID, 0)
		} else {
			e.log.Debug("问主副本的卷到第几条没问成", "vol", v.ID, "from", src, "err", err)
		}
		return
	}
	if gap == 0 {
		e.noteLag(v.ID, 0)
		return
	}
	since := e.noteLag(v.ID, gap)
	if time.Since(since) >= askWait && e.every("catch:"+v.ID, time.Minute) {
		e.log.Warn("本机的一份卷比主副本短，让主副本把差的推过来", "vol", v.ID, "from", src, "missing", gap, "since", time.Since(since).Round(time.Second))
		if err := e.vols.CatchUp(ctx, src, v.ID); err != nil {
			e.log.Warn("让主副本补推没办成，下一轮再试", "vol", v.ID, "from", src, "err", err)
		} else if time.Since(since) >= refitAfter && e.every("refit:"+v.ID, refitAfter) {
			e.log.Warn("补尾巴没用，整卷重新拷", "vol", v.ID, "from", src, "missing", gap)
			e.resyncVolume(ctx, v, true)
		}
	}
	e.watchTail(src, v.ID)
}

// watchTail 隔一会儿核对一次短着的卷，补齐了就把「短了」的记录去掉，不等下一轮核对
// （正在写的卷两轮之间隔 tailWait）：节点刚回来那阵，卷其实已经补齐了，集群概况里不该还报着「落后」。
// 推是对方在后台做的，这里只看结果。同一个卷同时只看一回；看到下一轮核对为止，还短就由下一轮接着看。
func (e *Engine) watchTail(src, vol string) {
	e.lmu.Lock()
	if e.watching[vol] {
		e.lmu.Unlock()
		return
	}
	if e.watching == nil {
		e.watching = map[string]bool{}
	}
	e.watching[vol] = true
	e.lmu.Unlock()
	go func() {
		defer func() {
			e.lmu.Lock()
			delete(e.watching, vol)
			e.lmu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), tailWait+2*time.Second)
		defer cancel()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			gap, err := e.vols.Gap(ctx, src, vol)
			if err != nil {
				return
			}
			if gap == 0 {
				e.noteLag(vol, 0)
				return
			}
		}
	}()
}

// noteLag 记下卷 v 这一份差了几条（0 就把记录去掉），返回「短了」是从什么时候看到的。
func (e *Engine) noteLag(vol string, gap int) time.Time {
	e.lmu.Lock()
	defer e.lmu.Unlock()
	if gap == 0 {
		delete(e.lag, vol)
		return time.Time{}
	}
	if e.lag == nil {
		e.lag = map[string]time.Time{}
	}
	if _, ok := e.lag[vol]; !ok {
		e.lag[vol] = time.Now()
	}
	return e.lag[vol]
}

func (e *Engine) clearLag(vol string) {
	e.lmu.Lock()
	delete(e.lag, vol)
	e.lmu.Unlock()
}

// lagging 给出本机当副本、却比主副本短的卷有几个（连续短了一阵才算，见 tailWait）。
func (e *Engine) lagging() int {
	e.lmu.Lock()
	defer e.lmu.Unlock()
	n := 0
	for _, t := range e.lag {
		if time.Since(t) >= tailWait {
			n++
		}
	}
	return n
}

// replicaAddr 给出卷的另一个副本的地址：主副本优先，其次名单里排最前的在线节点。
func (e *Engine) replicaAddr(ctx context.Context, v model.Volume) string {
	nodes, _ := e.nodeTable(ctx)
	pick := func(id string) string {
		// 正在被移出的节点也算：它手上的卷正是要拷走的那些。
		if n := nodes[id]; id != e.id && ((n.Status == model.NodeOnline && e.alive(n)) ||
			(n.Status == model.NodeRemoving && time.Since(n.LastSeen) <= offlineAfter)) {
			return n.Addr
		}
		return ""
	}
	if a := pick(v.Primary); a != "" {
		return a
	}
	for _, id := range v.Replicas {
		if a := pick(id); a != "" {
			return a
		}
	}
	return ""
}

// retireVolume 处理一个「可以删了」的卷：本机删掉文件，再把自己从名单里去掉；本机是最后一份就连记录一起删。
func (e *Engine) retireVolume(ctx context.Context, v model.Volume) {
	e.dropVolume(v.ID)
	left := slices.DeleteFunc(slices.Clone(v.Replicas), func(id string) bool { return id == e.id })
	if len(left) == 0 {
		if err := proposeRoot(ctx, e, root.OpDeleteVolume, root.NameHead{Name: v.ID}, nil); err != nil {
			e.log.Warn("删卷的记录没办成，下一轮再试", "vol", v.ID, "err", err)
		}
		return
	}
	v.Replicas = left
	if err := proposeRoot(ctx, e, root.OpPutVolume, root.VolumeHead{V: v}, nil); err != nil {
		e.log.Warn("改卷的名单没办成，下一轮再试", "vol", v.ID, "err", err)
	}
}

// expireUploads：本机是主节点的对象分区，放弃太久没有新分片的上传。
func (e *Engine) expireUploads(ctx context.Context) {
	if !e.every("expire", 10*time.Minute) {
		return
	}
	list, err := e.objectShards(context.WithoutCancel(ctx))
	if err != nil {
		return
	}
	for _, s := range list {
		g := e.m.Group(shardID(s))
		if g == nil || g.Leader() != e.id {
			continue
		}
		if _, err := proposeTo(ctx, e, shardID(s), objmeta.OpAbortExpired, objmeta.AbortExpiredHead{Before: now().Add(-AbandonAfter), Limit: 200}); err != nil {
			e.log.Debug("放弃过期的上传没办成", "shard", s.ID, "err", err)
		}
	}
}

// ---- 4b. 根分区的主节点做的事 ----

func (e *Engine) leaderDuties(ctx context.Context) {
	nodes, _ := e.nodeTable(ctx)
	e.step("ensureFirstShard", func() { e.ensureFirstShard(ctx) })
	e.step("tidyRoot", func() { e.tidyRoot(ctx) })
	// 判离线、搬副本要看别的节点在不在线。本机刚起来、还没探过一遍的时候先不动（见 peersKnown）。
	if !e.peersKnown() {
		return
	}
	e.step("offline-sweep", func() {
		for _, n := range nodes {
			if !e.alive(n) && n.Status == model.NodeOnline {
				_ = proposeRoot(ctx, e, root.OpSetNodeStatus, root.NodeStatusHead{ID: n.ID, Status: model.NodeOffline}, nil)
			}
		}
	})
	e.step("repairRootVoters", func() { e.repairRootVoters(ctx) })
	e.step("ensureFirstShard", func() { e.ensureFirstShard(ctx) })
	e.step("probeOpening", func() { e.probeOpening(ctx) })
	e.step("repairShards", func() { e.repairShards(ctx) })
	e.step("sealOrphanVolumes", func() { e.sealOrphanVolumes(ctx) })
	e.step("repairVolumes", func() { e.repairVolumes(ctx, false) })
	e.step("forgetNodes", func() { e.forgetNodes(ctx, nodes) })
	e.step("tidyRoot", func() { e.tidyRoot(ctx) })
}

// repairRootVoters 让根分区凑够有投票权的节点。新节点入群时先加进根分区当不投票的副本（见 admit），
// 这里把它提成有投票权的：根分区里是用户、密钥、桶目录、分区表、卷表，只有一台有投票权的话，
// 它一停整个集群就写不进、也选不出新的主节点。目标是 shardCopies 给的数（节点够三台就是三票）；
// 没追上的跳过、下一轮再提。
func (e *Engine) repairRootVoters(ctx context.Context) {
	online, err := e.onlineNodes(ctx)
	if err != nil || len(online) == 0 {
		return
	}
	g := e.m.Group(shard.Root)
	if g == nil || g.Leader() != e.id {
		return
	}
	peers := g.Peers()
	want, voters := min(e.shardCopies(len(online)), len(online)), 0
	member, voter := make(map[string]bool, len(peers)), make(map[string]bool, len(peers))
	for _, p := range peers {
		member[p.ID], voter[p.ID] = true, p.Voter
		if p.Voter {
			voters++
		}
	}
	for _, n := range online { // onlineNodes 按名字排好了，每轮挑的都是同一个
		if voters >= want {
			return
		}
		// 已经有投票权的不算。再给它加一次，Raft 库不拒绝、票数也不会真的多一张，这里却会以为够了，
		// 排在它后面还没拿到投票权的节点就一直轮不到（第三台比第二台晚入群的时候就是这样）。
		if n.ID == e.id || !member[n.ID] || voter[n.ID] {
			continue
		}
		if err := e.m.ChangeMember(ctx, shard.Root, shard.MemberChange{Action: "add", ID: n.ID, Addr: n.Addr, Voter: true}); err != nil {
			e.log.Debug("把根分区的副本提成有投票权的没办成", "node", n.ID, "err", err)
			continue
		}
		voters++
		// 名册里也记上：控制台显示的投票权、还有「再拿走一票就只剩两台」的把关，都照根分区的成员名单，
		// 两边得一致。
		if err := proposeRoot(ctx, e, root.OpSetNodeVoter, root.VoterHead{ID: n.ID, Voter: true}, nil); err != nil {
			e.log.Debug("把名册里的投票权记上没办成", "node", n.ID, "err", err)
		}
	}
}

// forgetNodes 看「正在移出」的节点：它手上的分区和卷都挪到别的节点上了，就把它记成「已移出」。
// 它自己看到这个状态就退出（见 pass）。只数还在用的卷（在写、封了口、在压实）；
// 「可以删了」的卷不算，那种卷各个节点自己会把文件删掉、把记录清掉，挪不挪都无所谓。
func (e *Engine) forgetNodes(ctx context.Context, nodes map[string]model.Node) {
	leaving := false
	for _, n := range nodes {
		if n.Status == model.NodeRemoving {
			leaving = true
		}
	}
	if !leaving {
		return
	}
	shards, err := e.loadShards(ctx)
	if err != nil {
		return
	}
	vols, err := localRoot(e, root.ListVolumes)
	if err != nil {
		return
	}
	for id, n := range nodes {
		if n.Status != model.NodeRemoving {
			continue
		}
		busy := slices.ContainsFunc(shards, func(s model.Shard) bool { return slices.Contains(s.Replicas, id) })
		for _, v := range vols {
			if v.State != model.VolRetiring && (v.Primary == id || slices.Contains(v.Replicas, id)) {
				busy = true
			}
		}
		if busy {
			continue
		}
		// 对象分区都不在它手上了，根分区里也不用留着它。
		_ = e.m.ChangeMember(ctx, shard.Root, shard.MemberChange{Action: "remove", ID: id})
		if err := proposeRoot(ctx, e, root.OpSetNodeStatus, root.NodeStatusHead{ID: id, Status: model.NodeRemoved}, nil); err != nil {
			e.log.Warn("把节点记成「已移出」没记上", "node", id, "err", err)
			continue
		}
		e.log.Info("节点已经移出集群", "node", id)
	}
}

// tidyRoot 清过期的登录、太旧的操作记录和太旧的流量记录（一天做一次就够）；顺手把移出集群满一天的节点从名册里删掉。
// 日志留 180 天。流量留 trafficKeepDays：报表一次最多查 366 天，留得比它长一点，查满一整年也还是全的。
func (e *Engine) tidyRoot(ctx context.Context) {
	if !e.every("tidy", 24*time.Hour) {
		return
	}
	_ = proposeRoot(ctx, e, root.OpDeleteExpiredSessions, root.ExpiredHead{Now: now()}, nil)
	_ = proposeRoot(ctx, e, root.OpPruneLogs, root.PruneHead{Before: now().AddDate(0, 0, -180)}, nil)
	_, _ = e.Meta.PruneTraffic(ctx, now().AddDate(0, 0, -trafficKeepDays))
	nodes, err := e.nodeTable(ctx)
	if err != nil {
		return
	}
	for _, n := range nodes {
		if n.Status == model.NodeRemoved && time.Since(n.LastSeen) > 24*time.Hour {
			_ = proposeRoot(ctx, e, root.OpDeleteNode, root.NameHead{Name: n.ID}, nil)
		}
	}
}

// ensureFirstShard：集群里一个对象分区都没有（刚建群）就建第一个。
func (e *Engine) ensureFirstShard(ctx context.Context) {
	list, err := e.loadShards(ctx)
	if err != nil || len(list) > 0 {
		return
	}
	online, err := e.onlineNodes(ctx)
	if err != nil || len(online) == 0 {
		return
	}
	// 刚起群的时候名册还没齐：此刻只有一个节点在线，就把第一个分区建成只有一票——这台一停这个分区就没有
	// 主节点了，里面的数据也只有它有。所以等根分区的成员都在线了再建；等了很久还差人（有节点起不来），
	// 就按在线的建。
	if !e.rosterSettled(online) && time.Since(e.started) < assembleWait {
		return
	}
	n := e.shardCopies(len(online))
	s := model.Shard{
		ID: model.ShardID(1), Kind: model.ShardObject, Start: []byte("o"),
		Replicas: idsOf(online[:n]), Voters: n, State: model.ShardOpening,
	}
	if err := proposeRoot(ctx, e, root.OpPutShard, root.ShardHead{ID: 1, S: s}, nil); err != nil {
		e.log.Warn("建第一个分区没办成", "err", err)
	}
	e.poke()
}

// rosterSettled 说明根分区的成员是不是都在线了（名册里在线、刚发过心跳）。
func (e *Engine) rosterSettled(online []model.Node) bool {
	g := e.m.Group(shard.Root)
	if g == nil {
		return false
	}
	up := make(map[string]bool, len(online))
	for _, n := range online {
		up[n.ID] = true
	}
	for _, p := range g.Peers() {
		if !up[p.ID] {
			return false
		}
	}
	return true
}

// probeOpening 把还没完全可用的分区推到可用：
//   - opening：刚登记的分区。提交一条空命令试试，成了就是可以用了（ready）。
//   - splitting：从别的分区切出来的右半。先让左边那半切开（提交一条分裂命令），再照上面那样试。
//
// 做不到就等下一轮。
func (e *Engine) probeOpening(ctx context.Context) {
	list, err := e.loadShards(ctx)
	if err != nil {
		return
	}
	for _, s := range list {
		if s.State != model.ShardOpening && s.State != model.ShardSplitting {
			continue
		}
		if s.State == model.ShardSplitting {
			// 先让左边那半切开。这一步不等右半的组：右半要等左边切开了才建得起来（见 reconcileShards），
			// 顺序反了就谁也动不了。左边已经切开了的话，这条命令在状态机里什么都不做。
			left, ok := leftOf(list, s)
			if !ok {
				continue
			}
			if _, err := proposeTo(ctx, e, left, objmeta.OpSplit, objmeta.SplitHead{NewID: shardID(s), At: s.Start, End: s.End}); err != nil {
				e.log.Warn("让左边那半切开没办成", "shard", s.ID, "left", left, "err", err)
				continue
			}
		}
		// 本机是它的副本、可组还没打开（名单是这一轮才定的）：先不试。试一次要等上好几秒，
		// 会把控制循环卡住；组开起来了下一轮自然会试。
		if g := e.m.Group(shardID(s)); g == nil && slices.Contains(s.Replicas, e.id) {
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := e.m.Propose(probe, shardID(s), model.Command{Op: model.OpNoop, At: now()})
		cancel()
		if err != nil {
			continue
		}
		if _, err := e.updateShard(ctx, shardID(s), func(x *model.Shard) { x.State = model.ShardReady }); err != nil {
			e.log.Warn("分区改成可用没记上", "shard", s.ID, "err", err)
		}
	}
}

// leftOf 找出 s 是从哪个分区切出来的：起点在 s 前面、末尾不早于 s 的起点的那个对象分区。
// 左半后来又切过一次的话，找出来的是紧挨着 s 的那一小块（给它提交切到 s.Start 的分裂命令不会有任何效果，没害处）。
func leftOf(list []model.Shard, s model.Shard) (uint64, bool) {
	for _, x := range list {
		if x.Kind != model.ShardObject || shardID(x) == shardID(s) || len(x.Start) == 0 {
			continue
		}
		if bytes.Compare(s.Start, x.Start) > 0 && (len(x.End) == 0 || bytes.Compare(s.Start, x.End) <= 0) {
			return shardID(x), true
		}
	}
	return 0, false
}

// gone 说明一个节点是不是可以从分区、卷的名单里换掉了：离线很久的，和正在被移出集群的。
func gone(n model.Node) bool {
	return n.Status == model.NodeRemoving || n.Status == model.NodeRemoved ||
		(n.Status == model.NodeOffline && time.Since(n.LastSeen) > removeAfter)
}

// alive 说明一个节点此刻算不算在线：状态是在线，而且刚发过心跳。正在被移出集群的不算。
//
// 心跳是旧的（超过 offlineAfter）有两种情况：它真的停了；或者本机刚起来——名册里记的是停机之前的时间，
// 各节点又是陆续启动的，它的第一拍心跳还没到。后一种情况下把它当离线，刚起来的集群会被当成坏了一半：
// 根分区的主节点判它离线、封掉它的卷，几秒之后它「回来了」再改回去。所以本机起来之后先挨个探一遍
// （见 probePeers），起来不满 offlineAfter、又探得到的，算在线。
func (e *Engine) alive(n model.Node) bool {
	if n.Status != model.NodeOnline {
		return false
	}
	fresh := time.Since(n.LastSeen) <= offlineAfter
	if fresh || time.Since(e.started) >= offlineAfter {
		return fresh
	}
	e.lmu.Lock()
	defer e.lmu.Unlock()
	return e.reach[n.ID]
}

// peersKnown 说明本机对名册里的节点在不在线有没有把握：起来之后探过一遍，或者已经运行了 offlineAfter。
func (e *Engine) peersKnown() bool {
	if time.Since(e.started) >= offlineAfter {
		return true
	}
	e.lmu.Lock()
	defer e.lmu.Unlock()
	return e.probed
}

func countOn(ids []string, on map[string]bool) int {
	n := 0
	for _, id := range ids {
		if on[id] {
			n++
		}
	}
	return n
}

// rosterOf 把分区自己报上来的成员排成名单：有投票权的排前面，其余的排后面。
func rosterOf(peers []shard.Peer) ([]string, int) {
	var voters, rest []string
	for _, p := range peers {
		if p.Voter {
			voters = append(voters, p.ID)
		} else {
			rest = append(rest, p.ID)
		}
	}
	slices.Sort(voters)
	slices.Sort(rest)
	return append(voters, rest...), len(voters)
}

// repairShards 给副本不够的分区补副本，把离线太久的副本换掉。
func (e *Engine) repairShards(ctx context.Context) {
	list, err := e.loadShards(ctx)
	if err != nil {
		return
	}
	online, err := e.onlineNodes(ctx)
	if err != nil || len(online) == 0 {
		return
	}
	on := make(map[string]bool, len(online))
	for _, n := range online {
		on[n.ID] = true
	}
	nodes, _ := e.nodeTable(ctx)
	want := e.shardCopies(len(online))
	// 改成员要那个分区的主节点来办，主节点不在时一等就是十秒。一个卡住的分区不能把这一轮的时间全占掉
	// （后面还有补卷的副本、封口、分裂、压实排着队）：这一步总共只花 shardRepairBudget，每个分区最多
	// shardChangeBudget；这一轮从哪个分区开始每轮往后挪一位，卡着的分区不会一直排在最前面。
	ctx, cancel := context.WithTimeout(ctx, shardRepairBudget)
	defer cancel()
	e.repairTurn++
	for k := range list {
		if ctx.Err() != nil {
			return
		}
		s := list[(k+e.repairTurn)%len(list)]
		if s.Kind != model.ShardObject || s.State != model.ShardReady {
			continue
		}
		sctx, done := context.WithTimeout(ctx, shardChangeBudget)
		e.repairOneShard(sctx, s, online, on, nodes, want)
		done()
	}
}

// repairOneShard 给一个对象分区补副本、提投票权、摘掉该摘的；s 是分区表里那一行的副本，改了才写回去。
func (e *Engine) repairOneShard(ctx context.Context, s model.Shard, online []model.Node, on map[string]bool, nodes map[string]model.Node, want int) {
	id := shardID(s)
	s.Replicas = slices.Clone(s.Replicas)
	// 成员以分区自己说的为准：上一次改了成员、名单没记上的时候，两边会对不上。
	for _, nid := range s.Replicas {
		if !on[nid] {
			continue
		}
		peers := e.shardPeers(ctx, id, nodes[nid].Addr)
		if len(peers) == 0 {
			continue
		}
		s.Replicas, s.Voters = rosterOf(peers)
		break
	}
	// 有投票权的副本一个都不在线：这个分区此刻没有主节点，改成员的事谁也办不了，只能等它们回来。
	if s.Voters > 0 && countOn(s.Replicas[:s.Voters], on) == 0 {
		if e.every("stuck"+strconv.FormatUint(id, 10), time.Minute) {
			e.log.Warn("分区有投票权的副本都不在线，等它们回来才补得了副本", "shard", id, "voters", s.Replicas[:s.Voters])
		}
		return
	}
	changed := false
	voters := s.Voters
	// 人手不够就补：补进来的节点在线、手上没有这个分区。先加成不投票的：有投票权的副本一多，凑多数派的要求
	// 立刻就变了，新副本还没跟上之前谁都提交不了（分区大的话要等它收完一整份快照）。
	for countOn(s.Replicas, on) < want {
		c := pickNodes(online, s.Replicas, 1)
		if len(c) == 0 {
			break
		}
		if err := e.m.ChangeMember(ctx, id, shard.MemberChange{Action: "add", ID: c[0].ID, Addr: c[0].Addr, Voter: false}); err != nil {
			e.log.Warn("给分区补副本没办成", "shard", id, "node", c[0].ID, "err", err)
			break
		}
		s.Replicas = append(s.Replicas, c[0].ID)
		changed = true
	}
	// 不投票的副本跟上了再提成有投票权的。没跟上的时候对方会拒绝，下一轮再试。
	for i := voters; i < len(s.Replicas) && countOn(s.Replicas[:voters], on) < min(maxVoters, want); {
		nid := s.Replicas[i]
		if !on[nid] || gone(nodes[nid]) || nodes[nid].Addr == "" {
			i++
			continue
		}
		if err := e.m.ChangeMember(ctx, id, shard.MemberChange{Action: "add", ID: nid, Addr: nodes[nid].Addr, Voter: true}); err != nil {
			e.log.Debug("把副本提成有投票权的还没办成（多半是它还没跟上）", "shard", id, "node", nid, "err", err)
			i++
			continue
		}
		s.Replicas[voters], s.Replicas[i] = s.Replicas[i], s.Replicas[voters] // 有投票权的排在前面
		voters++
		changed = true
	}
	// 该换掉的摘掉：离线太久的，和正在被移出集群的。有投票权的先降成不投票的（过半数的票不能丢），再摘。
	for i := 0; i < len(s.Replicas); {
		nid := s.Replicas[i]
		if !gone(nodes[nid]) {
			i++
			continue
		}
		if i < voters {
			if err := e.m.ChangeMember(ctx, id, shard.MemberChange{Action: "demote", ID: nid}); err != nil {
				e.log.Debug("把离线的副本降成不投票没办成", "shard", id, "node", nid, "err", err)
				i++
				continue
			}
			s.Replicas = slices.Delete(s.Replicas, i, i+1)
			s.Replicas = slices.Insert(s.Replicas, voters-1, nid)
			voters--
		}
		if err := e.m.ChangeMember(ctx, id, shard.MemberChange{Action: "remove", ID: nid}); err != nil {
			e.log.Debug("把离线的副本摘掉没办成", "shard", id, "node", nid, "err", err)
			i++
			continue
		}
		if k := slices.Index(s.Replicas, nid); k >= 0 {
			s.Replicas = slices.Delete(s.Replicas, k, k+1)
		}
		changed = true
	}
	s.Voters = voters
	if changed {
		// 只写名单。量大小、改状态的可能刚改过这一行，按最新的那一行改，不把它们盖掉。
		if _, err := e.updateShard(ctx, id, func(x *model.Shard) { x.Replicas, x.Voters = s.Replicas, s.Voters }); err != nil {
			e.log.Warn("改分区的名单没记上", "shard", id, "err", err)
		}
		e.poke()
	}
}

// sealOrphanVolumes 把「还在写、可主副本已经不在线了」的卷封掉（主副本宕机了，或者正在被移出集群）。
// 封掉之后活的数据会被压实搬走（见 compact.go）。
func (e *Engine) sealOrphanVolumes(ctx context.Context) {
	vols, err := localRoot(e, root.ListVolumes)
	if err != nil {
		return
	}
	nodes, _ := e.nodeTable(ctx)
	for _, v := range vols {
		if v.State != model.VolOpen || e.alive(nodes[v.Primary]) {
			continue
		}
		v.State, v.SealedAt = model.VolSealed, now()
		if err := proposeRoot(ctx, e, root.OpPutVolume, root.VolumeHead{V: v}, nil); err != nil {
			e.log.Warn("封口没记上", "vol", v.ID, "err", err)
		}
	}
}

// repairVolumes 给副本不够的卷补副本：离线的换掉；本机是主副本的，把推不通的也换掉。
// 新补进来的节点由它自己把卷拷过去（见 localDuties）。
// 每个节点都会为本机主副本的卷跑一遍（mineOnly）：推不通的副本只有主副本知道，不能等根分区的主节点来换。
func (e *Engine) repairVolumes(ctx context.Context, mineOnly bool) {
	vols, err := localRoot(e, root.ListVolumes)
	if err != nil {
		return
	}
	online, err := e.onlineNodes(ctx)
	if err != nil || len(online) == 0 {
		return
	}
	nodes, _ := e.nodeTable(ctx)
	want := min(e.Replicas(), len(online))
	// 主副本刚才推给谁没推成，记在 bad 里：这样的节点先不要算作这个卷的副本。
	e.bmu.Lock()
	bad := make(map[string]bool, len(e.badv))
	for k := range e.badv {
		bad[k] = true
	}
	if !mineOnly {
		e.badv = map[string]bool{}
	}
	e.bmu.Unlock()
	for _, v := range vols {
		// 还在写、可主副本不在线的卷另有去处：上面已经把它封掉了，下一轮按封了口的卷处理。
		switch v.State {
		case model.VolOpen:
			if !e.alive(nodes[v.Primary]) {
				continue
			}
		case model.VolSealed:
		default:
			continue
		}
		// 封了口的卷只有根分区的主节点管；还在写的卷，别的节点也可以为本机主副本的那些跑（见上）。
		if mineOnly && (v.State != model.VolOpen || v.Primary != e.id) {
			continue
		}
		keep := make([]string, 0, len(v.Replicas))
		for _, id := range v.Replicas {
			broken := v.Primary == e.id && bad[v.ID] && slices.Contains(e.vols.BadReps(v.ID), nodes[id].Addr)
			if e.alive(nodes[id]) && !broken {
				keep = append(keep, id)
			}
		}
		if v.State == model.VolSealed && len(keep) == 0 {
			continue // 一份在线的都没有，补不了：只能等那个节点回来
		}
		for len(keep) < want {
			c := pickNodes(online, keep, 1)
			if len(c) == 0 {
				break
			}
			keep = append(keep, c[0].ID)
		}
		moved := false
		if v.State == model.VolSealed && !slices.Contains(keep, v.Primary) {
			// 主副本没了。封了口的卷不一定要压实（作废的不多就不压），不能指望压实把数据搬走：
			// 名单里第一个在线的顶上当主副本，新补进来的节点把整个卷拷过去（见 localDuties）。
			v.Primary, moved = keep[0], true
		}
		if !moved && slices.Equal(keep, v.Replicas) {
			continue
		}
		v.Replicas = keep
		if v.Primary == e.id && v.State == model.VolOpen {
			e.setWriterReplicas(v.ID, keep, nodes)
		}
		if err := proposeRoot(ctx, e, root.OpPutVolume, root.VolumeHead{V: v}, nil); err != nil {
			e.log.Warn("改卷的名单没记上", "vol", v.ID, "err", err)
		}
	}
}

// setWriterReplicas 是本机主副本的卷换了副本名单：现在正往里写的那个卷，之后推给新的名单。
func (e *Engine) setWriterReplicas(vol string, replicas []string, nodes map[string]model.Node) {
	addrs := make([]string, 0, len(replicas))
	for _, id := range replicas {
		if id != e.id {
			addrs = append(addrs, nodes[id].Addr)
		}
	}
	e.wmu.Lock()
	if e.wvol != nil && e.wvol.ID() == vol {
		e.wreps = addrs
	}
	e.wmu.Unlock()
	// 回来的节点重新给推：把「跟不上了」的记录清掉（它那一份缺了的话会自己整卷拷，拷完再补推）。
	e.vols.ForgetBad(vol, addrs...)
}
