package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ---- 错误在节点之间怎么传 ----
//
// 写命令在主节点的状态机上算出结果，其中「不行」的结果要原样带回发起请求的那个节点。
// 哨兵错误（找不到桶、配额超了……）按名字传，到了对面还原成同一个错误值，调用方的 errors.Is 照样认得。

type wireErr struct {
	Name   string     `json:"name,omitempty"` // 普通哨兵错误的文本
	Status int        `json:"status,omitempty"`
	Code   string     `json:"code,omitempty"` // S3 错误码
	Msg    string     `json:"msg"`
	Quota  *quotaWire `json:"quota,omitempty"`
}

type quotaWire struct{ Used, Quota, Growth int64 }

// valueOf 取出指针参数的值；传了空指针就当零值。
func valueOf[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// plainSentinels 是状态机会返回的普通错误；s3Sentinels 是带 HTTP 语义的那些。
var plainSentinels = []error{ErrNotFound, ErrNameTaken, ErrSettingNotFound, ErrContentMismatch, ErrContentMissing}

var s3Sentinels = []*S3Error{
	ErrInvalidBucketName, ErrInvalidArgument, ErrNoSuchBucket, ErrBucketAlreadyOwned, ErrBucketNotEmpty,
	ErrNoSuchKey, ErrNoSuchUpload, ErrInvalidPart, ErrInvalidPartOrder, ErrEntityTooSmall, ErrBadDigest,
	ErrIncompleteBody, ErrContentSHA256Mismatch, ErrQuotaExceeded,
}

func encodeErr(err error) *wireErr {
	w := &wireErr{Msg: err.Error()}
	if q, ok := err.(*QuotaError); ok {
		return &wireErr{Name: "quota", Status: q.Status, Code: q.Code, Msg: q.Message, Quota: &quotaWire{q.Used, q.Quota, q.Growth}}
	}
	if s, ok := err.(*S3Error); ok {
		w.Status, w.Code, w.Msg = s.Status, s.Code, s.Message
		return w
	}
	for _, s := range plainSentinels {
		if errors.Is(err, s) {
			w.Name = s.Error()
			return w
		}
	}
	return w
}

// toError 把传过来的错误还原成本进程里的错误值。
func (w *wireErr) toError() error {
	if w == nil {
		return nil
	}
	if w.Name == "quota" {
		q := &QuotaError{S3Error: S3Error{Status: w.Status, Code: w.Code, Message: w.Msg}}
		if w.Quota != nil {
			q.Used, q.Quota, q.Growth = w.Quota.Used, w.Quota.Quota, w.Quota.Growth
		}
		return q
	}
	if w.Code != "" {
		for _, s := range s3Sentinels {
			if s.Code == w.Code && s.Message == w.Msg {
				return s
			}
		}
		return &S3Error{Status: w.Status, Code: w.Code, Message: w.Msg}
	}
	if w.Name != "" {
		for _, s := range plainSentinels {
			if s.Error() == w.Name {
				if w.Msg == w.Name {
					return s
				}
				return &wrappedSentinel{msg: w.Msg, sent: s}
			}
		}
	}
	return errors.New(w.Msg)
}

// wrappedSentinel 是「哨兵错误 + 补充说明」：文本是传过来的那句，errors.Is 认得出底下那个哨兵。
type wrappedSentinel struct {
	msg  string
	sent error
}

func (e *wrappedSentinel) Error() string { return e.msg }
func (e *wrappedSentinel) Unwrap() error { return e.sent }

// ---- 集群版的 Meta ----

// barrierKey 标记「这个请求已经对齐过了」。
type barrierKey struct{}

// WithBarrier 告诉后面的读：这次请求已经对齐过，不用再来。
func WithBarrier(ctx context.Context) context.Context {
	return context.WithValue(ctx, barrierKey{}, true)
}

type clusterMeta struct {
	g *raftGroup

	mu      sync.Mutex
	touches map[string]time.Time      // 密钥编号 → 最近一次使用时间
	traffic map[string]*TrafficBucket // 小时桶 → 累加值
	timer   *time.Timer               // 已经排好的那一次延迟提交
}

func newClusterMeta(g *raftGroup) *clusterMeta {
	return &clusterMeta{g: g, touches: map[string]time.Time{}, traffic: map[string]*TrafficBucket{}}
}

// call 提交一条写命令。ret 接返回值，back 接回填过的参数（指针参数）；两者的 JSON 都来自状态机真正应用的那一份。
func (cm *clusterMeta) call(ctx context.Context, op string, in, ret, back any) error {
	res, err := cm.g.apply(ctx, op, in)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if res.Err != nil {
		return res.Err.toError()
	}
	if ret != nil && len(res.Ret) > 0 {
		if err := json.Unmarshal(res.Ret, ret); err != nil {
			return fmt.Errorf("decode result of %s: %w", op, err)
		}
	}
	if back != nil && len(res.Args) > 0 {
		if err := json.Unmarshal(res.Args, back); err != nil {
			return fmt.Errorf("decode args of %s: %w", op, err)
		}
	}
	return nil
}

// read 是每个读方法的第一步：先等本机追上主节点，再从只读连接读。
// 同一个请求里第二次以后不再对齐（入口处对齐过一次就够了）。
func (cm *clusterMeta) read(ctx context.Context) {
	if ctx.Value(barrierKey{}) == bool(true) {
		return
	}
	_ = cm.g.Barrier(ctx)
}

// ro 给出当前的只读连接。从快照恢复的那一瞬间连接会被换掉，等它换完再给。
func (cm *clusterMeta) ro() *sqliteMeta {
	if m := cm.g.reader(); m != nil {
		return m
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if m := cm.g.reader(); m != nil {
			return m
		}
	}
	// 等不到说明恢复之后没能重新打开库：这个副本已经没法提供服务了
	cm.g.halt(fmt.Errorf("元数据库在恢复之后无法重新打开"))
	return nil
}

// TouchKey 记下「这把密钥刚刚用过」。它每个 S3 请求都会调，所以只在本地攒着，隔几秒合成一条命令提交。
func (cm *clusterMeta) TouchKey(_ context.Context, accessKey string, t time.Time) error {
	cm.mu.Lock()
	if len(cm.touches) < 5000 {
		cm.touches[accessKey] = t
	}
	cm.scheduleLocked()
	cm.mu.Unlock()
	return nil
}

// RecordTraffic 累加一次 S3 请求的字节数，同样只攒不提交。
func (cm *clusterMeta) RecordTraffic(_ context.Context, at time.Time, ingressBytes, egressBytes, requests int64) error {
	if ingressBytes < 0 {
		ingressBytes = 0
	}
	if egressBytes < 0 {
		egressBytes = 0
	}
	hour := at.UTC().Format(trafficHourLayout)
	cm.mu.Lock()
	b := cm.traffic[hour]
	if b == nil {
		if len(cm.traffic) >= 2000 {
			cm.mu.Unlock()
			return nil
		}
		b = &TrafficBucket{Hour: hour}
		cm.traffic[hour] = b
	}
	b.IngressBytes += ingressBytes
	b.EgressBytes += egressBytes
	b.Requests += requests
	cm.scheduleLocked()
	cm.mu.Unlock()
	return nil
}

type touchArgs struct {
	Keys    []touchItem     `json:"keys,omitempty"`
	Traffic []TrafficBucket `json:"traffic,omitempty"`
}

type touchItem struct {
	Key string    `json:"key"`
	At  time.Time `json:"at"`
}

// applyTouch 是状态机那边：把一批「最近使用时间」和流量累加写进库。
func applyTouch(ctx context.Context, m *sqliteMeta, raw []byte) error {
	var a touchArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return err
	}
	for _, k := range a.Keys {
		s := fmtTime(k.At)
		if _, err := m.tx.ExecContext(ctx, `UPDATE access_keys SET last_used_at = ? WHERE access_key = ? AND last_used_at < ?`, s, k.Key, s); err != nil {
			return err
		}
	}
	for _, t := range a.Traffic {
		at, err := time.ParseInLocation(trafficHourLayout, t.Hour, time.UTC)
		if err != nil {
			return fmt.Errorf("流量小时桶 %q 格式不对: %w", t.Hour, err)
		}
		if err := m.RecordTraffic(ctx, at, t.IngressBytes, t.EgressBytes, t.Requests); err != nil {
			return err
		}
	}
	return nil
}

// flush 把攒下的合成一条命令提交；提交不了就还回去，下一轮再试。
func (cm *clusterMeta) flush(ctx context.Context) {
	cm.mu.Lock()
	keys := cm.touches
	traffic := cm.traffic
	if len(keys) == 0 && len(traffic) == 0 {
		cm.mu.Unlock()
		return
	}
	cm.touches = map[string]time.Time{}
	cm.traffic = map[string]*TrafficBucket{}
	cm.mu.Unlock()

	a := touchArgs{Keys: make([]touchItem, 0, len(keys)), Traffic: make([]TrafficBucket, 0, len(traffic))}
	for k, at := range keys {
		a.Keys = append(a.Keys, touchItem{Key: k, At: at})
	}
	for _, b := range traffic {
		a.Traffic = append(a.Traffic, *b)
	}
	res, err := cm.g.apply(ctx, opTouch, a)
	if err != nil || res.Err != nil {
		// 还回去（同一把密钥留时间更晚的那个）
		cm.mu.Lock()
		for k, at := range keys {
			if old, ok := cm.touches[k]; !ok || old.Before(at) {
				cm.touches[k] = at
			}
		}
		for h, b := range traffic {
			if cur := cm.traffic[h]; cur == nil {
				cm.traffic[h] = b
			} else {
				cur.IngressBytes += b.IngressBytes
				cur.EgressBytes += b.EgressBytes
				cur.Requests += b.Requests
			}
		}
		cm.mu.Unlock()
	}
}

// touchDelay 是攒下的统计最多压多久。数据一直不停地来时，每隔这么久提交一次。
const touchDelay = 3 * time.Second

// scheduleLocked 安排一次延迟提交：攒下的统计最多压 touchDelay 这么久，不依赖后台任务在不在跑。
// 已经排了就不再排——到点那一次会把期间攒的都带上。
func (cm *clusterMeta) scheduleLocked() {
	if cm.timer != nil {
		return
	}
	cm.timer = time.AfterFunc(touchDelay, cm.flushSoon)
}

func (cm *clusterMeta) flushSoon() {
	cm.mu.Lock()
	cm.timer = nil
	cm.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cm.flush(ctx)
}

// Close 提交最后一批攒下的统计。
func (cm *clusterMeta) Close() error {
	cm.mu.Lock()
	if cm.timer != nil {
		cm.timer.Stop()
		cm.timer = nil
	}
	cm.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cm.flush(ctx)
	return nil
}
