package store

import (
	"context"
	"strconv"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/objmeta"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
	"github.com/Lookfukc/arkos/internal/volume"
)

// 压实
//
// 卷封口之后不再往里写。里面的数据被删掉、被覆盖、分片上传合并之后，旧的那几段就没用了——只是作了废，地方没腾出来。
// 压实就是把还活着的数据搬到新的卷里去，搬完把旧卷整个删掉。
//
// 谁来做：名单里第一个在线的副本（主副本优先）。一个节点一次只压一个卷，这是一件后台的活，不能抢前台的读写。
//
// 怎么搬：按元数据找出这个卷里还活着的数据段，一段一段读出来、写进新的卷，然后提交一条「搬家」命令把记录指到新位置。
// 搬到一半出任何错都算这一轮白做：已经搬走的算数，没搬的下一轮接着搬。

const (
	compactEvery = 15 * time.Second      // 多久看一次有没有该压的卷
	compactIdle  = 10 * time.Millisecond // 每搬一条歇一下，别占着卷和分区的写入
	compactGain  = 30                    // 卷里作废的不到这个百分比（三成）就不值得压
)

// 三个时间写成变量是让测试能缩短：按真实的时间等，一个测试要等好几分钟。
var (
	// compactWait 是卷封口之后等多久才能压实：让当时还在传的对象先把元数据提交上去。
	compactWait = time.Minute
	// compactSettle 是卷改成「压实中」之后至少过多久才数最后一遍活数据：各个节点手里的卷表最多旧 fenceGrace（见 fence.go）。
	compactSettle = 20 * time.Second
	// idleSealAfter 是一个卷多久没再长过算闲置，idleRecheck 是闲置的卷隔多久再数一遍作废了多少。
	idleSealAfter = 5 * time.Minute
	idleRecheck   = 10 * time.Minute
)

// compactVolumes 每轮看一遍封了口的卷：等够了时候、本机该牵头的，就起一个后台任务去压。
func (e *Engine) compactVolumes(ctx context.Context) {
	vols, err := localRoot(e, root.ListVolumes)
	if err != nil {
		return
	}
	online, err := e.onlineNodes(ctx)
	if err != nil {
		return
	}
	on := make(map[string]bool, len(online))
	for _, n := range online {
		on[n.ID] = true
	}
	for _, v := range vols {
		if v.State != model.VolSealed || v.SealedAt.IsZero() || time.Since(v.SealedAt) < compactWait {
			continue
		}
		if !e.every("compact "+v.ID, compactEvery) {
			continue
		}
		lead := ""
		if on[v.Primary] {
			lead = v.Primary
		} else {
			for _, id := range v.Replicas {
				if on[id] {
					lead = id
					break
				}
			}
		}
		if lead != e.id || e.writing(v.ID) || !e.beginCompact(v.ID) {
			continue
		}
		go e.compactVolume(context.WithoutCancel(ctx), v)
		return
	}
}

// beginCompact 记下「本机开始压这个卷」；已经有在压的就返回 false（一次只压一个）。
func (e *Engine) beginCompact(vol string) bool {
	e.compmu.Lock()
	defer e.compmu.Unlock()
	if len(e.compacting) == 0 {
		e.compacting = map[string]bool{}
	}
	if len(e.compacting) > 0 {
		return false
	}
	e.compacting[vol] = true
	return true
}

func (e *Engine) endCompact(vol string) {
	e.compmu.Lock()
	delete(e.compacting, vol)
	e.compmu.Unlock()
}

// isCompacting 说明本机此刻是不是正在压这个卷。
func (e *Engine) isCompacting(vol string) bool {
	e.compmu.Lock()
	defer e.compmu.Unlock()
	return e.compacting[vol]
}

// releaseStuckCompactions 把没有人正在压、卷表里却写着「压实中」的卷改回「封口」。
//
// 卷写成「压实中」之后，只有压它的那台会把它改回去。压实做到一半那台重启了，或者收尾时改状态的那条命令
// 没记上，卷就一直停在「压实中」：挑卷的时候不看它，作废的数据占着地方永远不回收。
// 本机是主副本、本机却没有在压它，由本机改回去；主副本已经不在线的，由根分区的主节点改回去。
// 改回去之后重新压一遍：已经搬走的数据算数，这一遍只搬剩下的。
func (e *Engine) releaseStuckCompactions(ctx context.Context) {
	vols, err := localRoot(e, root.ListVolumes)
	if err != nil {
		return
	}
	nodes, _ := e.nodeTable(ctx)
	for _, v := range vols {
		if v.State != model.VolCompacting {
			continue
		}
		var reason string
		if v.Primary == e.id {
			if e.isCompacting(v.ID) {
				continue
			}
			reason = "本机重启过，或者收尾的命令没记上"
		} else {
			if e.rootLeader() != e.id || !e.peersKnown() || e.alive(nodes[v.Primary]) {
				continue
			}
			reason = "压它的节点已经不在线"
		}
		v.State = model.VolSealed
		if v.SealedAt.IsZero() {
			// 没记封口时间的卷挑不出来（要等封口满一段时间才压）：当作已经等够了。
			v.SealedAt = now().Add(-compactWait)
		}
		if err := e.putVolumeRow(ctx, &v); err != nil {
			if !rowChanged(err) {
				e.log.Warn("把停在一半的压实改回「封口」没记上", "vol", v.ID, "err", err)
			}
			continue
		}
		e.log.Warn("压实停在一半：卷改回「封口」，稍后再压一遍", "vol", v.ID, "node", v.Primary, "reason", reason)
	}
}

// ---- 闲置封口 ----
//
// 写满的卷自己会封口，可一个卷不到 4 GiB 就一直开着，压实只管封了口的。一批对象传完又全删了、卷还开着，
// 那些地方就一直占着——「传完再删」是很常见的用法。所以主副本盯着自己手上开着的卷：很久没再长过了，就数一数
// 里面作废的（删掉、覆盖、分片合并之后没有人再指着的）占了多少，到了 compactGain 就把它封掉，剩下的交给压实。
// 封口之后新对象写进新的卷。数一遍要把元数据扫一遍，所以闲置满 idleSealAfter 才数第一遍，之后每 idleRecheck 数一遍。

type idleMark struct {
	length int64
	since  time.Time
}

// idleFor 说明这个卷闲置够了没有：本机这份的长度和上回看到的一样、又已经这么久了才算。
func (e *Engine) idleFor(id string, length int64) bool {
	e.idmu.Lock()
	defer e.idmu.Unlock()
	if e.idle == nil {
		e.idle = map[string]idleMark{}
	}
	m, ok := e.idle[id]
	if !ok || m.length != length {
		e.idle[id] = idleMark{length: length, since: time.Now()}
		return false
	}
	return time.Since(m.since) >= idleSealAfter
}

// sealIdleVolumes 在卷表里找闲置的、作废的多了的卷，把它封口。只有主副本来做：本机这份有多长只有它说得准。
func (e *Engine) sealIdleVolumes(ctx context.Context, vols []model.Volume) {
	for _, v := range vols {
		if v.State != model.VolOpen || v.Primary != e.id || e.leaving.Load() {
			continue
		}
		local, ok := e.vols.Get(v.ID)
		if !ok {
			continue
		}
		length := local.Length()
		if !e.idleFor(v.ID, length) || !e.every("idle "+v.ID, idleRecheck) {
			continue
		}
		live, err := e.liveIn(ctx, v.ID)
		if err != nil {
			continue // 本机手上的分区数据还不全，数不出来，下回再数
		}
		total := max(length, v.Size)
		if live*100 > total*(100-compactGain) {
			continue
		}
		v.Size, v.Live, v.State, v.SealedAt = length, live, model.VolSealed, now()
		if err := e.putVolumeRow(ctx, &v); err != nil {
			if !rowChanged(err) {
				e.log.Warn("闲置的卷封口没记上", "vol", v.ID, "err", err)
			}
			continue
		}
		e.log.Info("卷很久没人写、作废的占了三成以上：封口，让压实把地方腾出来", "vol", v.ID, "live", live, "total", total)
		e.idmu.Lock()
		delete(e.idle, v.ID)
		e.idmu.Unlock()
		// 本机要是还拿着它当写的卷，放下：之后来的对象写进新的卷，这一卷才能放心交给压实。
		e.wmu.Lock()
		if e.wvol != nil && e.wvol.ID() == v.ID {
			e.wvol, e.wreps = nil, nil
		}
		e.wmu.Unlock()
		e.poke()
	}
}

// compactVolume 压实一个封口的卷。
func (e *Engine) compactVolume(ctx context.Context, v model.Volume) {
	defer e.endCompact(v.ID)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()

	cur, ok, err := e.volumeInfo(ctx, v.ID)
	if err != nil || !ok || cur.State != model.VolSealed {
		return // 刚被别的节点抢先了，或者记录变了
	}
	v = cur
	lead := v.Primary
	v.State, v.Primary = model.VolCompacting, e.id
	if err := e.putVolumeRow(ctx, &v); err != nil {
		if !rowChanged(err) {
			e.log.Warn("卷改成压实中没记上", "vol", v.ID, "err", err)
		}
		return
	}
	since := time.Now() // 「压实中」从这一条提交了算起
	// 这个卷要是本机手上还拿着当写的卷，放下，卷表也重新读：搬出来的数据要落到别的卷里，不能又写回这一个。
	e.dropWriter(v.ID)
	e.forgetVolumes()
	// 之后改这一行带的都是本机上次记上的版本号。中间被别的节点改过（比如本机被当成离线、卷被改回「封口」
	// 又被别人压完退场删掉了），这里就记不上：那一行不会被本机拿旧行写回来。
	put := func() error {
		return e.putVolumeRow(ctx, &v)
	}
	giveUp := func(state string, why string, err error) {
		v.State, v.Primary = state, lead
		if perr := put(); perr != nil && !rowChanged(perr) {
			e.log.Warn("把卷的状态改回去没记上", "vol", v.ID, "state", state, "err", perr)
		}
		if err != nil {
			e.log.Warn("压实没做完："+why, "vol", v.ID, "err", err)
		} else {
			e.log.Info("压实没有做："+why, "vol", v.ID)
		}
	}

	total := v.Size
	if st, ok := e.vols.StatsOf(v.ID); ok && st.Total > total {
		total = st.Total
	}
	live, err := e.liveIn(ctx, v.ID)
	if err != nil {
		giveUp(model.VolSealed, "数不出还活着多少数据", err)
		return
	}
	v.Live = live
	if live*100 > total*(100-compactGain) {
		giveUp(model.VolSealed, "作废的不多，不值得压", nil)
		return
	}
	moved, err := e.moveLive(ctx, v.ID)
	if err != nil {
		giveUp(model.VolSealed, "已经搬走的算数，下一轮接着搬", err)
		return
	}
	// 搬完了等一阵再数一遍：各个节点手里的卷表最多旧 fenceGrace，等过它，不会再有谁往这个卷登记数据段，
	// 数出来确实没有活着的数据了才能删。
	if !settle(ctx, compactSettle-time.Since(since)) {
		giveUp(model.VolSealed, "没等到可以数的时候", nil)
		return
	}
	if left, err := e.liveIn(ctx, v.ID); err != nil || left > 0 {
		v.Live = left
		giveUp(model.VolSealed, "搬完了可卷里还有活着的数据", err)
		return
	}
	v.State, v.Live = model.VolRetiring, 0
	if err := put(); err != nil {
		if !rowChanged(err) {
			e.log.Warn("卷改成可以删了没记上", "vol", v.ID, "err", err)
		}
		return
	}
	e.log.Info("卷压实完成，可以删了", "vol", v.ID, "moved", moved, "bytes", total)
	e.poke()
}

// scanShard 给出一个分区的扫描函数：本机存着这个分区就在本机扫，不然请存着它的节点扫。
func (e *Engine) scanShard(ctx context.Context, id uint64) objmeta.ScanFunc {
	return func(fn shard.Visit) error { return e.m.Scan(ctx, id, nil, nil, 0, fn) }
}

// liveIn 数出一个卷里还活着多少字节（元数据里还有人指着的数据段）。
func (e *Engine) liveIn(ctx context.Context, vol string) (int64, error) {
	shards, err := e.objectShards(ctx)
	if err != nil {
		return 0, err
	}
	var live int64
	for _, s := range shards {
		err := objmeta.RunsIn(e.scanShard(ctx, shardID(s)), vol, func(ref objmeta.Ref, runs []model.Run) (bool, error) {
			for _, r := range runs {
				live += r.Len
			}
			return true, nil
		})
		if err != nil {
			return live, err
		}
	}
	return live, nil
}

// moveLive 把一个卷里还活着的数据段都搬到新的卷里去。返回搬了多少段。
func (e *Engine) moveLive(ctx context.Context, vol string) (int, error) {
	shards, err := e.objectShards(ctx)
	if err != nil {
		return 0, err
	}
	others, err := e.volumeReplicas(ctx, vol)
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, s := range shards {
		sid := shardID(s)
		err := objmeta.RunsIn(e.scanShard(ctx, sid), vol, func(ref objmeta.Ref, runs []model.Run) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			n, err := e.moveRecord(ctx, sid, vol, ref, runs, others)
			moved += n
			if err != nil {
				return false, err
			}
			time.Sleep(compactIdle)
			return true, nil
		})
		if err != nil {
			return moved, err
		}
	}
	return moved, nil
}

// moveRecord 把一条记录（一个对象、或者一次上传的一个分片）落在这个卷里的那几段搬到新的卷里，
// 再提交一条搬家命令把记录指到新位置。
func (e *Engine) moveRecord(ctx context.Context, sid uint64, vol string, ref objmeta.Ref, runs []model.Run, others []string) (int, error) {
	moves := make([]objmeta.Move, 0, len(runs))
	fresh := make([]model.Run, 0, len(runs))
	for _, old := range runs {
		data, err := e.vols.Read(ctx, old, others)
		if err != nil {
			e.release(fresh)
			return 0, err
		}
		nu, err := e.appendBlock(ctx, data, volume.Owner{
			Bucket: strconv.FormatUint(ref.Bucket, 10), Key: ref.Key, Upload: ref.Upload, Part: ref.Part,
		})
		if err != nil {
			e.release(fresh)
			return 0, err
		}
		fresh = append(fresh, nu)
		moves = append(moves, objmeta.Move{B: ref.Bucket, Key: ref.Key, Upload: ref.Upload, Part: ref.Part, Old: old, New: nu})
	}
	out, err := proposeTo(ctx, e, sid, objmeta.OpRetarget, objmeta.RetargetHead{Moves: moves})
	if err != nil {
		// 没提交上：新写的作废，旧的原样还在。
		e.release(fresh)
		return 0, err
	}
	var res objmeta.RetargetResult
	value(out, &res)
	done := 0
	for i, mv := range moves {
		if i < len(res.Done) && res.Done[i] {
			// 搬成了：旧位置的数据没人要了；新位置的有主了。
			e.settled([]model.Run{mv.New})
			e.release([]model.Run{mv.Old})
			done++
		} else {
			// 记录已经不在了（刚被删掉）：新旧都没人要，新的作废。
			e.release([]model.Run{mv.New})
		}
	}
	return done, nil
}
