package admin

import (
	"sort"
	"time"

	"github.com/gin-gonic/gin"

	"arkos/internal/httpx"
	"arkos/internal/store"
)

// 这个文件是「报表」页的数据：一段时间里的流量和请求量（趋势、按存储桶、按操作），外加登录和管理操作的次数。

const (
	reportDayLayout   = "2006-01-02"
	reportShortLayout = "01-02"
	// 流量记录按小时存，键就是这个写法（UTC）
	trafficHourLayout = "2006-01-02T15"
	// 一次最多看这么多天
	reportMaxDays = 366
	// 不超过这么长的范围按小时出点，再长就按天
	reportHourLimit = 48 * time.Hour
)

// reportPoint 是趋势图上的一格：Step 为 hour 时是一个小时，为 day 时是一天。
type reportPoint struct {
	Time         time.Time `json:"time"`
	Label        string    `json:"label"`
	IngressBytes int64     `json:"ingressBytes"`
	EgressBytes  int64     `json:"egressBytes"`
	Requests     int64     `json:"requests"`
}

// reportBucket 是一个存储桶在这段时间里的流量，和它现在的对象数、占用。
// Partial 为 true 表示对象数和占用只算了当前用户有权查看的那部分路径。
type reportBucket struct {
	Name         string `json:"name"`
	Requests     int64  `json:"requests"`
	IngressBytes int64  `json:"ingressBytes"`
	EgressBytes  int64  `json:"egressBytes"`
	Objects      int64  `json:"objects"`
	Size         int64  `json:"size"`
	Partial      bool   `json:"partial"`
}

// reportOp 是 S3 接口的某种操作（PutObject、GetObject 这些名字）在这段时间里的流量。
type reportOp struct {
	Op           string `json:"op"`
	Requests     int64  `json:"requests"`
	IngressBytes int64  `json:"ingressBytes"`
	EgressBytes  int64  `json:"egressBytes"`
}

type reportTotals struct {
	IngressBytes int64 `json:"ingressBytes"`
	EgressBytes  int64 `json:"egressBytes"`
	Requests     int64 `json:"requests"`
	Logins       int64 `json:"logins"`
	LoginFailed  int64 `json:"loginFailed"`
}

// reportVO 是报表页的数据。From、To 是服务器本地日历天，两头都含。
type reportVO struct {
	From    string              `json:"from"`
	To      string              `json:"to"`
	Step    string              `json:"step"`   // hour 或 day
	Series  []reportPoint       `json:"series"` // From 到 To 每一格都有，没有流量的格子是 0
	Totals  reportTotals        `json:"totals"`
	Peak    *reportPoint        `json:"peak"`    // 请求最多的一格；这段时间没有请求时为 null
	Buckets []reportBucket      `json:"buckets"` // 按请求数从多到少
	Ops     []reportOp          `json:"ops"`     // 按请求数从多到少
	Logins  []store.LoginCount  `json:"logins"`  // 有登录的日子
	Actions []store.ActionCount `json:"actions"` // 管理口的操作，按次数从多到少
}

// reports 给报表页一段时间的数据：?from=YYYY-MM-DD&to=YYYY-MM-DD，不给就是今天。
// 超级管理员看全站；普通用户只看得到自己有权限的存储桶，登录和管理操作只数自己的。
// 按存储桶、按操作的明细是每个请求记一笔得来的；趋势和合计超级管理员取自按小时的总量。
func (s *Server) reports(c *gin.Context) {
	ctx := c.Request.Context()
	now := s.now()
	loc := now.Location()
	to := c.Query("to")
	if to == "" {
		to = now.Format(reportDayLayout)
	}
	from := c.Query("from")
	if from == "" {
		from = to
	}
	dayStart, err := time.ParseInLocation(reportDayLayout, from, loc)
	if err != nil {
		httpx.Fail(c, httpx.Invalid("开始日期不对：请写成 YYYY-MM-DD"))
		return
	}
	dayEnd, err := time.ParseInLocation(reportDayLayout, to, loc)
	until := dayEnd.AddDate(0, 0, 1)
	if err != nil || until.Sub(dayStart) <= 0 || until.Sub(dayStart) > reportMaxDays*24*time.Hour {
		httpx.Fail(c, httpx.Invalid("时间范围不对：结束日期写成 YYYY-MM-DD，开始不能晚于结束，一次最多看 366 天"))
		return
	}

	me := currentAdmin(c)
	var who int64
	var grants []store.Grant
	visible := map[string]bool{}
	if !me.IsSuperAdmin() {
		who = me.ID
		if grants, err = s.effectiveGrants(ctx, me); err != nil {
			s.fail(c, err)
			return
		}
		buckets, err := s.e.Meta.ListBuckets(ctx)
		if err != nil {
			s.fail(c, err)
			return
		}
		for _, b := range buckets {
			if canSeeBucket(me, grants, b.Name) {
				visible[b.Name] = true
			}
		}
	}
	// 普通用户只算自己看得到的桶；不针对任何桶的请求（列桶）分不出是谁发的，也不给
	see := func(bucket string) bool { return me.IsSuperAdmin() || visible[bucket] }

	step, slot := "day", 24*time.Hour
	if until.Sub(dayStart) <= reportHourLimit {
		step, slot = "hour", time.Hour
	}
	series := make([]reportPoint, int(until.Sub(dayStart)/slot))
	for i := range series {
		t := dayStart.Add(time.Duration(i) * slot)
		series[i] = reportPoint{Time: t, Label: t.Format(reportShortLayout)}
		if step == "hour" {
			series[i].Label = t.Format("01-02 15:00")
		}
	}
	// 一条按小时的记录落在趋势的第几格；不在这段时间里的是 -1
	slotOf := func(hour string) int {
		t, err := time.ParseInLocation(trafficHourLayout, hour, time.UTC)
		if err != nil {
			return -1
		}
		t = t.In(loc)
		if t.Before(dayStart) || !t.Before(until) {
			return -1
		}
		return int(t.Sub(dayStart) / slot)
	}

	details, err := s.e.Meta.QueryTrafficDetail(ctx, dayStart.UTC())
	if err != nil {
		s.fail(c, err)
		return
	}
	if me.IsSuperAdmin() {
		rows, err := s.e.Meta.QueryTraffic(ctx, dayStart.UTC())
		if err != nil {
			s.fail(c, err)
			return
		}
		for _, r := range rows {
			if i := slotOf(r.Hour); i >= 0 && i < len(series) {
				series[i].IngressBytes += r.IngressBytes
				series[i].EgressBytes += r.EgressBytes
				series[i].Requests += r.Requests
			}
		}
	}
	byBucket, byOp := map[string]*reportBucket{}, map[string]*reportOp{}
	for i := range details {
		d := &details[i]
		if !see(d.Bucket) {
			continue
		}
		if j := slotOf(d.Hour); j >= 0 && j < len(series) {
			if !me.IsSuperAdmin() {
				series[j].IngressBytes += d.IngressBytes
				series[j].EgressBytes += d.EgressBytes
				series[j].Requests += d.Requests
			}
			b := byBucket[d.Bucket]
			if b == nil {
				b = &reportBucket{Name: d.Bucket}
				byBucket[d.Bucket] = b
			}
			b.Requests += d.Requests
			b.IngressBytes += d.IngressBytes
			b.EgressBytes += d.EgressBytes
			o := byOp[d.Op]
			if o == nil {
				o = &reportOp{Op: d.Op}
				byOp[d.Op] = o
			}
			o.Requests += d.Requests
			o.IngressBytes += d.IngressBytes
			o.EgressBytes += d.EgressBytes
		}
	}

	buckets, err := s.e.Meta.ListBuckets(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	usage, err := s.e.Meta.BucketUsage(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	rows := make([]reportBucket, 0, len(byBucket))
	for _, b := range buckets {
		if !me.IsSuperAdmin() && !visible[b.Name] {
			continue
		}
		u, partial := usage[b.Name], false
		if !me.IsSuperAdmin() {
			if u, partial, err = s.visibleUsage(ctx, me, grants, b.Name, u); err != nil {
				s.fail(c, err)
				return
			}
		}
		r := byBucket[b.Name]
		if r == nil {
			r = &reportBucket{Name: b.Name}
		}
		r.Objects, r.Size, r.Partial = u.Objects, u.Size, partial
		rows = append(rows, *r)
		delete(byBucket, b.Name)
	}
	// 这段时间里有过流量、现在已经删掉的桶也列出来
	for _, r := range byBucket {
		rows = append(rows, *r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Requests != rows[j].Requests {
			return rows[i].Requests > rows[j].Requests
		}
		return rows[i].Name < rows[j].Name
	})
	ops := make([]reportOp, 0, len(byOp))
	for _, o := range byOp {
		ops = append(ops, *o)
	}
	sort.Slice(ops, func(i, j int) bool {
		if ops[i].Requests != ops[j].Requests {
			return ops[i].Requests > ops[j].Requests
		}
		return ops[i].Op < ops[j].Op
	})

	var peak *reportPoint
	for i := range series {
		if series[i].Requests > 0 && (peak == nil || series[i].Requests > peak.Requests) {
			peak = &series[i]
		}
	}
	vo := reportVO{
		From: dayStart.Format(reportDayLayout), To: dayEnd.Format(reportDayLayout), Step: step,
		Series: series, Peak: peak, Buckets: rows, Ops: ops,
		Logins: []store.LoginCount{}, Actions: []store.ActionCount{},
	}
	for _, p := range series {
		vo.Totals.IngressBytes += p.IngressBytes
		vo.Totals.EgressBytes += p.EgressBytes
		vo.Totals.Requests += p.Requests
	}
	_, offset := now.Zone()
	if vo.Logins, err = s.e.Meta.CountLogins(ctx, who, dayStart, until, offset); err != nil {
		s.fail(c, err)
		return
	}
	for _, d := range vo.Logins {
		vo.Totals.Logins += d.Total
		vo.Totals.LoginFailed += d.Failed
	}
	if vo.Actions, err = s.e.Meta.CountActions(ctx, who, dayStart, until); err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, vo)
}
