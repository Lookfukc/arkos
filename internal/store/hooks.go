package store

import (
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
	"gitee.com/xie-fanlei/arkos/internal/root"
)

// rootApplier 是根分区的状态机，外加一步：名单一有变动就请控制循环马上来看。
//
// 不这样的话，别的副本要等下一轮巡检（最长 5 秒）才知道有了新的分区，也就不会去打开它的组；
// 排头建群的那个节点一上来就朝它们发选举请求，全被「本机没有这个分区」挡回来，第一次选举白费。
type rootApplier struct {
	*root.Applier
	poke func()
}

// AfterCommit 在一条命令提交之后调（见 shard.AfterCommitter），只做「总可以重来」的事。
func (h *rootApplier) AfterCommit(_ uint64, _ int, cmd model.Command) {
	switch cmd.Op {
	case root.OpPutShard, root.OpPutVolume:
		h.poke()
	}
}

// noteNodeChanges 给「节点离线」「节点回来」各留一条日志。名册里的状态和上一轮不一样了才记，
// 所以一个节点停多久也只有一条。
func (e *Engine) noteNodeChanges() {
	nodes, err := localRoot(e, root.ListNodes)
	if err != nil {
		return
	}
	e.cmu.Lock()
	defer e.cmu.Unlock()
	now := make(map[string]string, len(nodes))
	for _, n := range nodes {
		now[n.ID] = n.Status
		old, had := e.seen[n.ID]
		if !had || old == n.Status {
			continue
		}
		switch n.Status {
		case model.NodeOffline:
			e.log.Warn("节点离线了：超过 "+offlineAfter.String()+" 没有它的心跳，它的副本会挪到别的节点",
				"node", n.ID, "addr", n.Addr, "lastSeen", time.Since(n.LastSeen).Round(time.Second).String())
		case model.NodeOnline:
			e.log.Info("节点回来了", "node", n.ID, "addr", n.Addr)
		}
	}
	e.seen = now
}
