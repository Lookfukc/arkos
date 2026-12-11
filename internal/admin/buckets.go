package admin

import (
	"context"
	"fmt"

	"github.com/gin-gonic/gin"

	"arkos/internal/httpx"
	"arkos/internal/store"
)

// bucketVO 是桶加上它的用量。
type bucketVO struct {
	store.Bucket
	Objects int64 `json:"objects"`
	Size    int64 `json:"size"`
}

type createBucketIn struct {
	Name string `json:"name"`
}

type updateBucketIn struct {
	PublicRead *bool `json:"publicRead"`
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
		rows = append(rows, bucketVO{Bucket: b, Objects: u.Objects, Size: u.Size})
	}
	return rows, nil
}

func (s *Server) listBuckets(c *gin.Context) {
	rows, err := s.bucketVOs(c.Request.Context())
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, rows)
}

func (s *Server) createBucket(c *gin.Context) {
	var in createBucketIn
	if !bindJSON(c, &in) {
		return
	}
	b, err := s.e.CreateBucket(c.Request.Context(), in.Name)
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, "创建桶", b.Name, "")
	httpx.OK(c, bucketVO{Bucket: b})
}

func (s *Server) bucketDetail(c *gin.Context) {
	ctx := c.Request.Context()
	name := bucketName(c)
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
	u := usage[name]
	httpx.OK(c, bucketVO{Bucket: b, Objects: u.Objects, Size: u.Size})
}

// updateBucket 改桶的「公开读」开关。开了以后任何人不用签名就能读这个桶里的对象，
// 所以每次改动都记进操作记录。
func (s *Server) updateBucket(c *gin.Context) {
	var in updateBucketIn
	if !bindJSON(c, &in) {
		return
	}
	if in.PublicRead == nil {
		httpx.Fail(c, httpx.Invalid("请给出 publicRead"))
		return
	}
	ctx := c.Request.Context()
	name := bucketName(c)
	if _, err := s.e.Meta.GetBucket(ctx, name); err != nil {
		s.fail(c, err)
		return
	}
	if err := s.e.Meta.SetBucketPublic(ctx, name, *in.PublicRead); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, "修改桶", name, fmt.Sprintf("公开读：%t", *in.PublicRead))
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
		err = s.e.DeleteBucket(c.Request.Context(), name)
	}
	if err != nil {
		s.fail(c, err)
		return
	}
	detail := "只删空桶"
	if force {
		detail = "强制删除，连同桶内全部对象"
	}
	s.audit(c, "删除桶", name, detail)
	httpx.OK(c, nil)
}
