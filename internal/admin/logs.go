package admin

import (
	"github.com/gin-gonic/gin"

	"arkos/internal/httpx"
)

// loginLogs 分页列出登录记录（新的在前）。
func (s *Server) loginLogs(c *gin.Context) {
	page, size := httpx.PageParams(c)
	p, err := s.e.Meta.ListLoginLogs(c.Request.Context(), 0, page, size)
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(p.Total, size, nonNil(p.Rows)))
}

// opLogs 分页列出操作记录（新的在前）。
func (s *Server) opLogs(c *gin.Context) {
	page, size := httpx.PageParams(c)
	p, err := s.e.Meta.ListOpLogs(c.Request.Context(), page, size)
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(p.Total, size, nonNil(p.Rows)))
}

// nonNil 让空的列表序列化成 [] 而不是 null，前端拿到的形状始终一致。
func nonNil[T any](rows []T) []T {
	if rows == nil {
		return []T{}
	}
	return rows
}
