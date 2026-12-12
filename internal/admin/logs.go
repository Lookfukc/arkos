package admin

import (
	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
)

// loginLogs 分页列出登录记录（新的在前）。普通用户只看得到自己的记录。
func (s *Server) loginLogs(c *gin.Context) {
	page, size := httpx.PageParams(c)
	who := int64(0)
	if a := currentAdmin(c); !a.IsSuperAdmin() {
		who = a.ID
	}
	p, err := s.e.Meta.ListLoginLogs(c.Request.Context(), who, page, size)
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(p.Total, size, nonNil(p.Rows)))
}

// opLogs 分页列出操作记录（新的在前）。普通用户只看得到自己的记录。
func (s *Server) opLogs(c *gin.Context) {
	page, size := httpx.PageParams(c)
	who := int64(0)
	if a := currentAdmin(c); !a.IsSuperAdmin() {
		who = a.ID
	}
	p, err := s.e.Meta.ListOpLogsByAdmin(c.Request.Context(), who, page, size)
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
