package store

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/objmeta"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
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
// 第 1 步做完、第 3 步还没做的时候，落在右边那半的对象要等右半转为可用才能写（见 bucketShardWait）；
// 这期间发到左边那半的请求，左边回「这个键现在归别的分区管」，发的一方重读分区表再发（见 rpc.go 的 objectOp）。
// 所以写入只是多等一轮，不会失败。

// splitEvery 是同一个分区两次量大小之间至少隔多久；量一次要把整个分区读一遍，所以另外还要求
// 自上次量过之后又写进来了足够多的东西（见 splitShards），不是到了点就量。
// 2026-12-20 实测：隔 5 分钟的话，写得快的时候分区会长到线的三倍才分，所以改成 1 分钟。
const splitEvery = time.Minute

// shardSplitAt 是量大小和判断分裂用的那条线：线上就是 ShardSize，测试里调小它来走一遍整条链路。
var shardSplitAt int64 = ShardSize

// measureLeast 是离分裂线已经很近的分区，两次量大小之间至少要再写进来多少（线的三十二分之一）。
func measureLeast() int64 { return shardSplitAt / 32 }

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
		// 最后一段的范围是开区间（末尾为空），它也要量：一开始整段对象区就是这么一个分区。
		if s.Kind != model.ShardObject || s.State != model.ShardReady || len(s.Start) == 0 {
			continue
		}
		g := e.m.Group(shardID(s))
		if g == nil || g.Leader() != e.id {
			continue
		}
		// 本机这半比登记的宽：上一次分裂做到一半（左半的末尾改了，右半没登记上）。右半没人补上，这一半就不会切开，
		// 落在多出来的那段范围里的键也一直没有分区管，所以每一轮都看，补上为止。正常的分裂右半已经登记好了，这里什么都不做。
		if rng := g.Range(); widerThanRegistered(rng, s) {
			if e.every("finish "+s.ID, finishEvery) {
				go e.finishSplit(context.WithoutCancel(ctx), s, rng.End)
			}
			continue
		}
		// 刚分裂出来的这一半，或者表里还没有它的大小：等本机把它切开了（管的范围和登记的一样）就先量一遍，
		// 不看写入量也不到点——这样左半要是还过线，很快会接着切。还没切开的先等着。
		if fresh := e.isFresh(s.ID) || (s.Bytes == 0 && !e.wasMeasured(s.ID)); fresh {
			if !sameRange(g.Range(), s) {
				continue
			}
			if !e.measuring.CompareAndSwap(false, true) {
				return // 已经有一个在量了
			}
			go func(s model.Shard) {
				defer e.measuring.Store(false)
				e.measureAndSplit(context.WithoutCancel(ctx), s, true)
			}(s)
			return
		}
		// 量一次要把整个分区读一遍，几万个内联对象就是几百 MB，不能到点就量：
		// 离分裂线（的一半）还差多少，就等至少又写进来那么多再量；已经很近的给个下限。
		// 2026-12-18 实测：每分钟量一次的话，根分区的主节点每分钟白读几百 MB，把盘挤满（根分区现在不在这里量了）。
		if need := max(shardSplitAt/2-s.Bytes, measureLeast()); g.Churn()-e.measuredChurn(s.ID) < need {
			continue
		}
		// 粗估明显不到线的不算，而且不记「量过了」：它真的大了随时可以量。
		if eng, rng := e.m.Engine(), g.Range(); eng.ApproxSize(rng) < shardSplitAt/2 {
			continue
		}
		if !e.every("measure "+s.ID, splitEvery) {
			continue
		}
		if !e.measuring.CompareAndSwap(false, true) {
			return // 已经有一个在量了
		}
		go func(s model.Shard) {
			defer e.measuring.Store(false)
			e.measureAndSplit(context.WithoutCancel(ctx), s, false)
		}(s)
		return
	}
}

// markFresh 记下刚分裂出来的分区：下一次量大小不看写入量、也不到点。
func (e *Engine) markFresh(ids ...string) {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	if e.fresh == nil {
		e.fresh = map[string]bool{}
	}
	for _, id := range ids {
		e.fresh[id] = true
	}
}

func (e *Engine) isFresh(id string) bool {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	return e.fresh[id]
}

func (e *Engine) notFresh(id string) {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	delete(e.fresh, id)
}

// wasMeasured 说明本机这次开着之后量过这个分区。量过是空的就不用每轮都再量一遍。
func (e *Engine) wasMeasured(id string) bool {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	_, ok := e.measured[id]
	return ok
}

// sameRange 说明一个分区的登记和本机这一半管的范围一样（末尾为空是开区间，两段都空才算一样）。
func sameRange(r shard.Range, s model.Shard) bool {
	return r.Kind == s.Kind && bytes.Equal(r.Start, s.Start) && bytes.Equal(r.End, s.End)
}

// widerThanRegistered 说明本机这一半管的范围比登记的宽：末尾更靠后，或者登记有末尾而本机是开区间。
func widerThanRegistered(r shard.Range, s model.Shard) bool {
	return len(r.End) == 0 && len(s.End) > 0 || len(s.End) > 0 && bytes.Compare(r.End, s.End) > 0
}

// finishEvery 是发现「分裂做到一半」之后，两次补登记之间至少隔多久（补登记没办成时下一回再试）。
const finishEvery = 5 * time.Second

// measureAndSplit 量一个分区：本机这半比登记的宽，说明上一次分裂没登记完，先补上；
// 细数超过线的切开（粗估在 splitShards 里已经筛过）。fresh 说明它是刚分裂出来的那一半。
func (e *Engine) measureAndSplit(ctx context.Context, s model.Shard, fresh bool) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	id := shardID(s)
	g := e.m.Group(id)
	if g == nil {
		return
	}
	rng := g.Range()
	// 本机这半比登记的宽（末尾更靠后，或者登记有末尾而本机是开区间）：上一次分裂没登记完，先补上。
	if rng := g.Range(); widerThanRegistered(rng, s) {
		e.finishSplit(ctx, s, rng.End)
		return
	}
	if !bytes.Equal(rng.Start, s.Start) || !bytes.Equal(rng.End, s.End) {
		return // 正在切，或者手里的登记已经旧了（末尾为空是开区间，两段都空才算一样）
	}
	started := time.Now()
	total, keys, err := e.m.Engine().Size(rng)
	e.noteMeasured(s.ID, g.Churn())
	e.notFresh(s.ID)
	if err != nil {
		e.log.Warn("量分区大小失败", "shard", id, "err", err)
		return
	}
	e.log.Debug("量了分区大小", "shard", id, "bytes", total, "objects", keys, "took", time.Since(started).Round(time.Millisecond))
	// 顺手把大小记到分区表里给控制台看：差得不多就不写，省得每分钟都提交一条；刚分裂出来的两半
	// 表里是旧数字，一定要写。量出来和表里一样的（比如都是空的）不写。
	if d := total - s.Bytes; total != s.Bytes && (fresh || d > total/20 || -d > total/20) {
		// 只写大小：这一行可能刚被补过副本，按最新的那一行改。
		if _, err := e.updateShard(ctx, id, func(x *model.Shard) { x.Bytes, x.Objects = total, keys }); err != nil {
			e.log.Warn("分区大小没记上", "shard", id, "err", err)
		}
	}
	if total < shardSplitAt {
		return
	}
	e.startSplit(ctx, s, total)
}

// startSplit 把 s 切成 [Start, at) 和 [at, End) 两半，at 是中间附近第一个桶的开头（一个桶不切开）。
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
	// 切分点要落在 (Start, End) 里面；End 为空是开区间，那时只看下界。
	if len(at) == 0 || bytes.Compare(at, s.Start) <= 0 || (len(s.End) > 0 && bytes.Compare(at, s.End) >= 0) {
		return // 整个分区里只有一个桶：切不了（一个桶不切开）
	}
	list, err := e.loadShards(ctx)
	if err != nil {
		return
	}
	next := nextShardID(list)
	// 先改左半、再登记右半：反过来的话，中间有一段时间两半都没登记，落在这段范围里的键谁都管不了。
	// 左半只改末尾：名单、大小按根分区此刻的那一行留着（量大小、补副本的可能刚改过它）。
	splitAt := append([]byte(nil), at...)
	found, err := e.updateShard(ctx, id, func(x *model.Shard) { x.End = splitAt })
	if err != nil || !found {
		e.log.Warn("分区要分裂，改左半没记上", "shard", id, "err", err)
		e.markFresh(s.ID) // 下一轮再试，不用等五分钟
		return
	}
	// 右半照左半此刻的名单建：存在哪几台、哪几台有投票权，都和左半一样。
	cur, found, err := e.shardRow(ctx, id)
	if err != nil || !found {
		e.log.Warn("分区要分裂，读左半的登记没读到", "shard", id, "err", err)
		return
	}
	right := model.Shard{
		ID: model.ShardID(next), Kind: model.ShardObject,
		Start: append([]byte(nil), at...), End: append([]byte(nil), s.End...),
		Replicas: slices.Clone(cur.Replicas), Voters: cur.Voters, State: model.ShardSplitting,
	}
	if err := proposeRoot(ctx, e, root.OpPutShard, root.ShardHead{ID: next, S: right}, nil); err != nil {
		// 右半没登记上：左半的末尾已经改了，下一轮量左半的时候会发现并补上（见 finishSplit）。
		e.log.Warn("分区要分裂，登记右半没记上", "shard", id, "err", err)
		e.markFresh(s.ID)
		return
	}
	e.log.Info("分区要分裂", "shard", id, "into", next, "bytes", total)
	// 两半都记成「刚分裂出来的」：等本机切开之后各量一遍。右半要等 probeOpening 让它转为可用。
	e.markFresh(s.ID, right.ID)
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
	if len(left.End) == 0 || (len(realEnd) > 0 && bytes.Compare(left.End, realEnd) >= 0) {
		return
	}
	// 右半照左半此刻的名单建（补副本的可能刚改过它）。
	cur, found, err := e.shardRow(ctx, shardID(left))
	if err != nil || !found {
		e.log.Warn("补登记分裂出来的右半时读左半的登记没读到", "shard", left.ID, "err", err)
		return
	}
	right := model.Shard{
		ID: model.ShardID(nextShardID(list)), Kind: model.ShardObject,
		Start: append([]byte(nil), left.End...), End: append([]byte(nil), realEnd...),
		Replicas: slices.Clone(cur.Replicas), Voters: cur.Voters, State: model.ShardSplitting,
	}
	if err := proposeRoot(ctx, e, root.OpPutShard, root.ShardHead{ID: nextShardID(list), S: right}, nil); err != nil {
		e.log.Warn("补登记分裂出来的右半没记上", "shard", left.ID, "err", err)
		e.markFresh(left.ID)
		return
	}
	e.log.Info("补上了分裂出来的右半", "shard", right.ID, "from", left.ID)
	e.markFresh(left.ID, right.ID)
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
		// 末尾为空是开区间（到头）。两段有交叠：右半的开头在那一组的末尾之前，那一组的开头在右半的末尾之前。
		if !endsBefore(r.End, s.Start) && !endsBefore(s.End, r.Start) {
			return true
		}
	}
	return false
}

// endsBefore 说明一段范围的末尾在键 key 之前（或者就是 key）。末尾为空是开区间、到头，不会在任何键之前。
func endsBefore(end, key []byte) bool {
	return len(end) > 0 && bytes.Compare(end, key) <= 0
}
