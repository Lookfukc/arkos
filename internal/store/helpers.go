package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
	"github.com/Lookfukc/arkos/internal/volume"
)

// ---- 读根分区 ----

// localRoot 不对齐、直接读本机那一份根分区。给「对齐之前就得知道的事」用：
// 找主节点要先知道各节点的地址，而地址就在根分区里——对齐本身又要找主节点，所以这里不能对齐。
func localRoot[T any](e *Engine, fn func(*shard.Reader) (T, error)) (T, error) {
	var v T
	err := e.m.ReadLocal(shard.Root, func(r *shard.Reader) error {
		x, err := fn(r)
		if err == nil {
			v = x
		}
		return err
	})
	return v, err
}

// alignedRoot 对齐之后读本机的根分区（读到的不会比刚才提交的旧）。
func alignedRoot[T any](ctx context.Context, e *Engine, fn func(*shard.Reader) (T, error)) (T, error) {
	var v T
	err := e.m.Read(ctx, shard.Root, func(r *shard.Reader) error {
		x, err := fn(r)
		if err == nil {
			v = x
		}
		return err
	})
	return v, err
}

// shardRow 读分区表里的一行：对齐之后读本机那一份，读到的不会比刚才提交的旧。found 说明这一行还在不在。
func (e *Engine) shardRow(ctx context.Context, id uint64) (s model.Shard, found bool, err error) {
	err = e.m.Read(ctx, shard.Root, func(r *shard.Reader) error {
		x, ok, err := root.GetShard(r, id)
		s, found = x, ok
		return err
	})
	return s, found, err
}

// updateShard 改分区表里的一行：按根分区此刻的那一行来改（mutate 拿到的总是最新的），带上它的版本号提交；
// 中间被别人改过（model.ErrStale）就重新读、重新改，所以 mutate 要能重复做。
// 量大小的、补副本的、改状态的、切范围的各改各的字段，谁也不会把别人刚写的盖掉。
// 这一行已经不在了返回 found=false。只登记新的一行不走这里（直接 OpPutShard，根分区不接受盖掉已有的行）。
func (e *Engine) updateShard(ctx context.Context, id uint64, mutate func(s *model.Shard)) (found bool, err error) {
	for range 3 {
		var cur model.Shard
		if cur, found, err = e.shardRow(ctx, id); err != nil || !found {
			return found, err
		}
		mutate(&cur)
		if err = proposeRoot(ctx, e, root.OpPutShard, root.ShardHead{ID: id, S: cur}, nil); err == nil {
			return true, nil
		}
		if !errors.Is(err, model.ErrStale) {
			return true, err
		}
	}
	return true, err
}

// nodeTable 是名册：节点名 → 名册里那一行。本机那一份根分区一时读不了（刚起来还在恢复快照、主节点刚换人
// 还没对齐上）就请别的节点代读，不让手上的请求白白失败。
func (e *Engine) nodeTable(ctx context.Context) (map[string]model.Node, error) {
	nodes, err := alignedRoot(ctx, e, root.ListNodes)
	if errors.Is(err, shard.ErrNotReady) {
		nodes, _, err = query[struct{}, []model.Node](ctx, e, shard.Root, "ListNodes", &struct{}{})
	}
	if err != nil {
		return nil, err
	}
	m := make(map[string]model.Node, len(nodes))
	for _, n := range nodes {
		m[n.ID] = n
	}
	return m, nil
}

// nodeAddrs 是各节点的内部地址：节点名 → host:port。
func (e *Engine) nodeAddrs(ctx context.Context) (map[string]string, error) {
	nodes, err := e.nodeTable(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(nodes))
	for id, n := range nodes {
		m[id] = n.Addr
	}
	return m, nil
}

// onlineNodes 给出在线的节点，按名字排好（每次算出来的顺序都一样）。
func (e *Engine) onlineNodes(ctx context.Context) ([]model.Node, error) {
	nodes, err := e.nodeTable(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]model.Node, 0, len(nodes))
	for _, n := range nodes {
		if e.alive(n) {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b model.Node) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// volumeInfo 读卷表里的一条。读不了本机那一份时和 nodeTable 一样请别的节点代读。
func (e *Engine) volumeInfo(ctx context.Context, vol string) (model.Volume, bool, error) {
	v, err := alignedRoot(ctx, e, func(r *shard.Reader) (model.Volume, error) {
		x, ok, err := root.GetVolume(r, vol)
		if err != nil {
			return x, err
		}
		if !ok {
			return x, fs.ErrNotExist
		}
		return x, nil
	})
	if errors.Is(err, shard.ErrNotReady) {
		x, ok, qerr := query[NameArgs, model.Volume](ctx, e, shard.Root, "GetVolume", &NameArgs{ID: vol})
		v, err = x, qerr
		if qerr == nil && !ok {
			err = fs.ErrNotExist
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return v, false, nil
	}
	return v, err == nil, err
}

// pickNodes 从在线的节点里挑 n 个没用上的：空闲磁盘多的优先，一样多按名字排。
func pickNodes(online []model.Node, used []string, n int) []model.Node {
	cand := make([]model.Node, 0, len(online))
	for _, o := range online {
		if !slices.Contains(used, o.ID) {
			cand = append(cand, o)
		}
	}
	sort.Slice(cand, func(i, j int) bool {
		if cand[i].DiskFree != cand[j].DiskFree {
			return cand[i].DiskFree > cand[j].DiskFree
		}
		return cand[i].ID < cand[j].ID
	})
	return cand[:min(n, len(cand))]
}

// ---- 提交命令 ----

// proposeTo 往某个分区提交一条命令，等它生效。被状态机拒了就返回拒的理由。
// 这个分区凑不够多数派、选不出主节点时不提交，直接回「暂时不可用」（见 withoutQuorum）。
func proposeTo(ctx context.Context, e *Engine, sid uint64, op uint32, head any) (*model.Outcome, error) {
	if e.withoutQuorum(ctx, sid) {
		return nil, errNoQuorum
	}
	raw, err := json.Marshal(head)
	if err != nil {
		return nil, err
	}
	out, err := e.m.Propose(ctx, sid, model.Command{Op: op, At: now(), Head: raw})
	if err != nil {
		return nil, err
	}
	if out.Err != nil {
		return out, out.Err.ToError()
	}
	return out, nil
}

// shardPeers 问 addr 上那一份：这个分区现在有哪些成员、谁有投票权。
func (e *Engine) shardPeers(ctx context.Context, id uint64, addr string) []shard.Peer {
	data, err := e.m.Request(ctx, addr, http.MethodGet, fmt.Sprintf("/v1/shard/%d/status", id), nil)
	if err != nil {
		return nil
	}
	var st shard.Status
	if json.Unmarshal(data, &st) != nil {
		return nil
	}
	return st.Peers
}

// ---- 节点名 ----

// defaultNodeID 没配节点名的时候替它起一个：先用主机名（转小写，不能用的字符换成连字符），还不行就用一个随机的。
// 起好的名字记在数据目录的 node-id 文件里，重启还是同一个：节点的名册、卷、分区都认这个名字，换了就等于换了一个节点。
func defaultNodeID(dir string) (string, error) {
	path := filepath.Join(dir, "node-id")
	if b, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(b)); model.ValidNodeID(id) {
			return id, nil
		}
	}
	id := ""
	if h, err := os.Hostname(); err == nil {
		var b strings.Builder
		for _, c := range strings.ToLower(h) {
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
				b.WriteRune(c)
			} else {
				b.WriteByte('-')
			}
		}
		id = strings.Trim(b.String(), "-")
		if len(id) > 32 {
			id = id[:32]
		}
	}
	if !model.ValidNodeID(id) {
		r := make([]byte, 4)
		if _, err := rand.Read(r); err != nil {
			return "", err
		}
		id = "node-" + hex.EncodeToString(r)
	}
	if err := os.WriteFile(path, []byte(id+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("记不下节点名: %w", err)
	}
	return id, nil
}

// ---- 卷索引 ----

// 卷索引是压实时的反查表：主副本每往卷里写一块，就往 <数据目录>/vols/<卷号>.idx 追加一行，
// 写明这块是谁的、在卷里的什么位置。它只是加快速度用的：丢了可以按元数据重建（见 rebuildIndex）。

type indexLine struct {
	Bucket string `json:"b"`
	Key    string `json:"k"`
	Upload string `json:"u,omitempty"`
	Part   int    `json:"p,omitempty"`
	Off    int64  `json:"off"`
	Len    int64  `json:"len"`
}

func indexPath(dir, vol string) string { return filepath.Join(dir, "vols", vol+".idx") }

// noteIndex 记一行索引。索引写不进去不影响数据，只记日志。
func (e *Engine) noteIndex(vol string, run model.Run, owner volume.Owner) {
	e.imu.Lock()
	defer e.imu.Unlock()
	f, ok := e.idx[vol]
	if !ok {
		var err error
		if f, err = os.OpenFile(indexPath(e.dir, vol), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644); err != nil {
			e.log.Warn("卷索引打不开，这个卷以后不压实", "vol", vol, "err", err)
			return
		}
		e.idx[vol] = f
	}
	b, err := json.Marshal(indexLine{
		Bucket: owner.Bucket, Key: owner.Key, Upload: owner.Upload, Part: owner.Part, Off: run.Off, Len: run.Len,
	})
	if err == nil {
		_, err = f.Write(append(b, '\n'))
	}
	if err != nil {
		e.log.Warn("卷索引写不进去", "vol", vol, "err", err)
	}
}

// closeIndex 关掉一个卷的索引（卷要退役或者本机要退出的时候调）。
func (e *Engine) closeIndex(vol string) {
	e.imu.Lock()
	defer e.imu.Unlock()
	if f, ok := e.idx[vol]; ok {
		_ = f.Close()
		delete(e.idx, vol)
	}
}

// closeIndexes 关掉所有还开着的卷索引（引擎退出的时候调，不然数据目录里的文件删不掉）。
func (e *Engine) closeIndexes() {
	e.imu.Lock()
	defer e.imu.Unlock()
	for vol, f := range e.idx {
		_ = f.Close()
		delete(e.idx, vol)
	}
}

// ---- 在途写入 ----

// beginWrite 记下「有一笔写入开始往这个卷里写」；endWrite 记下它结束了。
// 压实一个封口的卷之前要等它归零：一笔还没提交元数据的长上传，前面几块可能已经落在一个刚封口的卷里了。
func (e *Engine) beginWrite(vol string) {
	e.fmu.Lock()
	e.inflight[vol]++
	e.fmu.Unlock()
}

func (e *Engine) endWrite(vol string) {
	e.fmu.Lock()
	if e.inflight[vol] <= 1 {
		delete(e.inflight, vol)
	} else {
		e.inflight[vol]--
	}
	e.fmu.Unlock()
}

func (e *Engine) writing(vol string) bool {
	e.fmu.Lock()
	defer e.fmu.Unlock()
	return e.inflight[vol] > 0
}

// ---- 封口、换副本 ----

func (e *Engine) markSeal(vol string) {
	e.semu.Lock()
	e.seals[vol] = true
	e.semu.Unlock()
	e.poke()
}

// sealVolume 把一个等着封口的卷封掉：改卷表里的状态和长度。不是本机主副本的卷不动。
func (e *Engine) sealVolume(ctx context.Context, id string) {
	e.semu.Lock()
	_, waiting := e.seals[id]
	delete(e.seals, id)
	e.semu.Unlock()
	if !waiting {
		return
	}
	v, ok, err := e.volumeInfo(ctx, id)
	if err != nil || !ok || v.State != model.VolOpen || v.Primary != e.id {
		return
	}
	if local, ok := e.vols.Get(id); ok {
		v.Size = local.Length()
	}
	v.State, v.SealedAt = model.VolSealed, now()
	if err := e.putVolumeRow(ctx, &v); err != nil {
		if !rowChanged(err) {
			e.log.Warn("封口没记上，下一轮再试", "vol", id, "err", err)
		}
		e.markSeal(id)
	}
}

// putVolumeRow 把卷表里的一行提交回去，带着读到它时的版本号：被别人改过回 model.ErrStale，这一行已经删掉了回 model.ErrNotFound。
// 记上了就把 v 的版本号往上加，之后接着改这一行的时候带的才是新的版本号。
func (e *Engine) putVolumeRow(ctx context.Context, v *model.Volume) error {
	err := proposeRoot(ctx, e, root.OpPutVolume, root.VolumeHead{V: *v}, nil)
	if err == nil {
		v.Rev++
	}
	return err
}

// rowChanged 说明提交卷表的一行被拒，是不是因为这一行已经被别人改过或者删掉了。
// 是的话不算故障：巡检的每一轮都是重新读卷表再动手，下一轮按新的一行来。
func rowChanged(err error) bool {
	return errors.Is(err, model.ErrStale) || errors.Is(err, model.ErrNotFound)
}

// onBadReplica 是卷这一层的回调：有副本跟不上了。记下来，请控制循环给这个卷换一个副本。
func (e *Engine) onBadReplica(vol, addr string) {
	e.bmu.Lock()
	e.badv[vol] = true
	e.bmu.Unlock()
	e.log.Warn("卷的一个副本跟不上了", "vol", vol, "replica", addr)
	e.poke()
}

// ---- 作废 ----

func (e *Engine) voidLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case runs := <-e.voidq:
			e.sendVoid(ctx, runs)
		}
	}
}

// sendVoid 让一个卷的每个副本都把这几段标成作废（各节点收到同一条日志后其实都会自己作废；
// 发起方再补发一次，是为了发起方之外还有节点持有旧数据段的情况）。
func (e *Engine) sendVoid(ctx context.Context, runs []model.Run) {
	byVol := map[string][]model.Run{}
	for _, r := range runs {
		byVol[r.Vol] = append(byVol[r.Vol], r)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for vol, rs := range byVol {
		_ = e.vols.Void(vol, rs)
		others, _ := e.volumeReplicas(ctx, vol)
		for _, addr := range others {
			if err := e.vols.SendVoid(ctx, addr, vol, rs); err != nil {
				e.log.Debug("作废清单没送到，对端收到日志后也会自己作废", "vol", vol, "to", addr, "err", err)
			}
		}
	}
}

// ---- 杂项 ----

func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))[:32]
	}
	return hex.EncodeToString(b[:])
}
