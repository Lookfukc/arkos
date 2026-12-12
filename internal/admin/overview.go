package admin

import (
	"time"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
	"gitee.com/xie-fanlei/arkos/internal/store"
)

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
	S3Endpoint string `json:"s3Endpoint"`
}

// overview 给概览页：桶和对象的数量、占用的空间、数据目录所在磁盘的容量。
// 超级管理员看到全站数字；普通用户只统计自己有权限的桶和自己的密钥，人数一栏不展示。
func (s *Server) overview(c *gin.Context) {
	ctx := c.Request.Context()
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
	keys, err := s.e.Meta.ListKeys(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	me := currentAdmin(c)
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
		buckets = filterBuckets(buckets, vis)
		usage = filterUsage(usage, vis)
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
	httpx.OK(c, overviewVO{
		Version: s.version, Region: s.cfg.Region,
		BucketCount: len(buckets), ObjectCount: objects, UsedBytes: used,
		CapacityBytes: total, FreeBytes: free,
		AccessKeys: len(keys), Users: userCount, Groups: groupCount,
		StartedAt: s.startedAt.UTC().Format(time.RFC3339), Uptime: int64(now.Sub(s.startedAt).Seconds()),
		S3Endpoint: s.cfg.PublicURL,
	})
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
