package admin

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"

	"arkos/internal/httpx"
	"arkos/internal/store"
)

// userNameRule 是管理员用户名的规则，写出来是给报错信息用的。
const userNameRule = "3–32 位字母、数字、下划线、点或短横线，以字母或数字开头"

var userNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{2,31}$`)

// validUserName 判断用户名是否合规。用户名一律按小写处理，所以正则里只有小写字母。
func validUserName(s string) bool { return userNameRe.MatchString(s) }

type adminIn struct {
	UserName string `json:"userName"`
	Password string `json:"password"`
	NickName string `json:"nickName"`
	RealName string `json:"realName"`
}

type adminUpdateIn struct {
	NickName *string `json:"nickName"`
	RealName *string `json:"realName"`
	Status   *int    `json:"status"` // 1 启用，0 停用
}

type passwordIn struct {
	Password string `json:"password"`
}

// hashPassword 算密码的哈希；同一时刻最多 bcryptConcurrency 个，多出来的排队。
func (s *Server) hashPassword(password string) (string, error) {
	s.bcryptSem <- struct{}{}
	defer func() { <-s.bcryptSem }()
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	return string(b), err
}

// adminID 取路径里的 :id，取不到就替调用方把 400 回掉。
func adminID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id < 1 {
		httpx.Fail(c, httpx.Invalid("管理员编号不合法"))
		return 0, false
	}
	return id, true
}

// enabledAdminsExcept 数出除某个管理员以外还有几个启用的管理员。
func (s *Server) enabledAdminsExcept(ctx context.Context, id int64) (int, error) {
	all, err := s.e.Meta.ListAdmins(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, a := range all {
		if a.ID != id && a.Status == 1 {
			n++
		}
	}
	return n, nil
}

func checkNick(nick string) error {
	if utf8.RuneCountInString(nick) > maxKeyName {
		return httpx.Invalid("昵称不超过 64 个字符")
	}
	return nil
}

func (s *Server) listAdmins(c *gin.Context) {
	rows, err := s.e.Meta.ListAdmins(c.Request.Context())
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, nonNil(rows))
}

// createAdmin 新建一个管理员。初始密码由创建者定，新管理员首次登录后必须改掉。
func (s *Server) createAdmin(c *gin.Context) {
	var in adminIn
	if !bindJSON(c, &in) {
		return
	}
	in.UserName = strings.ToLower(strings.TrimSpace(in.UserName))
	if !validUserName(in.UserName) {
		httpx.Fail(c, httpx.Invalid("用户名不合法："+userNameRule))
		return
	}
	if err := checkPassword(in.Password); err != nil {
		httpx.Fail(c, httpx.Invalid(err.Error()))
		return
	}
	if in.NickName == "" {
		in.NickName = in.UserName
	}
	if err := checkNick(in.NickName); err != nil {
		s.fail(c, err)
		return
	}
	hash, err := s.hashPassword(in.Password)
	if err != nil {
		s.fail(c, err)
		return
	}
	a := &store.Admin{
		UserName: in.UserName, PasswordHash: hash, NickName: in.NickName, RealName: strings.TrimSpace(in.RealName),
		Status: 1, MustChangePwd: true, CreatedAt: s.now(),
	}
	if err := s.e.Meta.InsertAdmin(c.Request.Context(), a); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, "新建管理员", a.UserName, "")
	httpx.OK(c, *a)
}

func (s *Server) updateAdmin(c *gin.Context) {
	var in adminUpdateIn
	if !bindJSON(c, &in) {
		return
	}
	id, ok := adminID(c)
	if !ok {
		return
	}
	if in.Status != nil && *in.Status != 0 && *in.Status != 1 {
		httpx.Fail(c, httpx.Invalid("status 只能是 0 或 1"))
		return
	}
	if in.NickName != nil {
		if err := checkNick(*in.NickName); err != nil {
			s.fail(c, err)
			return
		}
	}
	ctx := c.Request.Context()
	target, err := s.e.Meta.GetAdmin(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	detail := ""
	if in.Status != nil && *in.Status != target.Status {
		if *in.Status == 0 {
			if target.ID == currentAdmin(c).ID {
				httpx.Fail(c, httpx.Invalid("不能停用自己"))
				return
			}
			if n, err := s.enabledAdminsExcept(ctx, id); err != nil {
				s.fail(c, err)
				return
			} else if n == 0 {
				httpx.Fail(c, httpx.Invalid("至少要留一个启用的管理员"))
				return
			}
		}
		// 停用的同时，这个账号已登录的会话会被清掉。
		if err := s.e.Meta.UpdateAdminStatus(ctx, id, *in.Status); err != nil {
			s.fail(c, err)
			return
		}
		if *in.Status == 0 {
			detail = "停用"
		} else {
			detail = "启用"
		}
	}
	if in.NickName != nil || in.RealName != nil {
		nick, real := target.NickName, target.RealName
		if in.NickName != nil {
			nick = *in.NickName
		}
		if in.RealName != nil {
			real = strings.TrimSpace(*in.RealName)
		}
		if err := s.e.Meta.UpdateAdminProfile(ctx, id, nick, real, target.Avatar); err != nil {
			s.fail(c, err)
			return
		}
	}
	a, err := s.e.Meta.GetAdmin(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	if detail != "" {
		s.audit(c, "修改管理员", a.UserName, detail)
	}
	httpx.OK(c, a)
}

// resetAdminPassword 给别的管理员重设密码。新密码生效后，对方已登录的会话全部下线，并且下次登录必须改密码。
func (s *Server) resetAdminPassword(c *gin.Context) {
	var in passwordIn
	if !bindJSON(c, &in) {
		return
	}
	id, ok := adminID(c)
	if !ok {
		return
	}
	if err := checkPassword(in.Password); err != nil {
		httpx.Fail(c, httpx.Invalid(err.Error()))
		return
	}
	ctx := c.Request.Context()
	target, err := s.e.Meta.GetAdmin(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	hash, err := s.hashPassword(in.Password)
	if err != nil {
		s.fail(c, err)
		return
	}
	if err := s.e.Meta.UpdateAdminPassword(ctx, id, hash, true); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, "重置管理员密码", target.UserName, "")
	httpx.OK(c, nil)
}

func (s *Server) deleteAdmin(c *gin.Context) {
	id, ok := adminID(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	target, err := s.e.Meta.GetAdmin(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	if target.ID == currentAdmin(c).ID {
		httpx.Fail(c, httpx.Invalid("不能删除自己"))
		return
	}
	if target.Status == 1 {
		if n, err := s.enabledAdminsExcept(ctx, id); err != nil {
			s.fail(c, err)
			return
		} else if n == 0 {
			httpx.Fail(c, httpx.Invalid("至少要留一个启用的管理员"))
			return
		}
	}
	if err := s.e.Meta.DeleteAdmin(ctx, id); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, "删除管理员", target.UserName, "")
	httpx.OK(c, nil)
}
