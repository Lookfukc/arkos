package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
)

// meta 是 Meta 的实现：每个方法自己判断这条数据归哪个分区，再把读或写送过去。
type meta struct{ e *Engine }

// ---- 读 ----

// readers 是全部读操作。读要能跨节点做：本机不是这个分区的副本时，把「操作名 + 参数」发给一个副本去读。
// 所以每个读操作都登记成一个「在只读快照上执行」的函数。
type readFn func(r *shard.Reader, args json.RawMessage) (any, bool, error)

// remoteReadWait 是「请别的节点替本机读」一共最多等多久（所有节点加起来）。
const remoteReadWait = 8 * time.Second

// 一个分区的副本凑不够多数派时（停了节点，或者本机和别的节点断开了），它选不出主节点，读和写都做不了，
// 要等停掉的节点回来。本机等满对齐的时间就会知道这一点；之后：
//   - minorityWait 是再给别的节点多少时间（它们多半也读不了，不值得每个请求都等满 remoteReadWait）；
//   - minorityMemo 是这之后多久之内的读写直接回「暂时不可用」，不再每个请求都重新等一遍。
const (
	minorityWait = 1500 * time.Millisecond
	minorityMemo = 2 * time.Second
)

var readers = map[string]readFn{}

func register[A any, R any](op string, fn func(*shard.Reader, *A) (R, bool, error)) {
	readers[op] = func(r *shard.Reader, raw json.RawMessage) (any, bool, error) {
		var a A
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &a); err != nil {
				return nil, false, model.ErrInvalidArgument
			}
		}
		return fn(r, &a)
	}
}

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return raw
}

// isMember 说明本机现在是不是一个分区的组成员。刚起来、还没被主节点加进去的节点虽然有组，但还不是成员：
// 它那份是空的，不能拿去回答别人。
func (e *Engine) isMember(id uint64) bool {
	g := e.m.Group(id)
	if g == nil {
		return false
	}
	for _, p := range g.Peers() {
		if p.ID == e.id {
			return true
		}
	}
	return false
}

// query 在一个分区上读：本机是它的成员就在本机读（先追上主节点）；不是就请一个成员替本机读。
func query[A any, R any](ctx context.Context, e *Engine, sid uint64, op string, args *A) (R, bool, error) {
	var zero R
	fn := readers[op]
	if fn == nil {
		return zero, false, fmt.Errorf("没有这个读操作: %s", op)
	}
	base := ctx
	if e.minority(sid) {
		return zero, false, errNoQuorum
	}
	// 这个请求开头的那次对齐（见 Engine.Barrier）已经问满了也没有一台答上来，或者本机是成员、组里却没有主节点、
	// 等了一小会儿也没选出来：多半是刚停了主节点而副本凑不够多数派（比如两台的集群停了一台），
	// 不用让这个请求一直挂到客户端超时。开头那次对齐是「问不到主节点」没做成的，走之前再问一遍别的节点，
	// 万一是本机这一份落后了。
	if e.withoutLeader(base, sid) {
		if shard.NoLeader(base, sid) {
			if v, ok, err := remoteQueryWithin[A, R](base, e, sid, op, args, minorityWait); err == nil {
				return v, ok, nil
			}
		}
		return zero, false, errNoQuorum
	}
	ctx = e.m.Barrier(ctx, sid)
	if e.isMember(sid) {
		var out R
		var ok bool
		err := e.m.Read(ctx, sid, func(r *shard.Reader) error {
			v, o, err := fn(r, mustJSON(args))
			if err != nil {
				return err
			}
			out, ok = v.(R), o
			return nil
		})
		if err == nil {
			return out, ok, nil
		}
		if !errors.Is(err, shard.ErrNotReady) {
			return zero, false, err
		}
		// 对齐没做成、组里又没有主节点能答（见 shard.ErrNoLeader）：等够了也选不出来，这个分区凑不够多数派。
		// 记下来，接下来一会儿的读写直接回「暂时不可用」；走之前再问一遍别的节点，万一是本机落后了。
		if e.leaderless(sid) || shard.NoLeader(ctx, sid) {
			e.noteMinority(sid)
			return remoteQueryWithin[A, R](base, e, sid, op, args, minorityWait)
		}
	}
	// 请别的节点读的时候带上原来的期限，不带本机对齐失败的那个原因。
	return remoteQuery[A, R](base, e, sid, op, args)
}

// errNoQuorum 是一个分区的副本凑不够多数派、选不出主节点时读写得到的错误。
var errNoQuorum = fmt.Errorf("%w: 这个分区的副本凑不够多数派，现在选不出主节点", model.ErrUnavailable)

// leaderless 说明本机这个分区的组里现在有没有记着主节点。组都还没有（这个分区还没复制到本机）时说不准，按有算。
func (e *Engine) leaderless(sid uint64) bool {
	g := e.m.Group(sid)
	return g != nil && g.Leader() == ""
}

// leaderWait 是发现一个分区没有主节点之后，最多再等多久看它选不选得出来（见 waitForLeader）。
const leaderWait = 2 * time.Second

// waitForLeader 等一个分区的组记下主节点。等到了回 true；等满 leaderWait（或者 ctx 先结束）还没有，回 false。
// 选主节点通常一两秒就完；等满还没有，说明副本凑不够多数派。
func (e *Engine) waitForLeader(ctx context.Context, sid uint64) bool {
	timer := time.NewTimer(leaderWait)
	defer timer.Stop()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for e.leaderless(sid) {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-t.C:
		}
	}
	return true
}

// settleWait 是一个组打开之后、还没有主节点不算「选不出来」的时间：刚起来要一两秒才选得出来，机器忙的时候更久。
const settleWait = 10 * time.Second

// withoutLeader 说明这个分区现在是不是选不出主节点；确认了就记下来（见 minority）。两种情况算确认：
// 这个请求开头的那次对齐（见 Engine.Barrier）已经问满了也没有一台答上来；本机是它的成员，组里却没有主节点，
// 等了一小会儿（leaderWait）也没选出来。
//
// 组一打开还没有主节点是正常的（见 settleWait），这期间不当成选不出来：交给 Raft 自己去等，它等得到。
func (e *Engine) withoutLeader(ctx context.Context, sid uint64) bool {
	if shard.NoLeader(ctx, sid) {
		e.noteMinority(sid)
		return true
	}
	g := e.m.Group(sid)
	if g == nil || (!g.HadLeader() && time.Since(g.OpenSince()) < settleWait) {
		return false
	}
	if e.isMember(sid) && e.leaderless(sid) && !e.waitForLeader(ctx, sid) {
		e.noteMinority(sid)
		return true
	}
	return false
}

// withoutQuorum 说明对一个分区现在不该读也不该写：刚确认过选不出主节点，或者现在就确认了。
func (e *Engine) withoutQuorum(ctx context.Context, sid uint64) bool {
	return e.minority(sid) || e.withoutLeader(ctx, sid)
}

// minority 说明这个分区是不是刚刚才确认过「凑不够多数派」。
func (e *Engine) minority(sid uint64) bool {
	e.minmu.Lock()
	defer e.minmu.Unlock()
	t, ok := e.noQuorum[sid]
	return ok && time.Since(t) < minorityMemo
}

func (e *Engine) noteMinority(sid uint64) {
	e.minmu.Lock()
	if e.noQuorum == nil {
		e.noQuorum = map[uint64]time.Time{}
	}
	e.noQuorum[sid] = time.Now()
	e.minmu.Unlock()
}

// queryRoot 在根分区上读，不区分「没找到」。
func queryRoot[A any, R any](ctx context.Context, e *Engine, op string, args *A) (R, error) {
	v, _, err := query[A, R](ctx, e, shard.Root, op, args)
	return v, err
}

// get 在根分区上按名字或编号取一条；没有就是 ErrNotFound。
func get[A any, R any](ctx context.Context, e *Engine, op string, args *A) (R, error) {
	v, ok, err := query[A, R](ctx, e, shard.Root, op, args)
	if err != nil {
		return v, err
	}
	if !ok {
		return v, model.ErrNotFound
	}
	return v, nil
}

type readReq struct {
	Shard uint64          `json:"shard"`
	Op    string          `json:"op"`
	Args  json.RawMessage `json:"args"`
}

type readResp struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Err    *model.WireErr  `json:"err,omitempty"`
}

func remoteQuery[A, R any](ctx context.Context, e *Engine, sid uint64, op string, args *A) (R, bool, error) {
	return remoteQueryWithin[A, R](ctx, e, sid, op, args, remoteReadWait)
}

// remoteQueryWithin 同 remoteQuery，所有节点加起来的等待时间由 wait 定。
func remoteQueryWithin[A, R any](ctx context.Context, e *Engine, sid uint64, op string, args *A, wait time.Duration) (R, bool, error) {
	var zero R
	body, err := json.Marshal(readReq{Shard: sid, Op: op, Args: mustJSON(args)})
	if err != nil {
		return zero, false, err
	}
	// 挨个节点问的时间加起来有个上限（每个节点自己也要先对齐，见 handleRead），集群真的选不出主节点时
	// 请求不至于一直挂着。
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var last error
	for _, addr := range e.m.Candidates(ctx, sid) {
		data, err := e.m.Request(ctx, addr, http.MethodPost, "/v1/store/read", body)
		if err != nil {
			last = err
			continue
		}
		var res readResp
		if err := json.Unmarshal(data, &res); err != nil {
			last = err
			continue
		}
		if res.Err != nil {
			return zero, false, res.Err.ToError()
		}
		var out R
		if len(res.Result) > 0 && string(res.Result) != "null" {
			if err := json.Unmarshal(res.Result, &out); err != nil {
				return zero, false, err
			}
		}
		return out, res.OK, nil
	}
	return zero, false, unavailable(ctx, last)
}

// unavailable 把「问了一圈都问不到」统一成 ErrUnavailable（调用方自己先超时了就原样报）。
func unavailable(ctx context.Context, last error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %v", model.ErrUnavailable, last)
}

// handleRead：POST /v1/store/read，替别的节点在本机读一个分区。
func (e *Engine) handleRead(w http.ResponseWriter, r *http.Request) {
	var req readReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	fn := readers[req.Op]
	if fn == nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("没有这个读操作: %s", req.Op))
		return
	}
	if !e.isMember(req.Shard) {
		writeErr(w, http.StatusServiceUnavailable, model.ErrUnavailable)
		return
	}
	var out any
	var ok bool
	err := e.m.Read(r.Context(), req.Shard, func(rd *shard.Reader) error {
		var err error
		out, ok, err = fn(rd, req.Args)
		return err
	})
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, readResp{OK: ok, Result: mustJSON(out)})
}

func statusFor(err error) int {
	if errors.Is(err, model.ErrUnavailable) {
		return http.StatusServiceUnavailable
	}
	var s *model.S3Error
	if errors.As(err, &s) {
		return s.Status
	}
	return http.StatusInternalServerError
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

type errBody struct {
	Error string `json:"error"`
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, errBody{Error: err.Error()})
}

// ---- 写 ----

func newCommand(op uint32, head any, data []byte) (model.Command, error) {
	raw, err := json.Marshal(head)
	if err != nil {
		return model.Command{}, err
	}
	if len(raw) > model.MaxHead {
		return model.Command{}, fmt.Errorf("命令头太长: %d 字节", len(raw))
	}
	return model.Command{Op: op, Head: raw, Data: data}, nil
}

// proposeRoot 提交一条根分区的命令，等它生效。ret 接状态机的返回值。
func proposeRoot(ctx context.Context, e *Engine, op uint32, head any, ret any) error {
	if e.withoutQuorum(ctx, shard.Root) {
		return errNoQuorum
	}
	cmd, err := newCommand(op, head, nil)
	if err != nil {
		return err
	}
	out, err := e.m.Propose(ctx, shard.Root, cmd)
	if err != nil {
		return err
	}
	if err := out.ToError(); err != nil {
		return err
	}
	return out.Value(ret)
}

// objectOp 提交一条对象分区的命令。命令落在哪个分区由桶决定。刚分裂过、手里的分区表还是旧的，
// 状态机会回 ErrMoved：让缓存作废，等一小会儿重新找分区再提交；等了 movedWait 还是这样，
// 就回 ErrSplitting（503），客户端稍后重试即可。
func (e *Engine) objectOp(ctx context.Context, bid uint64, fn func(sid uint64) (model.Command, error)) (*model.Outcome, error) {
	var (
		out      *model.Outcome
		err      error
		deadline = time.Now().Add(e.movedWait)
	)
	for {
		var s model.Shard
		if s, err = e.bucketShardWait(ctx, bid); err != nil {
			return nil, err
		}
		var cmd model.Command
		if cmd, err = fn(shardID(s)); err != nil {
			return nil, err
		}
		if e.withoutQuorum(ctx, shardID(s)) {
			return nil, errNoQuorum
		}
		if out, err = e.m.Propose(ctx, shardID(s), cmd); !movedResult(out, err) {
			return out, err
		}
		e.forgetShards()
		if err = e.waitForMove(ctx, deadline); err != nil {
			return nil, err
		}
	}
}

// movedResult 判断这一次提交是不是因为「归别的分区管了」没做成。状态机把它记在命令的结果里
// （命令本身提交上了，只是什么都没改），转交和等主节点的过程里也可能直接回这个错误。
func movedResult(out *model.Outcome, err error) bool {
	return errors.Is(err, model.ErrMoved) || (out != nil && errors.Is(out.ToError(), model.ErrMoved))
}

// waitForMove 是状态机回「归别的分区管了」之后、重试之前的那一等：隔一小会儿，过了 deadline 还没轮到就回 ErrSplitting。
func (e *Engine) waitForMove(ctx context.Context, deadline time.Time) error {
	if time.Now().After(deadline) {
		return model.ErrSplitting
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(50 * time.Millisecond):
	}
	return nil
}

// 常用的读参数。
type (
	NameArgs struct{ ID string }
	IDArgs   struct{ ID int64 }
	PageArgs struct {
		ID   int64
		Page int
		Size int
	}
)

// TouchKey 记下「这把密钥刚刚用过」。每个 S3 请求都会调，所以只在本地攒着，隔几秒合成一条命令提交。
func (m *meta) TouchKey(_ context.Context, accessKey string, t time.Time) error {
	m.e.tmu.Lock()
	if len(m.e.touches) < 5000 {
		m.e.touches[accessKey] = t
	}
	m.e.scheduleLocked()
	m.e.tmu.Unlock()
	return nil
}

// RecordTraffic 累加一次 S3 请求的字节数：记到「这个小时」和「这个小时的这个桶的这种操作」两处，只攒不提交。
func (m *meta) RecordTraffic(_ context.Context, at time.Time, bucket, op string, ingressBytes, egressBytes int64) error {
	hour := at.UTC().Format(trafficHourLayout)
	ingress, egress := max(ingressBytes, 0), max(egressBytes, 0)
	m.e.tmu.Lock()
	defer m.e.tmu.Unlock()
	b := m.e.traffic[hour]
	if b == nil {
		if len(m.e.traffic) >= maxTrafficHours {
			return nil
		}
		b = &TrafficBucket{Hour: hour}
		m.e.traffic[hour] = b
	}
	b.IngressBytes += ingress
	b.EgressBytes += egress
	b.Requests++

	// 桶名里不会有 0，拿它当分隔符
	by := hour + "\x00" + bucket + "\x00" + op
	d := m.e.trafficBy[by]
	if d == nil {
		if len(m.e.trafficBy) >= maxTrafficDetails {
			return nil
		}
		d = &model.TrafficDetail{Hour: hour, Bucket: bucket, Op: op}
		m.e.trafficBy[by] = d
	}
	d.IngressBytes += ingress
	d.EgressBytes += egress
	d.Requests++
	m.e.scheduleLocked()
	return nil
}

const (
	trafficHourLayout = "2006-01-02T15"

	// 攒着的最多 2000 个小时、2 万条明细：再多说明一直没有提交成功，先不记新的
	maxTrafficHours   = 2000
	maxTrafficDetails = 20000
)

// touchDelay 是攒下的统计最多压多久。
const touchDelay = 3 * time.Second

func (e *Engine) scheduleLocked() {
	if e.timer != nil {
		return
	}
	e.timer = time.AfterFunc(touchDelay, e.flushSoon)
}

func (e *Engine) flushSoon() {
	e.tmu.Lock()
	e.timer = nil
	e.tmu.Unlock()
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	e.flush(ctx)
}

// flush 把攒下的「最近使用时间」和流量合成两条命令提交；提交不了就还回去，下一轮再试。
func (e *Engine) flush(ctx context.Context) {
	e.tmu.Lock()
	keys, traffic, details := e.touches, e.traffic, e.trafficBy
	if len(keys) == 0 && len(traffic) == 0 && len(details) == 0 {
		e.tmu.Unlock()
		return
	}
	e.touches, e.traffic, e.trafficBy = map[string]time.Time{}, map[string]*TrafficBucket{}, map[string]*model.TrafficDetail{}
	e.tmu.Unlock()

	items := make([]root.TouchItem, 0, len(keys))
	for k, at := range keys {
		items = append(items, root.TouchItem{Key: k, At: at})
	}
	buckets := make([]model.TrafficBucket, 0, len(traffic))
	for _, b := range traffic {
		buckets = append(buckets, *b)
	}
	list := make([]model.TrafficDetail, 0, len(details))
	for _, d := range details {
		list = append(list, *d)
	}
	back := func() {
		e.tmu.Lock()
		defer e.tmu.Unlock()
		for k, at := range keys {
			if old, ok := e.touches[k]; !ok || old.Before(at) {
				e.touches[k] = at
			}
		}
		for h, b := range traffic {
			if cur := e.traffic[h]; cur == nil {
				e.traffic[h] = b
			} else {
				cur.IngressBytes += b.IngressBytes
				cur.EgressBytes += b.EgressBytes
				cur.Requests += b.Requests
			}
		}
		for k, d := range details {
			if cur := e.trafficBy[k]; cur == nil {
				e.trafficBy[k] = d
			} else {
				cur.IngressBytes += d.IngressBytes
				cur.EgressBytes += d.EgressBytes
				cur.Requests += d.Requests
			}
		}
	}
	if len(items) > 0 {
		if err := proposeRoot(ctx, e, root.OpTouchKeys, root.TouchHead{Items: items}, nil); err != nil {
			back()
			return
		}
	}
	if len(buckets) > 0 || len(list) > 0 {
		if err := proposeRoot(ctx, e, root.OpAddTraffic, root.TrafficHead{Buckets: buckets, Details: list}, nil); err != nil {
			back()
		}
	}
}

// Close 提交最后一批攒下的统计。
func (m *meta) Close() error {
	e := m.e
	e.tmu.Lock()
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	e.tmu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	e.flush(ctx)
	return nil
}

// ---- 根分区上的读写（账号、密钥、设置、名册……都在这里） ----

func init() {
	register("CountAdmins", func(r *shard.Reader, _ *struct{}) (int64, bool, error) {
		n, err := root.CountAdmins(r)
		return n, true, err
	})
	register("GetAdmin", func(r *shard.Reader, a *IDArgs) (model.AdminRec, bool, error) { return root.GetAdmin(r, a.ID) })
	register("GetAdminByName", func(r *shard.Reader, a *NameArgs) (model.AdminRec, bool, error) {
		return root.GetAdminByName(r, a.ID)
	})
	register("ListAdmins", func(r *shard.Reader, _ *struct{}) ([]model.AdminRec, bool, error) {
		list, err := root.ListAdmins(r)
		return list, true, err
	})
	register("GetSession", func(r *shard.Reader, a *NameArgs) (root.SessionRec, bool, error) {
		return root.GetSession(r, a.ID)
	})
	register("GetKey", func(r *shard.Reader, a *NameArgs) (model.AccessKey, bool, error) { return root.GetKey(r, a.ID) })
	register("ListKeys", func(r *shard.Reader, _ *struct{}) ([]model.AccessKey, bool, error) {
		list, err := root.ListKeys(r)
		return list, true, err
	})
	register("GetGroup", func(r *shard.Reader, a *IDArgs) (model.UserGroup, bool, error) { return root.GetGroup(r, a.ID) })
	register("ListGroups", func(r *shard.Reader, _ *struct{}) ([]model.UserGroup, bool, error) {
		list, err := root.ListGroups(r)
		return list, true, err
	})
	register("ListUserGroups", func(r *shard.Reader, a *IDArgs) ([]model.UserGroup, bool, error) {
		list, err := root.ListUserGroups(r, a.ID)
		return list, true, err
	})
	register("GetSetting", func(r *shard.Reader, a *NameArgs) (string, bool, error) {
		v, err := root.GetSetting(r, a.ID)
		return v, true, err
	})
	register("GetBucket", func(r *shard.Reader, a *NameArgs) (model.Bucket, bool, error) { return root.GetBucket(r, a.ID) })
	register("FindBucket", func(r *shard.Reader, a *IDArgs) (model.Bucket, bool, error) { return root.FindBucket(r, uint64(a.ID)) })
	register("ListBuckets", func(r *shard.Reader, _ *struct{}) ([]model.Bucket, bool, error) {
		list, err := root.ListBuckets(r)
		return list, true, err
	})
	register("GetNode", func(r *shard.Reader, a *NameArgs) (model.Node, bool, error) { return root.GetNode(r, a.ID) })
	register("ListNodes", func(r *shard.Reader, _ *struct{}) ([]model.Node, bool, error) {
		list, err := root.ListNodes(r)
		return list, true, err
	})
	register("GetShard", func(r *shard.Reader, a *struct{ ID uint64 }) (model.Shard, bool, error) {
		return root.GetShard(r, a.ID)
	})
	register("ListShards", func(r *shard.Reader, _ *struct{}) ([]model.Shard, bool, error) {
		list, err := root.ListShards(r)
		return list, true, err
	})
	register("ListVolumes", func(r *shard.Reader, _ *struct{}) ([]model.Volume, bool, error) {
		list, err := root.ListVolumes(r)
		return list, true, err
	})
	register("GetVolume", func(r *shard.Reader, a *NameArgs) (model.Volume, bool, error) {
		return root.GetVolume(r, a.ID)
	})
	register("GetUploadIndex", func(r *shard.Reader, a *NameArgs) (root.UploadIndex, bool, error) {
		return root.GetUploadIndex(r, a.ID)
	})
	register("ListLoginLogs", func(r *shard.Reader, a *PageArgs) (model.Page[model.LoginLog], bool, error) {
		p, err := root.ListLoginLogs(r, a.ID, a.Page, a.Size)
		return p, true, err
	})
	register("ListOpLogs", func(r *shard.Reader, a *PageArgs) (model.Page[model.OpLog], bool, error) {
		p, err := root.ListOpLogs(r, a.ID, a.Page, a.Size)
		return p, true, err
	})
	register("QueryTraffic", func(r *shard.Reader, a *struct{ Since time.Time }) ([]model.TrafficBucket, bool, error) {
		list, err := root.QueryTraffic(r, a.Since)
		return list, true, err
	})
	register("QueryTrafficDetail", func(r *shard.Reader, a *struct{ Since time.Time }) ([]model.TrafficDetail, bool, error) {
		list, err := root.QueryTrafficDetail(r, a.Since)
		return list, true, err
	})
}
