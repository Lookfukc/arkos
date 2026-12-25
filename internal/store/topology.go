package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
)

// ---- 改集群的拓扑（控制台「集群节点」页用）----
//
// 这里的每一步都是先改根分区里的记录，再由控制循环照着新记录动手（见 control.go）：补分区和卷的副本、
// 把正在移出的节点手上的东西挪走。所以这些函数只管记账和叫醒控制循环，不在这里等事情办完；
// 办到哪一步了，看名册里那个节点的状态。

const (
	// SettingReplicas 是「目标副本数」在设置里的键名：在控制台改过一次之后，重启也还是那个数。
	SettingReplicas = "cluster.replicas"
	// removedFile 标明「这个数据目录属于一个已经被移出集群的节点」（见 Retire）。
	removedFile = "removed"
)

// LeaderID 给出根分区现在的主节点；正在选主时返回空串。
func (e *Engine) LeaderID() string { return e.rootLeader() }

// SetReplicas 改目标副本数（1 到 3）。调大之后，副本不够的分区和卷在下一轮巡检里补齐；调小不会动现有的副本。
// 这个数记在集群的设置里：别的节点下一轮巡检读到它就跟着变，以后重启也还是这个数。
func (e *Engine) SetReplicas(ctx context.Context, n int) error {
	if n < 1 || n > 3 {
		return fmt.Errorf("目标副本数只能是 1 到 3，现在是 %d", n)
	}
	if err := e.Meta.SetSetting(ctx, SettingReplicas, strconv.Itoa(n)); err != nil {
		return err
	}
	e.replicasSet.Store(true)
	if e.adoptReplicas(n) {
		e.log.Info("目标副本数已修改", "replicas", n)
	}
	return nil
}

// autoReplicas 是既没在控制台设过、启动参数也没给目标副本数时的规矩：集群只有一台就存 1 份——本来就只有它
// 一个能存，按 2 份算的话一开机就报「副本不足」；两台及以上存 2 份，一台停了另一台上还有。
func autoReplicas(nodes int) int {
	if nodes <= 1 {
		return 1
	}
	return 2
}

// loadReplicas 对一遍目标副本数：设置里有的以它为准（在控制台设过）；没有的，启动参数指定了就用指定的，
// 没指定就按节点数定（见 autoReplicas）。入群之后读一次，之后每轮巡检都读，这样在一台节点的控制台上改了，别的节点跟着变。
func (e *Engine) loadReplicas(ctx context.Context) {
	v, err := e.Meta.GetSetting(ctx, SettingReplicas)
	if err != nil && !errors.Is(err, model.ErrSettingNotFound) {
		return // 没读到（比如眼下选不出主节点）：下一轮巡检再读
	}
	if err != nil || v == "" {
		if !e.replicasSet.Load() {
			e.syncReplicas(ctx)
		}
		return
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 3 {
		e.replicasSet.Store(true)
		e.adoptReplicas(n)
	}
}

// syncReplicas 按名册里的节点数定目标副本数（见 autoReplicas）。每台节点照着同一份名册算，算出来的一样；
// 单机后来加了节点，目标跟着变成 2，缺的副本由控制循环补齐。
func (e *Engine) syncReplicas(ctx context.Context) {
	nodes, err := e.Meta.ListNodes(ctx)
	if err != nil {
		return
	}
	live := 0
	for _, n := range nodes {
		if n.Status != model.NodeRemoving && n.Status != model.NodeRemoved {
			live++
		}
	}
	if want := autoReplicas(live); e.adoptReplicas(want) {
		e.log.Info("按节点数定了目标副本数", "replicas", want, "nodes", live)
	}
}

// adoptReplicas 记下现在的目标副本数；变了就叫醒控制循环，返回是否变了。
func (e *Engine) adoptReplicas(n int) bool {
	if int(e.replicas.Load()) == n {
		return false
	}
	e.replicas.Store(int64(n))
	e.poke()
	return true
}

// ErrTwoVotersLeft 是「这么做之后有投票权的节点只剩两台」。
// 两台没有容错：再停任何一台（或者两台之间断了），整个集群读写都不可用，要等它回来。
// 集群里现在有三个有投票权的节点、又要拿走一个时回这个错（移出一个节点，或者把它改成不投票）。
// 操作的人确认过，就带着确认再来（见 RemoveNodeAnyway、SetNodeVoterAnyway）。
var ErrTwoVotersLeft = errors.New("only two voting nodes would be left after this")

// rootVoters 给出根分区里有投票权的节点，以根分区现在的成员名单为准。
func (e *Engine) rootVoters() []string {
	g := e.m.Group(shard.Root)
	if g == nil {
		return nil
	}
	var out []string
	for _, p := range g.Peers() {
		if p.Voter {
			out = append(out, p.ID)
		}
	}
	return out
}

// votesInRoot 说明本机在根分区里投不投票。根分区还没开（刚起群）时按启动时定的那个。
func (e *Engine) votesInRoot() bool {
	if g := e.m.Group(shard.Root); g != nil {
		for _, p := range g.Peers() {
			if p.ID == e.id {
				return p.Voter
			}
		}
	}
	return e.voter
}

// twoVotersLeft 说明把 id 的投票权拿走之后，是不是只剩两个有投票权的节点。
// voters 是根分区里有投票权的节点；正在移出的和已经移出的本来就不算数。
func twoVotersLeft(voters []string, nodes map[string]model.Node, id string) bool {
	n := 0
	for _, v := range voters {
		if o, ok := nodes[v]; ok && (o.Status == model.NodeRemoving || o.Status == model.NodeRemoved) {
			continue
		}
		if v != id {
			n++
		}
	}
	return n == 2
}

// SetNodeVoter 改一个节点在根分区里投不投票。有投票权的最多三个（多了写一条日志要等的人也多），
// 所以要加一个，得先把别的节点改成不投票。
// 改完只剩两台有投票权的节点时不改，回 ErrTwoVotersLeft。
func (e *Engine) SetNodeVoter(ctx context.Context, id string, voter bool) error {
	return e.setNodeVoter(ctx, id, voter, false)
}

// SetNodeVoterAnyway 同 SetNodeVoter，但改完只剩两台有投票权的节点时也照改（操作的人已经确认过）。
func (e *Engine) SetNodeVoterAnyway(ctx context.Context, id string, voter bool) error {
	return e.setNodeVoter(ctx, id, voter, true)
}

func (e *Engine) setNodeVoter(ctx context.Context, id string, voter, sure bool) error {
	if id == e.id && e.voter != voter {
		e.voter = voter // 名册里自己那一行按这个写
	}
	nodes, err := e.nodeTable(ctx)
	if err != nil {
		return err
	}
	n, ok := nodes[id]
	if !ok || n.Status == model.NodeRemoved {
		return model.ErrNotFound
	}
	voters := e.rootVoters()
	isVoter := slices.Contains(voters, id)
	if n.Voter == voter && isVoter == voter {
		return nil
	}
	if !voter && !sure && twoVotersLeft(voters, nodes, id) {
		return ErrTwoVotersLeft
	}
	if voter && !isVoter && len(voters) >= maxVoters {
		return fmt.Errorf("有投票权的节点最多 %d 个，要给它加投票权，先把别的节点改成不投票", maxVoters)
	}
	// 先改根分区的成员，再记账：成员是 Raft 自己核对的（现在没有主节点、地址不对都会在这里报错），记错了最难收拾。
	// 不投票的副本改成投票的，用的还是「加成员」这一步：Raft 见它已经是成员，就只把它的身份改过来。
	ch := shard.MemberChange{Action: "add", ID: id, Addr: n.Addr, Voter: true}
	if !voter {
		ch = shard.MemberChange{Action: "demote", ID: id}
	}
	if err := e.m.ChangeMember(ctx, shard.Root, ch); err != nil {
		return fmt.Errorf("改根分区的成员没办成: %w", err)
	}
	if err := proposeRoot(ctx, e, root.OpSetNodeVoter, root.VoterHead{ID: id, Voter: voter}, nil); err != nil {
		return err
	}
	return nil
}

// RemoveNode 把一个节点移出集群。
//
// 这里只把它的状态记成「正在移出」。之后根分区的主节点在巡检里把它手上的分区和卷都挪到别的节点上，
// 挪完了记成「已移出」（见 control.go 的 forgetNodes）；那个节点看到自己被移出，会退出进程，
// 退出前把自己的数据清掉（见 Removed / Retire）。
// 手上的东西挪完之前它照常服务：别人还要从它那里拷数据，所以不要急着把它停掉。
//
// 它有投票权、移出之后只剩两台有投票权的节点时不移，回 ErrTwoVotersLeft（见那里的说明）。
func (e *Engine) RemoveNode(ctx context.Context, id string) error {
	return e.removeNode(ctx, id, false)
}

// RemoveNodeAnyway 同 RemoveNode，但移出之后只剩两台有投票权的节点时也照移（操作的人已经确认过）。
func (e *Engine) RemoveNodeAnyway(ctx context.Context, id string) error {
	return e.removeNode(ctx, id, true)
}

func (e *Engine) removeNode(ctx context.Context, id string, sure bool) error {
	if id == e.id {
		return errors.New("不能在这里移出本机：请到集群里另一个节点的控制台上操作")
	}
	nodes, err := e.nodeTable(ctx)
	if err != nil {
		return err
	}
	n, ok := nodes[id]
	if !ok || n.Status == model.NodeRemoved {
		return model.ErrNotFound
	}
	if n.Status == model.NodeRemoving {
		return nil
	}
	if slices.Contains(e.rootVoters(), id) && !sure && twoVotersLeft(e.rootVoters(), nodes, id) {
		return ErrTwoVotersLeft
	}
	if err := proposeRoot(ctx, e, root.OpSetNodeStatus, root.NodeStatusHead{ID: id, Status: model.NodeRemoving}, nil); err != nil {
		return err
	}
	e.log.Info("开始把节点移出集群", "node", id)
	e.poke()
	return nil
}

// Removed 在本机发现自己已经被移出集群时关上；进程据此退出，退出前调 Retire。
func (e *Engine) Removed() <-chan struct{} { return e.removed }

// refuseLeaving 是本机正在被移出集群时对写入的回应：本机手上的数据都要挪到别的节点上，
// 再往这里写只是多搬一遍，让客户端过一会儿再来（S3 那边回 503，客户端会重试）。
func (e *Engine) refuseLeaving() error {
	if e.leaving.Load() {
		return model.ErrUnavailable
	}
	return nil
}

// noteRemoved 是控制循环发现「名册里本机的状态是已移出」时调的：从此不再接写入，关上 Removed。
func (e *Engine) noteRemoved() {
	e.leaving.Store(true)
	e.removedOnce.Do(func() {
		e.log.Warn("本机已经被移出集群：进程会退出，数据目录里属于集群的数据会被清掉")
		close(e.removed)
	})
}

// Retire 在进程退出前调（Close 之后）：把数据目录里属于集群的东西清掉，再留一个标记。
// 留着标记的目录不能直接启动（Open 会拒绝）：里面的 Raft 日志和卷都是移出之前的，带着它们重新加入会出事。
// 要让这个节点重新加入集群，把这个目录删掉或者换一个空目录再启动。
func (e *Engine) Retire() error {
	var first error
	for _, name := range []string{"engine", "raft.db", "shards", "tmp", "vols"} {
		if err := os.RemoveAll(filepath.Join(e.dir, name)); err != nil && !os.IsNotExist(err) && first == nil {
			first = err
		}
	}
	note := "This node was removed from the cluster and its data has been erased.\n" +
		"Do not start arkos on this directory again: delete it (or use an empty one) to add this machine back as a new node.\n"
	if err := os.WriteFile(filepath.Join(e.dir, removedFile), []byte(note), 0o644); err != nil && first == nil {
		first = err
	}
	return first
}

// describeStatus 是给日志和排错用的：名册里各节点的状态，写成「n1:online n2:removing」这样。
func describeStatus(nodes map[string]model.Node) string {
	out := make([]string, 0, len(nodes))
	for id, n := range nodes {
		out = append(out, id+":"+n.Status)
	}
	return strings.Join(out, " ")
}
