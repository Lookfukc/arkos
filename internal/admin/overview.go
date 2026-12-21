package admin

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
	"gitee.com/xie-fanlei/arkos/internal/store"
)

// trafficPoint 是概览页流量趋势图的单个时间点。
type trafficPoint struct {
	Label        string `json:"label"`
	IngressBytes int64  `json:"ingressBytes"`
	EgressBytes  int64  `json:"egressBytes"`
	Requests     int64  `json:"requests"`
}

// bucketDistItem 是存储桶容量分布项。Partial 为 true 表示只统计了当前用户有权查看的那部分。
type bucketDistItem struct {
	Name    string `json:"name"`
	Objects int64  `json:"objects"`
	Size    int64  `json:"size"`
	Partial bool   `json:"partial"`
}

// overviewVO 是概览页的数据。
type overviewVO struct {
	Version       string `json:"version"`
	Region        string `json:"region"`
	BucketCount   int    `json:"bucketCount"`
	ObjectCount   int64  `json:"objectCount"`
	UsedBytes     int64  `json:"usedBytes"`
	CapacityBytes int64  `json:"capacityBytes"`
	FreeBytes     int64  `json:"freeBytes"`
	AccessKeys    int    `json:"accessKeys"`
	// Users、Groups 是全站的用户数和用户组数；普通用户不展示这两栏，恒为 0
	Users     int    `json:"users"`
	Groups    int    `json:"groups"`
	StartedAt string `json:"startedAt"`
	Uptime    int64  `json:"uptime"`
	// S3Endpoint 是数据口的对外地址（ARKOS_PUBLIC_URL）；没配时为空，页面上提示按实际部署填。
	S3Endpoint    string           `json:"s3Endpoint"`
	TodayIngress  int64            `json:"todayIngress"`
	TodayEgress   int64            `json:"todayEgress"`
	TodayRequests int64            `json:"todayRequests"`
	TrafficSeries []trafficPoint   `json:"trafficSeries"`
	BucketDist    []bucketDistItem `json:"bucketDist"`
}

// overview 给概览页：桶和对象的数量、占用的空间、数据目录所在磁盘的容量。
// 超级管理员看到全站数字；普通用户只统计自己有权限的桶和自己的密钥，人数一栏不展示。
// 普通用户只有桶里某几条路径的权限时，这个桶只统计那几条路径下的对象。
func (s *Server) overview(c *gin.Context) {
	ctx := c.Request.Context()
	buckets, err := s.e.Meta.ListBuckets(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	stats, err := s.e.Meta.BucketUsage(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	// 概览页只用得到用量；配额留在「存储桶」页。
	usage := make(map[string]store.Usage, len(stats))
	for name, st := range stats {
		usage[name] = st.Usage
	}
	keys, err := s.e.Meta.ListKeys(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	me := currentAdmin(c)
	var partial map[string]bool
	// allowed 是普通用户看得到的桶；超级管理员为 nil，看全站
	var allowed map[string]bool
	if !me.IsSuperAdmin() {
		grants, err := s.effectiveGrants(ctx, me)
		if err != nil {
			s.fail(c, err)
			return
		}
		vis := make([]string, 0, len(buckets))
		for _, b := range buckets {
			if canSeeBucket(me, grants, b.Name) {
				vis = append(vis, b.Name)
			}
		}
		allowed = make(map[string]bool, len(vis))
		for _, n := range vis {
			allowed[n] = true
		}
		buckets = filterBuckets(buckets, vis)
		usage = filterUsage(usage, vis)
		// 只看得到桶里一部分路径的，用量只算看得到的那部分
		scoped := make(map[string]store.Usage, len(usage))
		partial = make(map[string]bool, len(usage))
		for name, u := range usage {
			su, p, err := s.visibleUsage(ctx, me, grants, name, u)
			if err != nil {
				s.fail(c, err)
				return
			}
			scoped[name], partial[name] = su, p
		}
		usage = scoped
		own := keys[:0:0]
		for _, k := range keys {
			if k.OwnerID == me.ID {
				own = append(own, k)
			}
		}
		keys = own
	}
	userCount, groupCount := 0, 0
	if me.IsSuperAdmin() {
		admins, err := s.e.Meta.ListAdmins(ctx)
		if err != nil {
			s.fail(c, err)
			return
		}
		groups, err := s.e.Meta.ListGroups(ctx)
		if err != nil {
			s.fail(c, err)
			return
		}
		userCount, groupCount = len(admins), len(groups)
	}
	var objects, used int64
	for _, u := range usage {
		objects += u.Objects
		used += u.Size
	}
	total, free, err := diskUsage(s.e.Dir())
	if err != nil {
		// 取不到磁盘容量不该让整个概览页打不开，记一笔然后按未知处理。
		s.log.Warn("取磁盘容量失败", "dir", s.e.Dir(), "err", err)
	}
	if !me.IsSuperAdmin() {
		// 整块磁盘的容量是全站的数字，普通用户只看到自己那部分用了多少
		total, free = 0, 0
	}
	now := s.now()
	rangeParam := c.DefaultQuery("range", "24h")
	todayIn, todayOut, todayReq, series := s.buildTraffic(ctx, now, rangeParam, allowed)
	dist := make([]bucketDistItem, 0, len(buckets))
	for _, b := range buckets {
		u := usage[b.Name]
		dist = append(dist, bucketDistItem{
			Name:    b.Name,
			Objects: u.Objects,
			Size:    u.Size,
			Partial: partial[b.Name],
		})
	}
	httpx.OK(c, overviewVO{
		Version: s.version, Region: s.cfg.Region,
		BucketCount: len(buckets), ObjectCount: objects, UsedBytes: used,
		CapacityBytes: total, FreeBytes: free,
		AccessKeys: len(keys), Users: userCount, Groups: groupCount,
		StartedAt: s.startedAt.UTC().Format(time.RFC3339), Uptime: int64(now.Sub(s.startedAt).Seconds()),
		S3Endpoint:    s.cfg.PublicURL,
		TodayIngress:  todayIn,
		TodayEgress:   todayOut,
		TodayRequests: todayReq,
		TrafficSeries: series,
		BucketDist:    dist,
	})
}

// buildTraffic 出概览页的流量趋势（最近 24 小时按小时，最近 7 天按天）和「今天」的合计；
// 「今天」按服务器本地的日历天算。allowed 不为 nil 时只算这些存储桶（普通用户），
// 这时的数据取自按桶分开的流量明细。
func (s *Server) buildTraffic(ctx context.Context, now time.Time, rangeParam string, allowed map[string]bool) (todayIn, todayOut, todayReq int64, series []trafficPoint) {
	days := 1
	if rangeParam == "7d" {
		days = 7
	}
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	since := now.UTC().Truncate(time.Hour).Add(-time.Duration(days*24) * time.Hour)
	byHour := make(map[string]store.TrafficBucket, 64)
	if allowed == nil {
		rows, err := s.e.Meta.QueryTraffic(ctx, since)
		if err != nil {
			s.log.Warn("查询流量统计失败", "err", err)
			return 0, 0, 0, []trafficPoint{}
		}
		for _, r := range rows {
			byHour[r.Hour] = r
		}
	} else {
		rows, err := s.e.Meta.QueryTrafficDetail(ctx, since)
		if err != nil {
			s.log.Warn("查询流量明细失败", "err", err)
			return 0, 0, 0, []trafficPoint{}
		}
		for _, d := range rows {
			// 不针对任何桶的请求分不出是谁发的，不算
			if !allowed[d.Bucket] {
				continue
			}
			h := byHour[d.Hour]
			h.Hour = d.Hour
			h.IngressBytes += d.IngressBytes
			h.EgressBytes += d.EgressBytes
			h.Requests += d.Requests
			byHour[d.Hour] = h
		}
	}
	for hour, h := range byHour {
		if t, err := time.ParseInLocation(trafficHourLayout, hour, time.UTC); err == nil && !t.In(loc).Before(today) {
			todayIn += h.IngressBytes
			todayOut += h.EgressBytes
			todayReq += h.Requests
		}
	}
	if days == 1 {
		start := now.Truncate(time.Hour).Add(-23 * time.Hour)
		series = make([]trafficPoint, 0, 24)
		for i := 0; i < 24; i++ {
			t := start.Add(time.Duration(i) * time.Hour)
			b := byHour[t.UTC().Format(trafficHourLayout)]
			series = append(series, trafficPoint{
				Label:        t.Format("15:00"),
				IngressBytes: b.IngressBytes,
				EgressBytes:  b.EgressBytes,
				Requests:     b.Requests,
			})
		}
		return todayIn, todayOut, todayReq, series
	}
	// 7 天按日汇总
	series = make([]trafficPoint, 0, 7)
	for i := 6; i >= 0; i-- {
		dayStart := today.AddDate(0, 0, -i)
		var inSum, outSum, reqSum int64
		for h := 0; h < 24; h++ {
			b := byHour[dayStart.Add(time.Duration(h)*time.Hour).UTC().Format(trafficHourLayout)]
			inSum += b.IngressBytes
			outSum += b.EgressBytes
			reqSum += b.Requests
		}
		series = append(series, trafficPoint{
			Label:        dayStart.Format("01-02"),
			IngressBytes: inSum,
			EgressBytes:  outSum,
			Requests:     reqSum,
		})
	}
	return todayIn, todayOut, todayReq, series
}

func filterBuckets(all []store.Bucket, names []string) []store.Bucket {
	keep := make(map[string]bool, len(names))
	for _, n := range names {
		keep[n] = true
	}
	out := make([]store.Bucket, 0, len(names))
	for _, b := range all {
		if keep[b.Name] {
			out = append(out, b)
		}
	}
	return out
}

func filterUsage(all map[string]store.Usage, names []string) map[string]store.Usage {
	out := make(map[string]store.Usage, len(names))
	for _, n := range names {
		if u, ok := all[n]; ok {
			out[n] = u
		}
	}
	return out
}
