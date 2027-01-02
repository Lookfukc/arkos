package store

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/root"
)

// 卷的围栏
//
// 卷的状态只记在根分区里，往卷里写数据的那个节点手上的一份可能旧：网络不通的时候，别的节点会把它当成离线，
// 把它的卷封口，接着压实、删除，它自己却还在往那个卷里写。之后它把写进去的数据段登记进元数据，
// 登记是成了，文件却没有了：这个对象读的时候报错，数据找不回来。
//
// 所以动卷之前先看卷表（每个卷此刻的状态）：
//
//	卷表  最多每 fenceRefresh 对齐着读一次根分区，其余时候用刚读到的那一份；读不到的时候，那一份最多再用 fenceGrace，
//	      再读不到就回「暂时不可用」，客户端会重试。
//	追加  只往「还开着、主副本是本机」的卷里写，不然放下它，换一个卷。
//	登记  数据段所在的卷开始压实之后就不再登记它，回「暂时不可用」。
//	压实  改成「压实中」之后至少等 compactSettle 才数最后一遍活数据。各个节点手里的卷表最多旧 fenceGrace，
//	      等过这一阵，不会再有谁往这个卷登记数据段，数出来是 0 才可以删。

const fenceGrace = 10 * time.Second

// fenceRefresh 写成变量是让测试能缩短。
var fenceRefresh = time.Second

// fencedVolumes 给出卷表：卷号 → 这个卷此刻的状态。返回的那一份只读，刷新的时候整个换掉。
func (e *Engine) fencedVolumes(ctx context.Context) (map[string]model.Volume, error) {
	e.tabmu.Lock()
	defer e.tabmu.Unlock()
	if e.tab != nil && time.Since(e.tabAt) < fenceRefresh {
		return e.tab, nil
	}
	list, err := e.readVolumeTable(ctx)
	if err != nil {
		if e.tab != nil && time.Since(e.tabAt) < fenceGrace {
			return e.tab, nil
		}
		return nil, fmt.Errorf("%w: 读不到卷表", ErrUnavailable)
	}
	next := make(map[string]model.Volume, len(list)+len(e.tabNew))
	for _, v := range list {
		next[v.ID] = v
	}
	// 读的这一会儿本机又建了卷：新卷那一条提交在读开始之后，读到的这一份里没有它，按记下来的补上。
	for id, v := range e.tabNew {
		if _, ok := next[id]; !ok {
			next[id] = v
		}
	}
	e.tab, e.tabAt, e.tabNew = next, time.Now(), nil
	return e.tab, nil
}

// readVolumeTable 对齐着读一遍卷表。不用请求自己的上下文：请求开头对齐过一次，之后再读就不等了，
// 可本机刚提交的写入（比如刚建的一个卷）这会儿可能还没应用到本机。
func (e *Engine) readVolumeTable(ctx context.Context) ([]model.Volume, error) {
	clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteReadWait)
	defer cancel()
	return alignedRoot(clean, e, root.ListVolumes)
}

// forgetVolumes 把卷表作废，下一次查卷表重新读。
func (e *Engine) forgetVolumes() {
	e.tabmu.Lock()
	e.tabAt = time.Time{}
	e.tabmu.Unlock()
}

// noteVolume 把本机刚建的卷记下来：下一次读卷表要等到 fenceRefresh 之后，这会儿按上一次读到的来查会查不到它。
func (e *Engine) noteVolume(v model.Volume) {
	e.tabmu.Lock()
	defer e.tabmu.Unlock()
	if e.tabNew == nil {
		e.tabNew = map[string]model.Volume{}
	}
	e.tabNew[v.ID] = v
	if e.tab == nil {
		return
	}
	next := make(map[string]model.Volume, len(e.tab)+1)
	maps.Copy(next, e.tab)
	next[v.ID] = v
	e.tab = next
}

// mayAppend 说明本机现在能不能接着往这个卷里写：卷表里有它、还开着、主副本是本机。
func (e *Engine) mayAppend(ctx context.Context, id string) (bool, error) {
	vols, err := e.fencedVolumes(ctx)
	if err != nil {
		return false, err
	}
	v, ok := vols[id]
	return ok && v.State == model.VolOpen && v.Primary == e.id, nil
}

// mayReference 说明这几段数据所在的卷还允许元数据登记它们：卷还开着，或者封了口还没开始压实。
func (e *Engine) mayReference(ctx context.Context, runs []model.Run) error {
	if len(runs) == 0 {
		return nil
	}
	vols, err := e.fencedVolumes(ctx)
	if err != nil {
		return err
	}
	for _, r := range runs {
		v, ok, err := e.volumeNow(ctx, r.Vol, vols)
		if err != nil {
			return err
		}
		if !ok || (v.State != model.VolOpen && v.State != model.VolSealed) {
			e.log.Warn("数据所在的卷不能登记新的引用", "vol", r.Vol, "state", v.State, "known", ok)
			return fmt.Errorf("%w: 数据所在的卷正在清理", ErrUnavailable)
		}
	}
	return nil
}

// volumeNow 查一个卷此刻的状态。手里的卷表里没有它的时候先重新读一遍再下结论：别的节点刚建的卷
// （比如最后一片刚传完就来合并，这一片落在别的节点新建的卷里）还没进本机缓存的那一份。
func (e *Engine) volumeNow(ctx context.Context, id string, cached map[string]model.Volume) (model.Volume, bool, error) {
	if v, ok := cached[id]; ok {
		return v, true, nil
	}
	e.forgetVolumes()
	fresh, err := e.fencedVolumes(ctx)
	if err != nil {
		return model.Volume{}, false, err
	}
	v, ok := fresh[id]
	return v, ok, nil
}

// settle 等 d 这么久，已经等够了就不等。等到头返回 true，ctx 先结束了返回 false。
func settle(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
