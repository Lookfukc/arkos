package admin

import (
	"time"

	"github.com/gin-gonic/gin"

	"arkos/internal/httpx"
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
	Admins        int    `json:"admins"`
	StartedAt     string `json:"startedAt"`
	Uptime        int64  `json:"uptime"`
	// S3Endpoint 是数据口的对外地址（ARKOS_PUBLIC_URL）；没配时为空，页面上提示按实际部署填。
	S3Endpoint string `json:"s3Endpoint"`
}

// overview 给概览页：桶和对象的数量、占用的空间、数据目录所在磁盘的容量。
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
	admins, err := s.e.Meta.ListAdmins(ctx)
	if err != nil {
		s.fail(c, err)
		return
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
	now := s.now()
	httpx.OK(c, overviewVO{
		Version: s.version, Region: s.cfg.Region,
		BucketCount: len(buckets), ObjectCount: objects, UsedBytes: used,
		CapacityBytes: total, FreeBytes: free,
		AccessKeys: len(keys), Admins: len(admins),
		StartedAt: s.startedAt.UTC().Format(time.RFC3339), Uptime: int64(now.Sub(s.startedAt).Seconds()),
		S3Endpoint: s.cfg.PublicURL,
	})
}
