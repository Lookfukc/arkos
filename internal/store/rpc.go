package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"arkos/internal/model"
	"arkos/internal/root"
	"arkos/internal/shard"
)

// meta 是 Meta 的实现：每个方法自己判断这条数据归哪个分区，再把读或写送过去。
type meta struct{ e *Engine }

// ---- 读 ----

// readers 是全部读操作。读要能跨节点做：本机不是这个分区的副本时，把「操作名 + 参数」发给一个副本去读。
// 所以每个读操作都登记成一个「在只读快照上执行」的函数。
type readFn func(r *shard.Reader, args json.RawMessage) (any, bool, error)

// remoteReadWait 是「请别的节点替本机读」一共最多等多久（所有节点加起来）。
const remoteReadWait = 8 * time.Second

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
	}
	// 请别的节点读的时候带上原来的期限，不带本机对齐失败的那个原因。
	return remoteQuery[A, R](base, e, sid, op, args)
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
	var zero R
	body, err := json.Marshal(readReq{Shard: sid, Op: op, Args: mustJSON(args)})
	if err != nil {
		return zero, false, err
	}
	// 挨个节点问的时间加起来有个上限（每个节点自己也要先对齐，见 handleRead），集群真的选不出主节点时
	// 请求不至于一直挂着。
	ctx, cancel := context.WithTimeout(ctx, remoteReadWait)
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
// 状态机会回 ErrMoved：让缓存作废，等新的那一段转为可用，重新找分区再提交。
func (e *Engine) objectOp(ctx context.Context, bid uint64, fn func(sid uint64) (model.Command, error)) (*model.Outcome, error) {
	var (
		out *model.Outcome
		err error
	)
	for range 4 {
		var s model.Shard
		if s, err = e.bucketShardWait(ctx, bid); err != nil {
			return nil, err
		}
		var cmd model.Command
		if cmd, err = fn(shardID(s)); err != nil {
			return nil, err
		}
		if out, err = e.m.Propose(ctx, shardID(s), cmd); !errors.Is(err, model.ErrMoved) {
			return out, err
		}
		e.forgetShards()
	}
	return out, err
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
	register("CountLogins", func(r *shard.Reader, a *countArgs) ([]model.LoginCount, bool, error) {
		list, err := root.CountLogins(r, a.ID, a.From, a.Until, a.Offset)
		return list, true, err
	})
	register("CountActions", func(r *shard.Reader, a *countArgs) ([]model.ActionCount, bool, error) {
		list, err := root.CountActions(r, a.ID, a.From, a.Until)
		return list, true, err
	})
}
