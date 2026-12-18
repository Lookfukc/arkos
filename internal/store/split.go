package store

import (
	"bytes"
	"context"
	"slices"
	"time"

	"arkos/internal/model"
	"arkos/internal/objmeta"
	"arkos/internal/root"
	"arkos/internal/shard"
)

// 分裂
//
// 一个对象分区的元数据太大了（超过 ShardSize）就切成两半。顺序是：
//
//	1. 根分区的主节点先在根分区里把左边那半的末尾改成切分点，再登记右边那半（状态 splitting）。
//	  根分区是唯一的事实来源：做到一半主节点没了，下一任主节点照着根分区里登记的样子把剩下的事做完。
//	2. 往左边那半提交一条分裂命令。每个副本应用之后，本机的那半个分区就缩小了；缩小之后本机才会给右边那半
//	  建组（见 reconcileShards：本机有别的组压着这段范围的时候不建，免得两份元数据打架）。
//	3. 右边那半能提交命令了，改成可用（见 probeOpening）。
//
// 第 1 步做完、第 3 步还没做的时候，落在右边那半的对象会有一小会儿写不进去（它们被归到一个还没建好的分区）。

// splitEvery 是同一个分区两次量大小之间至少隔多久；量一次要把整个分区读一遍，所以另外还要求
// 自上次量过之后又写进来了足够多的东西（见 splitShards），不是到了点就量。
const splitEvery = 5 * time.Minute

// measureLeast 是离分裂线已经很近的分区，两次量大小之间至少要再写进来多少。
const measureLeast = 32 << 20

// measuredChurn 报告上一次量某个分区时它的 Churn 是多少；没量过是 0（刚重启的组 Churn 也从 0 起算，正好对得上）。
func (e *Engine) measuredChurn(id string) int64 {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	return e.measured[id]
}

func (e *Engine) noteMeasured(id string, churn int64) {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	if e.measured == nil {
		e.measured = map[string]int64{}
	}
	e.measured[id] = churn
}

// splitShards 每轮看一遍：有没有该分的区。只有本机是它的主节点时才动；一次只量一个（量要把整个分区读一遍）。
func (e *Engine) splitShards(ctx context.Context) {
	list, err := e.loadShards(ctx)
	if err != nil {
		return
	}
	for _, s := range list {
		if s.Kind != model.ShardObject || s.State != model.ShardReady || len(s.Start) == 0 || len(s.End) == 0 {
			continue
		}
		g := e.m.Group(shardID(s))
		if g == nil || g.Leader() != e.id {
			continue
		}
		// 量一次要把整个分区读一遍，几万个内联对象就是几百 MB，不能到点就量：
		// 离分裂线（的一半）还差多少，就等至少又写进来那么多再量；已经很近的给个下限。
		// 2026-12-18 实测：每分钟量一次的话，根分区的主节点每分钟白读几百 MB，把盘挤满。
		if g.Churn()-e.measuredChurn(s.ID) < max(ShardSize/2-s.Bytes, measureLeast) {
			continue
		}
		if !e.measuring.CompareAndSwap(false, true) {
			return // 已经有一个在量了
		}
		if !e.every("measure "+s.ID, splitEvery) {
			e.measuring.Store(false)
			continue
		}
		go func(s model.Shard) {
			defer e.measuring.Store(false)
			e.measureAndSplit(context.WithoutCancel(ctx), s)
		}(s)
		return
	}
}

// measureAndSplit 量一个分区：本机这半比登记的宽，说明上一次分裂没登记完，先补上；
// 粗估明显不到线的算了；细数超过 ShardSize 的切开。
func (e *Engine) measureAndSplit(ctx context.Context, s model.Shard) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	id := shardID(s)
	g := e.m.Group(id)
	if g == nil {
		return
	}
	rng := g.Range()
	if bytes.Compare(rng.End, s.End) > 0 {
		e.finishSplit(ctx, s, rng.End)
		return
	}
	if len(rng.End) == 0 || bytes.Compare(rng.End, s.End) != 0 {
		return // 正在切，或者手里的登记已经旧了
	}
	eng := e.m.Engine()
	if eng.ApproxSize(rng) < ShardSize/2 {
		return
	}
	total, keys, err := eng.Size(rng)
	e.noteMeasured(s.ID, g.Churn())
	if err != nil {
		e.log.Warn("量分区大小失败", "shard", id, "err", err)
		return
	}
	// 顺手把大小记到分区表里给控制台看：差得不多就不写，省得每分钟都提交一条。
	if d := total - s.Bytes; d > total/20 || -d > total/20 {
		s.Bytes, s.Objects = total, keys
		if err := proposeRoot(ctx, e, root.OpPutShard, root.ShardHead{ID: id, S: s}, nil); err != nil {
			e.log.Debug("分区大小没记上", "shard", id, "err", err)
		}
	}
	if total < ShardSize {
		return
	}
	e.startSplit(ctx, s, total)
}

// startSplit 把 s 切成 [Start, at) 和 [at, End) 两半，at 取中间附近的第一个对象边界。
func (e *Engine) startSplit(ctx context.Context, s model.Shard, total int64) {
	id := shardID(s)
	g := e.m.Group(id)
	if g == nil {
		return
	}
	// 在本机这半里找切分点。本机是主节点，它手里的是最新的。
	var at []byte
	if err := e.m.ReadLocal(id, func(r *shard.Reader) error {
		var err error
		at, err = objmeta.SplitPoint(r, total/2)
		return err
	}); err != nil {
		e.log.Warn("找切分点失败", "shard", id, "err", err)
		return
	}
	if len(at) == 0 || bytes.Compare(at, s.Start) <= 0 || bytes.Compare(at, s.End) >= 0 {
		return // 整个分区就一个很大的对象，或者数据太少：切不了
	}
	list, err := e.loadShards(ctx)
	if err != nil {
		return
	}
	next := nextShardID(list)
	left := s
	left.End = append([]byte(nil), at...)
	right := model.Shard{
		ID: model.ShardID(next), Kind: model.ShardObject,
		Start: append([]byte(nil), at...), End: append([]byte(nil), s.End...),
		Replicas: slices.Clone(s.Replicas), Voters: s.Voters, State: model.ShardSplitting,
	}
	// 先改左半、再登记右半：反过来的话，中间有一段时间两半都没登记，落在这段范围里的键谁都管不了。
	if err := proposeRoot(ctx, e, root.OpPutShard, root.ShardHead{ID: id, S: left}, nil); err != nil {
		e.log.Warn("分区要分裂，改左半没记上", "shard", id, "err", err)
		return
	}
	if err := proposeRoot(ctx, e, root.OpPutShard, root.ShardHead{ID: next, S: right}, nil); err != nil {
		// 右半没登记上：左半的末尾已经改了，下一轮量左半的时候会发现并补上（见 finishSplit）。
		e.log.Warn("分区要分裂，登记右半没记上", "shard", id, "err", err)
		return
	}
	e.log.Info("分区要分裂", "shard", id, "into", next, "bytes", total)
	e.poke()
}

// finishSplit 是 startSplit 做了一半的收尾：左半的末尾已经改成切分点了，可右半还没登记。
// realEnd 是本机这半实际管到的末尾（也就是右半的末尾）。
func (e *Engine) finishSplit(ctx context.Context, left model.Shard, realEnd []byte) {
	list, err := e.loadShards(ctx)
	if err != nil {
		return
	}
	for _, x := range list {
		if x.Kind == model.ShardObject && bytes.Equal(x.Start, left.End) {
			return // 右半登记上了：这里不用管，等 probeOpening 让左半切开
		}
	}
	if len(left.End) == 0 || bytes.Compare(left.End, realEnd) >= 0 {
		return
	}
	right := model.Shard{
		ID: model.ShardID(nextShardID(list)), Kind: model.ShardObject,
		Start: append([]byte(nil), left.End...), End: append([]byte(nil), realEnd...),
		Replicas: slices.Clone(left.Replicas), Voters: left.Voters, State: model.ShardSplitting,
	}
	if err := proposeRoot(ctx, e, root.OpPutShard, root.ShardHead{ID: nextShardID(list), S: right}, nil); err != nil {
		e.log.Warn("补登记分裂出来的右半没记上", "shard", left.ID, "err", err)
		return
	}
	e.log.Info("补上了分裂出来的右半", "shard", right.ID, "from", left.ID)
	e.poke()
}

// nextShardID 给出分区表里还没有用过的一个编号。
func nextShardID(list []model.Shard) uint64 {
	next := uint64(1)
	for _, s := range list {
		if n := shardID(s); n >= next {
			next = n + 1
		}
	}
	return next
}

// overlapsOpen 看本机打开着的分区里，有没有哪个和 s 压着同一段键。
// 分裂出来的右半登记好了、可本机管着的那半还没切开的时候就是这样：先不建，等切开之后再说。
func (e *Engine) overlapsOpen(s model.Shard) bool {
	if len(s.Start) == 0 {
		return false
	}
	for _, g := range e.m.Groups() {
		if g.ID() == shardID(s) {
			continue
		}
		r := g.Range()
		if r.Kind != s.Kind || len(r.Start) == 0 {
			continue
		}
		if len(r.End) == 0 || len(s.End) == 0 ||
			(bytes.Compare(s.Start, r.End) < 0 && bytes.Compare(r.Start, s.End) < 0) {
			return true
		}
	}
	return false
}
