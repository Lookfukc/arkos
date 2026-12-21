package admin

import (
	"context"
	"slices"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
	"gitee.com/xie-fanlei/arkos/internal/store"
)

// 用户组的「界面限制」：勾了哪一项，组内成员在控制台里就没有对应的按钮，管理接口也一并拒绝。
// 授权决定「能不能」，这里决定「给不给」：成员名下这些桶和路径的授权不变，只是控制台不让他用这几样操作。
// 它只管控制台；这个人名下的密钥走 S3 接口不受影响，要彻底不让他删，就别给他读写授权。
const (
	RestrictUpload     = "upload"      // 上传文件、上传文件夹、拖拽上传
	RestrictMkdir      = "mkdir"       // 新建文件夹
	RestrictDelete     = "delete"      // 删除文件、文件夹
	RestrictShare      = "share"       // 公开直链、浏览链接、下载链接
	RestrictUploadLink = "upload_link" // 上传链接
	RestrictCopy       = "copy"        // 复制、移动
)

// restrictionOrder 是全部限制项，也是返回给前端时的固定顺序。
var restrictionOrder = []string{RestrictUpload, RestrictMkdir, RestrictDelete, RestrictShare, RestrictUploadLink, RestrictCopy}

// restrictionMessages 是被拒时回给前端的话，一项一句完整的中文（英文登记在 httpx 的表里）。
var restrictionMessages = map[string]string{
	RestrictUpload:     "你所在的用户组不允许上传文件",
	RestrictMkdir:      "你所在的用户组不允许新建文件夹",
	RestrictDelete:     "你所在的用户组不允许删除文件",
	RestrictShare:      "你所在的用户组不允许生成分享链接",
	RestrictUploadLink: "你所在的用户组不允许生成上传链接",
	RestrictCopy:       "你所在的用户组不允许复制或移动文件",
}

// normalizeRestrictions 校验用户组的界面限制：去掉重复、按固定顺序排好；有不认识的代码就整份拒掉。
func normalizeRestrictions(in []string) ([]string, error) {
	seen := make(map[string]bool, len(in))
	for _, r := range in {
		if _, ok := restrictionMessages[r]; !ok {
			return nil, httpx.Invalidf("不认识的限制项：%s", r)
		}
		seen[r] = true
	}
	out := make([]string, 0, len(seen))
	for _, r := range restrictionOrder {
		if seen[r] {
			out = append(out, r)
		}
	}
	return out, nil
}

// effectiveRestrictions 返回用户在控制台里被用户组关掉的操作：所属各用户组的限制取并集。
// 一个人在好几个组里时，只要有一个组关了这项操作，它就是关的——管理员把人放进受限的组，就是不想让他用。
// 超级管理员不能进用户组，也不受限制。
func (s *Server) effectiveRestrictions(ctx context.Context, a store.Admin) ([]string, error) {
	_, rs, err := s.memberAccess(ctx, a)
	return rs, err
}

// checkNotRestricted 校验这项操作有没有被用户组关掉；关掉了就回 403 并返回 false。超级管理员不受限制。
func (s *Server) checkNotRestricted(c *gin.Context, op string) bool {
	a := currentAdmin(c)
	if a.IsSuperAdmin() {
		return true
	}
	rs, err := s.effectiveRestrictions(c.Request.Context(), a)
	if err != nil {
		s.fail(c, err)
		return false
	}
	if slices.Contains(rs, op) {
		httpx.Fail(c, httpx.Forbidden(restrictionMessages[op]))
		return false
	}
	return true
}
