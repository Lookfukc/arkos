package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"time"

	"arkos/internal/chunk"
	"github.com/hashicorp/raft"
)

// raftVoter 只是给不 import Raft 的文件用的别名：syncVoter 要拿它比较成员的投票权。
const raftVoter = raft.Voter

// placeBatch 是控制器每轮一批的大小。一轮有时限，处理不完的留到下一轮，游标接着往下走。
const placeBatch = 200

func (e *Engine) mount(g *raftGroup) {
	g.router.Handle("/v1/chunk/", e.ch.Handler())
	g.route("POST /v1/cluster/join", e.handleJoin)
	g.route("POST /v1/cluster/config", e.handleConfig)
}

// ---- 放块时挑节点 ----

// freeReserve 是给副本节点留的余量：剩余空间低于它的节点不再放新的副本。
// 本机那份没法挑（客户端传到哪儿就先写哪儿），照常写，写不下就直接报错。
const freeReserve = 256 << 20

// placedMark 记着一次心跳之后本机又往某个节点上放了多少数据。
type placedMark struct {
	at    time.Time
	bytes int64
}

// pickNodes 给出此刻可以放块的节点，按优先级排好。本机排第一（写本机不用走网络）；其余按
// 「背了多少数据」从少到多排——各节点按自己盘的大小分摊，新数据多的往空闲的盘上放。
// 快满的节点（剩余空间不到 freeReserve）不接新的副本。
func (e *Engine) pickNodes(ctx context.Context) ([]chunk.Node, error) {
	nodes, err := e.Meta.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	e.prunePlaced(nodes)
	type cand struct {
		chunk.Node
		load int64
	}
	var rest []cand
	for _, n := range nodes {
		if n.ID == e.id || n.Addr == "" || !nodeIsLive(n) || nodeFull(n) {
			continue
		}
		rest = append(rest, cand{chunk.Node{ID: n.ID, Addr: n.Addr}, e.nodeLoad(n)})
	}
	sort.SliceStable(rest, func(i, j int) bool {
		return lessLoaded(rest[i].Node.ID, rest[i].load, rest[j].Node.ID, rest[j].load, nodes)
	})
	out := make([]chunk.Node, 0, len(rest)+1)
	out = append(out, chunk.Node{ID: e.id})
	for _, c := range rest {
		out = append(out, c.Node)
	}
	return out, nil
}

// nodeFull 判断一个节点的盘是不是快满了。没报盘的大小的按没满算。
func nodeFull(n Node) bool {
	return n.DiskTotal > 0 && n.DiskFree < freeReserve
}

// nodeLoad 是一个节点此刻背了多少数据：名册里记的块占用，加上它最近一次心跳之后本机又放上去的。
// 心跳几秒才报一次，一批并发上传要是都按同一份名册挑节点，会全挤到同一台上。
// 只有本机放上去的那部分算得出来，别的节点放的等下一次心跳。
func (e *Engine) nodeLoad(n Node) int64 {
	e.placeMu.Lock()
	defer e.placeMu.Unlock()
	load := n.ChunkBytes
	if m, ok := e.placed[n.ID]; ok {
		if m.at.After(n.LastSeen) {
			load += m.bytes
		} else {
			delete(e.placed, n.ID)
		}
	}
	return load
}

// prunePlaced 把已经算进心跳的记录清掉，表里最多留节点个数那么几条。
func (e *Engine) prunePlaced(nodes []Node) {
	e.placeMu.Lock()
	for id, m := range e.placed {
		if !slices.ContainsFunc(nodes, func(n Node) bool { return n.ID == id && m.at.After(n.LastSeen) }) {
			delete(e.placed, id)
		}
	}
	e.placeMu.Unlock()
}

// notePlaced 记下刚往这几个节点上放了一份数据。
func (e *Engine) notePlaced(ids []string, size int64) {
	e.placeMu.Lock()
	if e.placed == nil {
		e.placed = make(map[string]placedMark)
	}
	now := time.Now()
	for _, id := range ids {
		m := e.placed[id]
		m.bytes += size
		m.at = now
		e.placed[id] = m
	}
	e.placeMu.Unlock()
}

// lessLoaded 比较两个节点谁更空：按「块占用 ÷ 盘的大小」这个比例，比例小的排前面；比例一样（比如都还没数据）
// 按名字排，保证每台算出来的顺序一样。盘的大小没报的按 1 GiB 算。
func lessLoaded(idA string, loadA int64, idB string, loadB int64, nodes []Node) bool {
	ra := float64(loadA) / float64(diskWeight(idA, nodes))
	rb := float64(loadB) / float64(diskWeight(idB, nodes))
	if ra != rb {
		return ra < rb
	}
	return idA < idB
}

func diskWeight(id string, nodes []Node) int64 {
	for _, n := range nodes {
		if n.ID == id && n.DiskTotal > 0 {
			return n.DiskTotal
		}
	}
	return 1 << 30
}

// nodeIsLive 按名册判断一个节点此刻算不算在线：状态是在线，并且最近一次心跳还在时限内。
// 状态是控制器改的，可能慢半拍；心跳时间是自己报的，更及时。两个都看。
func nodeIsLive(n Node) bool {
	return n.Status == NodeOnline && !n.LastSeen.IsZero() && time.Since(n.LastSeen) <= offlineAfter
}

// liveNodes 是名册里此刻在线的节点（含本机）。
func liveNodes(nodes []Node) []Node {
	var out []Node
	for _, n := range nodes {
		if nodeIsLive(n) {
			out = append(out, n)
		}
	}
	return out
}

// nodeAddr 按名册取一个节点的内部地址。
func (e *Engine) nodeAddr(ctx context.Context, id string) (string, error) {
	n, err := e.Meta.GetNode(ctx, id)
	if err != nil {
		return "", err
	}
	if n.Addr == "" {
		return "", fmt.Errorf("节点 %s 没有登记地址", id)
	}
	return n.Addr, nil
}

// ---- 控制器 ----

// control 是控制器，只在主节点上跑，每轮三件事：判定谁离线、给副本不够的块补副本、删掉多余的副本。
// 它只看名册和副本清单做决定；搬数据是让源节点把块推给目标节点，经过本机中转，不占主节点的磁盘。
func (e *Engine) control() {
	ctx, cancel := context.WithTimeout(e.ctx, controlTimeout)
	defer cancel()

	nodes, err := e.Meta.ListNodes(ctx)
	if err != nil {
		e.log.Warn("控制器读节点名册失败", "err", err)
		return
	}
	for _, n := range nodes {
		if n.ID == e.id || n.Status == NodeRemoving {
			continue
		}
		live := !n.LastSeen.IsZero() && time.Since(n.LastSeen) <= offlineAfter
		switch {
		case live && n.Status != NodeOnline:
			_ = e.Meta.SetNodeStatus(ctx, n.ID, NodeOnline)
			e.log.Info("节点上线", "node", n.ID)
		case !live && n.Status == NodeOnline:
			_ = e.Meta.SetNodeStatus(ctx, n.ID, NodeOffline)
			e.log.Warn("节点离线", "node", n.ID, "last_seen", n.LastSeen.Local().Format(time.RFC3339))
		}
	}
	want := e.Replicas()
	e.repair(ctx, want)
	e.trim(ctx, want)
}

// repair 给在线副本数不够的块补副本：挑一个还活着的副本当源，把块推到一个还没有这份的节点，再登记上。
// 从上一轮停下的地方接着找；一个活着的副本都没有的块做不了什么，跳过它继续往后。
func (e *Engine) repair(ctx context.Context, want int) {
	for {
		need, err := e.Meta.UnderReplicated(ctx, want, e.repairAfter, placeBatch)
		if err != nil {
			e.log.Warn("控制器找副本不够的块失败", "err", err)
			return
		}
		for _, p := range need {
			if ctx.Err() != nil {
				return
			}
			e.repairChunk(ctx, p, want)
			e.repairAfter = p.Chunk
		}
		if len(need) < placeBatch {
			e.repairAfter = ""
			return
		}
	}
}

func (e *Engine) repairChunk(ctx context.Context, p Placement, want int) {
	nodes, err := e.Meta.ListNodes(ctx)
	if err != nil {
		return
	}
	var live []string
	for _, n := range liveNodes(nodes) {
		if slices.Contains(p.Nodes, n.ID) {
			live = append(live, n.ID)
		}
	}
	if len(live) >= want {
		return
	}
	if len(live) == 0 {
		// 一个活着的副本都没有：要么等离线的节点回来，要么数据确实丢了。十分钟里只报一次。
		if last, ok := e.unfixable.Load(p.Chunk); !ok || time.Since(last.(time.Time)) > 10*time.Minute {
			e.unfixable.Store(p.Chunk, time.Now())
			e.log.Error("数据块没有任何可用副本，等离线节点回来才能恢复", "chunk", p.Chunk, "registered_on", p.Nodes)
		}
		return
	}
	targets, err := e.pickNodes(ctx)
	if err != nil {
		return
	}
	target := ""
	for _, t := range targets {
		if !slices.Contains(p.Nodes, t.ID) {
			target = t.ID
			break
		}
	}
	if target == "" {
		return // 没有多余的节点可以放
	}
	e.unfixable.Delete(p.Chunk)
	if err := e.pushChunk(ctx, p.Chunk, live[0], target); err != nil {
		e.log.Warn("补副本失败", "chunk", p.Chunk, "from", live[0], "to", target, "err", err)
		return
	}
	if err := e.Meta.PlaceChunk(ctx, p.Chunk, target); err != nil {
		if errors.Is(err, ErrNotFound) {
			e.log.Info("补副本的这会儿这块已经没人引用了，不用登记", "chunk", p.Chunk, "node", target)
		} else {
			e.log.Warn("补副本之后登记失败", "chunk", p.Chunk, "node", target, "err", err)
		}
	}
}

// pushChunk 把一块从 source 节点搬到 target 节点，经本机中转。两个节点都不是本机时数据会流过本节点，
// 这是补副本而不是正常写入，可以接受；目标节点会校验内容编号，推错了不算数。
// 本机有这份就直接读本机的文件，不从别的节点绕一圈。
func (e *Engine) pushChunk(ctx context.Context, id, source, target string) error {
	size, err := e.Meta.ChunkSize(ctx, id)
	if err != nil {
		return err
	}
	spec := chunk.Spec{ID: id, Size: size}
	// 一次搬运有时限：一块最大 16 MiB，内网里几秒钟的事
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	c := e.ch.Client()
	if source != e.id {
		srcAddr, err := e.nodeAddr(ctx, source)
		if err != nil {
			return err
		}
		// 本机在副本清单里但排在后面：它那份是离线前写的，以活着的源为准
		rc, err := c.GetChunk(ctx, srcAddr, spec)
		if err != nil {
			return err
		}
		defer rc.Close()
		if target == e.id {
			return e.ch.Keep(ctx, spec, rc)
		}
		addr, err := e.nodeAddr(ctx, target)
		if err != nil {
			return err
		}
		return c.PutChunkReader(ctx, addr, spec, rc)
	}
	if target == e.id {
		return nil
	}
	addr, err := e.nodeAddr(ctx, target)
	if err != nil {
		return err
	}
	return c.PutChunk(ctx, addr, spec, e.ch.Path(id))
}

// trim 把副本数超过 want 的块去掉多余的：离线的节点回来之后，它的数据已经补到了别的节点上，现在多了。
// 先摘登记、再删文件——中间断电，留下的孤儿文件由那个节点的巡检清掉。
func (e *Engine) trim(ctx context.Context, want int) {
	for {
		list, err := e.Meta.OverReplicated(ctx, want, e.trimAfter, placeBatch)
		if err != nil {
			e.log.Warn("控制器找副本过多的块失败", "err", err)
			return
		}
		for _, p := range list {
			if ctx.Err() != nil {
				return
			}
			e.trimChunk(ctx, p, want)
			e.trimAfter = p.Chunk
		}
		if len(list) < placeBatch {
			e.trimAfter = ""
			return
		}
	}
}

func (e *Engine) trimChunk(ctx context.Context, p Placement, want int) {
	nodes, err := e.Meta.ListNodes(ctx)
	if err != nil {
		return
	}
	type placed struct {
		id   string
		load int64
	}
	var live []placed
	for _, n := range liveNodes(nodes) {
		if slices.Contains(p.Nodes, n.ID) {
			live = append(live, placed{n.ID, e.nodeLoad(n)})
		}
	}
	// 从背得最多的节点开始去：数据多的越该先卸下来。本机的留到最后。
	sort.SliceStable(live, func(i, j int) bool {
		if (live[i].id == e.id) != (live[j].id == e.id) {
			return live[j].id == e.id
		}
		return lessLoaded(live[j].id, live[j].load, live[i].id, live[i].load, nodes)
	})
	for len(live) > want {
		victim := live[0]
		live = live[1:]
		if err := e.Meta.UnplaceChunk(ctx, p.Chunk, victim.id); err != nil {
			e.log.Warn("去掉多余副本时摘登记失败", "chunk", p.Chunk, "node", victim.id, "err", err)
			return
		}
		if err := e.deleteChunkAt(ctx, p.Chunk, victim.id); err != nil {
			e.log.Warn("去掉多余副本时删文件失败（那个节点的巡检会接着清）", "chunk", p.Chunk, "node", victim.id, "err", err)
		}
	}
}

// deleteChunkAt 让 node 删掉一块（本机直接删）。只删保护期之外的文件，保护期内的留给那个节点的巡检。
func (e *Engine) deleteChunkAt(ctx context.Context, id, node string) error {
	if node == e.id {
		e.ch.RemoveStale(id, chunk.Grace)
		return nil
	}
	addr, err := e.nodeAddr(ctx, node)
	if err != nil {
		return err
	}
	return e.ch.Client().DeleteChunk(ctx, addr, id)
}

// ---- 巡检 ----

// audit 对照元数据巡检本机的块目录。它不是控制器，每个节点自己跑自己的，只管本机的文件和本机的登记：
//   - 登记在本机、磁盘上却没有的：把登记摘掉，控制器会从别的节点补回来。
//   - 磁盘上有、登记里没有的：没人引用的删掉（没提交成功的上传、删漏的）；还有人引用的，
//     本机这份校验得过就重新登记上——它可能是仅存的一份，绝不能因为「登记里没有」就删。
//
// 先读登记、后列目录，顺序不能反。两次读之间总会有新的块放到本机来：登记读在前、目录列在后，
// 「登记里有、目录里没有」才一定是真缺了。反过来先列目录，这中间刚放上来、登记比目录快照晚的块
// 会被当成缺的摘掉登记——两个副本节点同时摘，这块就没有任何副本了。摘之前再单独看一眼磁盘，双保险。
func (e *Engine) audit() {
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Minute)
	defer cancel()
	_ = e.g.Barrier(ctx)
	var registered []string
	after := ""
	for {
		ids, err := e.Meta.ChunksOnNode(ctx, e.id, after, 1000)
		if err != nil {
			e.log.Warn("巡检读副本清单失败", "err", err)
			return
		}
		registered = append(registered, ids...)
		if len(ids) < 1000 {
			break
		}
		after = ids[len(ids)-1]
	}
	ents, used, err := e.ch.List()
	if err != nil {
		e.log.Warn("巡检读块目录失败", "err", err)
		return
	}
	e.chunkBytes.Store(used)
	missing := missingChunks(registered, ents, e.ch.Exists)
	if len(missing) > 0 {
		if err := e.Meta.UnplaceChunks(ctx, missing, e.id); err != nil {
			e.log.Warn("巡检摘掉缺失块的登记失败", "err", err)
		} else {
			e.log.Warn("巡检发现本机缺少数据块，已摘掉登记、等控制器从别的节点补回", "count", len(missing))
		}
	}
	orphans, healed := 0, 0
	for id, en := range ents {
		if time.Since(en.Mtime) < chunk.Grace {
			continue
		}
		size, err := e.Meta.ChunkSize(ctx, id)
		switch {
		case errors.Is(err, ErrNotFound):
			// 没有任何内容引用这块：确定是垃圾。
			if e.ch.RemoveStale(id, chunk.Grace) {
				orphans++
			}
		case err != nil:
			e.log.Warn("巡检查块的引用情况失败", "err", err)
		case e.ch.Verify(id, size):
			if relink(ctx, e.Meta, id, e.id, e.log) {
				healed++
			}
		default:
			// 还有人引用，但本机这份是坏的。它没登记，没人会来读；删掉之后控制器照着名册补一份好的。
			if e.ch.RemoveStale(id, chunk.Grace) {
				orphans++
			}
		}
	}
	if orphans > 0 {
		e.log.Info("巡检清掉了没人要的数据块", "count", orphans)
	}
	if healed > 0 {
		e.log.Info("巡检把本机完好的数据块重新登记上了", "count", healed)
	}
}

// relinker 是巡检重新登记一块时要用的两个元数据操作。
type relinker interface {
	ChunkSize(ctx context.Context, id string) (int64, error)
	PlaceChunk(ctx context.Context, id, node string) error
}

// relink 把一块「磁盘上完好、登记里没有」的块重新登记到本机名下，登记上了返回 true。
// 查引用和登记之间这块正好被删了的话 PlaceChunk 回 ErrNotFound，那本来就不该登，不算错：
// 删一个对象要删的每一块都会走一遍这里，当成错的话删一次就刷一屏告警。
func relink(ctx context.Context, m relinker, id, node string, log *slog.Logger) bool {
	if err := m.PlaceChunk(ctx, id, node); err != nil {
		if !errors.Is(err, ErrNotFound) {
			log.Warn("巡检重新登记数据块失败", "err", err)
		}
		return false
	}
	return true
}

// missingChunks 算出哪些块「登记在本机、磁盘上却没有」，顺便把登记过的从文件表里划掉，剩下的就是没登记的文件。
// present 是摘登记之前对单个块的复查：列目录之后才放上来的块，登记比目录快照新，文件其实在，不能算缺。
func missingChunks(registered []string, ents map[string]chunk.Entry, present func(string) bool) []string {
	var missing []string
	for _, id := range registered {
		if _, ok := ents[id]; ok {
			delete(ents, id)
			continue
		}
		if !present(id) {
			missing = append(missing, id)
		}
	}
	return missing
}

// ---- 成员变更 ----

// configRequest 是成员变更的内部请求，只有主节点执行，别的节点收到就转交给主节点。
type configRequest struct {
	Action string `json:"action"` // addVoter（加入或提升） / demote（降为无投票权） / remove（移出）
	ID     string `json:"id"`
	Addr   string `json:"addr"`
}

// raftConfig 请主节点执行一次成员变更，最多等 waitLeader。
func (e *Engine) raftConfig(ctx context.Context, req configRequest) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(waitLeader)
	for {
		addr, ok := e.g.leaderAddr()
		if !ok {
			addr, ok = e.g.bootstrap, e.g.bootstrap != ""
		}
		if ok {
			st, err := e.g.post(ctx, addr, "/v1/cluster/config", raw, nil)
			switch {
			case err == nil:
				return nil
			case st == http.StatusBadRequest:
				return err // 主节点明确拒绝了（比如要摘掉最后一个有投票权的节点），换哪个节点都一样
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("集群此刻没有主节点，成员变更没有执行: %w", ErrUnavailable)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (e *Engine) handleConfig(w http.ResponseWriter, r *http.Request) {
	g := e.g
	var req configRequest
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil || !ValidNodeID(req.ID) {
		writeJSON(w, http.StatusBadRequest, errBody{"非法的成员变更请求"})
		return
	}
	if !g.isLeader() {
		if addr, ok := g.leaderAddr(); ok {
			raw, _ := json.Marshal(req)
			if st, err := g.post(r.Context(), addr, "/v1/cluster/config", raw, nil); err != nil {
				if st == http.StatusOK {
					st = http.StatusBadGateway
				}
				writeJSON(w, st, errBody{err.Error()})
			} else {
				writeJSON(w, http.StatusOK, struct{}{})
			}
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, errBody{"集群此刻没有主节点，请稍后重试"})
		return
	}
	cfg := g.r.GetConfiguration().Configuration()
	known, isVoter := false, false
	voters := 0
	for _, s := range cfg.Servers {
		if string(s.ID) == req.ID {
			known, isVoter = true, s.Suffrage == raft.Voter
		}
		if s.Suffrage == raft.Voter {
			voters++
		}
	}
	if !known {
		writeJSON(w, http.StatusBadRequest, errBody{"节点 " + req.ID + " 还不在集群里，先让它加入"})
		return
	}
	// 已经是要的状态就不用再改一次：同一个请求重复发来，或者两个管理员同时点了，结果都一样
	if already := (req.Action == "addVoter") == isVoter; already {
		writeJSON(w, http.StatusOK, struct{}{})
		return
	}
	if (req.Action == "remove" || req.Action == "demote") && isVoter && voters <= 1 {
		writeJSON(w, http.StatusBadRequest, errBody{"至少要保留一个有投票权的节点"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var f raft.Future
	switch req.Action {
	case "addVoter":
		f = g.r.AddVoter(raft.ServerID(req.ID), raft.ServerAddress(req.Addr), 0, 0)
	case "demote":
		f = g.r.DemoteVoter(raft.ServerID(req.ID), 0, 0)
	case "remove":
		f = g.r.RemoveServer(raft.ServerID(req.ID), 0, 0)
	default:
		writeJSON(w, http.StatusBadRequest, errBody{"不认识的成员变更"})
		return
	}
	if err := waitFuture(ctx, f); err != nil {
		writeJSON(w, statusFor(unavailable(err)), errBody{err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// waitFuture 等一个 Raft 操作结束。多数派不回音时 Raft 那边不会自己结束，这里到点按「没有主节点」处理。
func waitFuture(ctx context.Context, f raft.Future) error {
	done := make(chan error, 1)
	go func() { done <- f.Error() }()
	select {
	case err := <-done:
		if err == nil {
			return nil
		}
		return unavailable(err)
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			return ErrUnavailable
		}
		return ctx.Err()
	}
}

// SetNodeVoter 改一个节点在元数据集群里的投票权：Raft 的成员表和名册一起改。
// 有投票权的节点永久损坏之后，加入一个新节点，再把它设成有投票权，元数据就重新有冗余了。
func (e *Engine) SetNodeVoter(ctx context.Context, id string, voter bool) error {
	n, err := e.Meta.GetNode(ctx, id)
	if err != nil {
		return err
	}
	action := "demote"
	if voter {
		action = "addVoter"
	}
	if err := e.raftConfig(ctx, configRequest{Action: action, ID: id, Addr: n.Addr}); err != nil {
		return err
	}
	return e.Meta.SetNodeVoter(ctx, id, voter)
}

// RemoveNode 把一个不在线的节点移出集群：摘掉它在 Raft 成员表里的席位，摘掉它的全部副本登记，再从名册里删掉。
// 它上面登记着的副本算没了，缺的由控制器从别的节点补——所以只能移除已经离线、数据补齐之后的节点。
func (e *Engine) RemoveNode(ctx context.Context, id string) error {
	n, err := e.Meta.GetNode(ctx, id)
	if err != nil {
		return err
	}
	if id == e.id {
		return errors.New("不能把本机自己移出集群")
	}
	if nodeIsLive(n) {
		return fmt.Errorf("节点 %s 还在线，先把它停掉，等它显示离线之后再移除", id)
	}
	if err := e.raftConfig(ctx, configRequest{Action: "remove", ID: id, Addr: n.Addr}); err != nil {
		return err
	}
	if _, err := e.Meta.UnplaceNode(ctx, id); err != nil {
		return err
	}
	return e.Meta.DeleteNode(ctx, id)
}

// ---- 加入集群 ----

// joinRequest / joinResponse 是「我要加入」的请求和答复。
type joinRequest struct {
	ID   string `json:"id"`
	Addr string `json:"addr"`
}

type joinResponse struct {
	OK bool `json:"ok"`
}

// joinCluster 是加入的一方：反复向 addr 报「我是谁、怎么联系我」，直到集群收下，再等第一条日志复制过来。
// addr 可以是任何一个现有节点；它不是主节点时会替我们转交。
func (e *Engine) joinCluster(addr string) error {
	body, err := json.Marshal(joinRequest{ID: e.id, Addr: e.g.advert})
	if err != nil {
		return err
	}
	deadline := time.Now().Add(joinWait)
	for {
		var res joinResponse
		st, err := e.g.post(e.ctx, addr, "/v1/cluster/join", body, &res)
		if err == nil {
			return e.waitJoined(deadline)
		}
		if e.ctx.Err() != nil {
			return e.ctx.Err()
		}
		if st == http.StatusBadRequest {
			return fmt.Errorf("加入集群被拒绝: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("联系 %s 加入集群失败: %w", addr, err)
		}
		select {
		case <-e.ctx.Done():
			return e.ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// waitJoined 等集群承认这次加入：成员变更那条日志（或者一份快照）到了本机之后，本机才算是集群的一员。
func (e *Engine) waitJoined(deadline time.Time) error {
	for {
		if _, id := e.g.r.LeaderWithID(); id != "" && e.g.applied.Load() > 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("集群已收下本机，但元数据还没复制过来；请稍后重启")
		}
		select {
		case <-e.ctx.Done():
			return e.ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// handleJoin 是收下新节点的一方，只有主节点真正执行：把它加进 Raft 的成员表（投票成员不够数就带投票权，
// 否则不带），登记进名册。之后主节点发现它落后太多，会自动做一份快照发过去。
func (e *Engine) handleJoin(w http.ResponseWriter, r *http.Request) {
	g := e.g
	var req joinRequest
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil || !ValidNodeID(req.ID) || !validAddr(req.Addr) {
		writeJSON(w, http.StatusBadRequest, errBody{"非法的加入请求（要有节点名和「主机:端口」形式的内部地址）"})
		return
	}
	raw, _ := json.Marshal(req)
	if !g.isLeader() {
		if addr, ok := g.leaderAddr(); ok {
			var res joinResponse
			if _, err := g.post(r.Context(), addr, "/v1/cluster/join", raw, &res); err == nil {
				writeJSON(w, http.StatusOK, res)
				return
			} else {
				writeJSON(w, statusFor(err), errBody{err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusServiceUnavailable, errBody{"集群此刻没有主节点，请稍后重试"})
		return
	}
	if req.ID == g.id {
		writeJSON(w, http.StatusBadRequest, errBody{"不能让自己加入自己：本机已经在集群里了"})
		return
	}
	voters := 0
	known := false
	for _, s := range g.r.GetConfiguration().Configuration().Servers {
		if string(s.ID) == req.ID {
			known = true
		}
		if s.Suffrage == raft.Voter {
			voters++
		}
	}
	voter := voters < maxVoters
	if !known {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		var f raft.Future
		if voter {
			f = g.r.AddVoter(raft.ServerID(req.ID), raft.ServerAddress(req.Addr), 0, 0)
		} else {
			f = g.r.AddNonvoter(raft.ServerID(req.ID), raft.ServerAddress(req.Addr), 0, 0)
		}
		if err := waitFuture(ctx, f); err != nil {
			writeJSON(w, statusFor(unavailable(err)), errBody{err.Error()})
			return
		}
		e.log.Info("节点加入集群", "node", req.ID, "addr", req.Addr, "voter", voter)
	}
	// 先登记进名册：主节点往它那里复制日志之前，要能按名字查到它的地址
	n := Node{ID: req.ID, Addr: req.Addr, Status: NodeOnline, Voter: voter, StartedAt: now(), LastSeen: now(), Version: "joining"}
	if old, err := e.Meta.GetNode(r.Context(), req.ID); err == nil {
		n.StartedAt, n.Hostname, n.Version, n.Voter = old.StartedAt, old.Hostname, old.Version, old.Voter
		n.Status = old.Status
	}
	if err := e.Meta.UpsertNode(r.Context(), n); err != nil {
		writeJSON(w, statusFor(err), errBody{err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, joinResponse{OK: true})
}
