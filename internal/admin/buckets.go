package admin

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
	"gitee.com/xie-fanlei/arkos/internal/store"
)

// bucketVO 是桶加上它的用量。Partial 为 true 表示 objects、size 只统计了当前登录用户有权查看的那部分：
// 他只有桶里某几条路径的权限，整个桶的数字不给他。
type bucketVO struct {
	store.Bucket
	Objects int64 `json:"objects"`
	Size    int64 `json:"size"`
	Partial bool  `json:"partial"`
}

type createBucketIn struct {
	Name       string `json:"name"`
	PublicRead bool   `json:"publicRead"`
	QuotaBytes int64  `json:"quotaBytes"` // 0 表示不限制
}

type updateBucketIn struct {
	PublicRead *bool  `json:"publicRead"`
	QuotaBytes *int64 `json:"quotaBytes"` // 0 表示不限制
}

func bucketName(c *gin.Context) string { return c.Param("name") }

// bucketVOs 列出全部桶并带上各自的对象数和占用量。
func (s *Server) bucketVOs(ctx context.Context) ([]bucketVO, error) {
	bs, err := s.e.Meta.ListBuckets(ctx)
	if err != nil {
		return nil, err
	}
	usage, err := s.e.Meta.BucketUsage(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]bucketVO, 0, len(bs))
	for _, b := range bs {
		u := usage[b.Name]
		// 配额记在对象分区上，根分区里的桶记录不带它。
		b.QuotaBytes = u.QuotaBytes
		rows = append(rows, bucketVO{Bucket: b, Objects: u.Objects, Size: u.Size})
	}
	return rows, nil
}

// visibleUsage 返回 a 在 bucket 里看得到的那部分的对象数和大小，以及它是不是整个桶的数字。
// 能读到整个桶的人拿全桶的数字；只有某几条路径的权限时只统计这几条路径下的对象——
// 不然只看得到一个目录的人，从「桶内 N 个文件、占了多大」里就知道整桶有多少东西。
func (s *Server) visibleUsage(ctx context.Context, a store.Admin, grants []store.Grant, bucket string, whole store.Usage) (store.Usage, bool, error) {
	if a.IsSuperAdmin() || readsWholeBucket(grants, bucket) {
		return whole, false, nil
	}
	u, err := s.e.Meta.PrefixUsage(ctx, bucket, readablePrefixes(grants, bucket))
	return u, true, err
}

func (s *Server) listBuckets(c *gin.Context) {
	ctx := c.Request.Context()
	rows, err := s.bucketVOs(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	a := currentAdmin(c)
	if a.IsSuperAdmin() {
		httpx.OK(c, rows)
		return
	}
	grants, err := s.effectiveGrants(ctx, a)
	if err != nil {
		s.fail(c, err)
		return
	}
	filtered := make([]bucketVO, 0, len(rows))
	for _, r := range rows {
		if !canSeeBucket(a, grants, r.Name) {
			continue
		}
		u, partial, err := s.visibleUsage(ctx, a, grants, r.Name, store.Usage{Objects: r.Objects, Size: r.Size})
		if err != nil {
			s.fail(c, err)
			return
		}
		r.Objects, r.Size, r.Partial = u.Objects, u.Size, partial
		filtered = append(filtered, r)
	}
	httpx.OK(c, filtered)
}

func (s *Server) createBucket(c *gin.Context) {
	var in createBucketIn
	if !bindJSON(c, &in) {
		return
	}
	if in.QuotaBytes < 0 {
		httpx.Fail(c, httpx.Invalid("容量配额不能为负数"))
		return
	}
	ctx := c.Request.Context()
	if err := s.e.Meta.InsertBucket(ctx, store.Bucket{Name: in.Name, CreatedAt: time.Now().UTC()}); err != nil {
		s.fail(c, err)
		return
	}
	b, err := s.e.Meta.GetBucket(ctx, in.Name)
	if err != nil {
		s.fail(c, err)
		return
	}
	if in.PublicRead {
		if err := s.e.Meta.SetBucketPublic(ctx, b.Name, true); err != nil {
			s.fail(c, err)
			return
		}
		b.PublicRead = true
	}
	if in.QuotaBytes > 0 {
		if err := s.e.Meta.SetBucketQuota(ctx, b.Name, in.QuotaBytes); err != nil {
			s.fail(c, err)
			return
		}
		b.QuotaBytes = in.QuotaBytes
	}
	s.audit(c, actBucketCreate, b.Name, nil)
	httpx.OK(c, bucketVO{Bucket: b})
}

func (s *Server) bucketDetail(c *gin.Context) {
	ctx := c.Request.Context()
	name := bucketName(c)
	if !s.checkBucketAccess(c, name, "", "readonly") {
		return
	}
	b, err := s.e.Meta.GetBucket(ctx, name)
	if err != nil {
		s.fail(c, err)
		return
	}
	usage, err := s.e.Meta.BucketUsage(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	a := currentAdmin(c)
	grants, err := s.effectiveGrants(ctx, a)
	if err != nil {
		s.fail(c, err)
		return
	}
	// 只看得到桶里一部分路径的人，拿到的是那一部分的用量，不是整个桶的。
	u, partial, err := s.visibleUsage(ctx, a, grants, name, usage[name].Usage)
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, bucketVO{Bucket: b, Objects: u.Objects, Size: u.Size, Partial: partial})
}

// updateBucket 改桶的「公开读」开关或「容量配额」。
func (s *Server) updateBucket(c *gin.Context) {
	var in updateBucketIn
	if !bindJSON(c, &in) {
		return
	}
	if in.PublicRead == nil && in.QuotaBytes == nil {
		httpx.Fail(c, httpx.Invalid("请给出 publicRead 或 quotaBytes"))
		return
	}
	if in.QuotaBytes != nil && *in.QuotaBytes < 0 {
		httpx.Fail(c, httpx.Invalid("容量配额不能为负数"))
		return
	}
	ctx := c.Request.Context()
	name := bucketName(c)
	if _, err := s.e.Meta.GetBucket(ctx, name); err != nil {
		s.fail(c, err)
		return
	}
	var changes []auditChange
	if in.PublicRead != nil {
		if err := s.e.Meta.SetBucketPublic(ctx, name, *in.PublicRead); err != nil {
			s.fail(c, err)
			return
		}
		changes = append(changes, auditChange{K: "publicRead", V: *in.PublicRead})
	}
	if in.QuotaBytes != nil {
		if err := s.e.Meta.SetBucketQuota(ctx, name, *in.QuotaBytes); err != nil {
			s.fail(c, err)
			return
		}
		changes = append(changes, auditChange{K: "quotaBytes", V: *in.QuotaBytes})
	}
	s.audit(c, actBucketUpdate, name, gin.H{"changes": changes})
	b, err := s.e.Meta.GetBucket(ctx, name)
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, bucketVO{Bucket: b})
}

// deleteBucket 删桶。默认只删空桶；带 ?force=true 时连桶里的对象一起删。
func (s *Server) deleteBucket(c *gin.Context) {
	force := c.Query("force") == "true" || c.Query("force") == "1"
	name := bucketName(c)
	var err error
	if force {
		err = s.e.DeleteBucketForce(c.Request.Context(), name)
	} else {
		err = s.e.Meta.DeleteBucket(c.Request.Context(), name)
	}
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actBucketDelete, name, gin.H{"force": force})
	httpx.OK(c, nil)
}
