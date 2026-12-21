package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gitee.com/xie-fanlei/arkos/internal/model"
	"gitee.com/xie-fanlei/arkos/internal/root"
	"gitee.com/xie-fanlei/arkos/internal/shard"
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
func (e *Engine) SetReplicas(ctx context.Context, n int) error {
	if n < 1 || n > 3 {
		return fmt.Errorf("目标副本数只能是 1 到 3，现在是 %d", n)
	}
	if err := e.Meta.SetSetting(ctx, SettingReplicas, strconv.Itoa(n)); err != nil {
		return err
	}
	e.replicas.Store(int64(n))
	e.poke()
	return nil
}

// loadReplicas 入群之后读设置里的目标副本数；没设过就用启动参数里的那个。
func (e *Engine) loadReplicas(ctx context.Context) {
	v, err := e.Meta.GetSetting(ctx, SettingReplicas)
	if err != nil || v == "" {
		return
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 3 {
		e.replicas.Store(int64(n))
	}
}

// SetNodeVoter 改一个节点在根分区里投不投票。有投票权的最多三个（多了写一条日志要等的人也多），
// 所以要加一个，得先把别的节点改成不投票。
func (e *Engine) SetNodeVoter(ctx context.Context, id string, voter bool) error {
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
	if n.Voter == voter {
		return nil
	}
	if voter {
		others := 0
		for _, o := range nodes {
			if o.ID != id && o.Voter && o.Status != model.NodeRemoved {
				others++
			}
		}
		if others >= maxVoters {
			return fmt.Errorf("有投票权的节点最多 %d 个，要给它加投票权，先把别的节点改成不投票", maxVoters)
		}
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
func (e *Engine) RemoveNode(ctx context.Context, id string) error {
	if id == e.id {
		return errors.New("不能在这里移出本机：请到集群里另一个节点的控制台上操作")
	}
	n, err := e.Meta.GetNode(ctx, id)
	if err != nil {
		return err
	}
	if n.Status == model.NodeRemoving || n.Status == model.NodeRemoved {
		return nil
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
