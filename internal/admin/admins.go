package admin

import (
	"context"
	"fmt"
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
	UserName string    `json:"userName"`
	Password string    `json:"password"`
	NickName string    `json:"nickName"`
	RealName string    `json:"realName"`
	Role     string    `json:"role"`   // super_admin | user，不填按 user
	Grants   []grantIn `json:"grants"` // 普通用户的直接授权
}

type adminUpdateIn struct {
	NickName *string    `json:"nickName"`
	RealName *string    `json:"realName"`
	Status   *int       `json:"status"` // 1 启用，0 停用
	Role     *string    `json:"role"`
	Grants   *[]grantIn `json:"grants"`
}

type passwordIn struct {
	Password string `json:"password"`
}

// cleanRole 归一并校验角色名；空值按普通用户处理。
func cleanRole(role string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "":
		return store.RoleUser, nil
	case store.RoleUser:
		return store.RoleUser, nil
	case store.RoleSuperAdmin:
		return store.RoleSuperAdmin, nil
	}
	return "", httpx.Invalid("角色只能是 super_admin 或 user")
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
		httpx.Fail(c, httpx.Invalid("用户编号不合法"))
		return 0, false
	}
	return id, true
}

// enabledSuperAdminsExcept 数出除某个账号以外还有几个启用的超级管理员。
func (s *Server) enabledSuperAdminsExcept(ctx context.Context, id int64) (int, error) {
	all, err := s.e.Meta.ListAdmins(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, a := range all {
		if a.ID != id && a.Status == 1 && a.IsSuperAdmin() {
			n++
		}
	}
	return n, nil
}

// reconcileOwnedKeys 把某个用户名下「授权已超出其当前有效权限」的启用中密钥停掉。
// 用于用户被降级或授权被收回之后，防止旧密钥继续按旧权限访问。
func (s *Server) reconcileOwnedKeys(ctx context.Context, a store.Admin) (int, error) {
	keys, err := s.e.Meta.ListKeys(ctx)
	if err != nil {
		return 0, err
	}
	eff, err := s.effectiveGrants(ctx, a)
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range keys {
		if keys[i].OwnerID != a.ID || !keys[i].Enabled || grantsSubsetOf(keys[i].Grants, eff) {
			continue
		}
		keys[i].Enabled = false
		if err := s.e.Meta.UpdateKey(ctx, &keys[i]); err != nil {
			return n, err
		}
		n++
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
	// 用户所属的组一并带出，前端展示「所属用户组」用。
	groups, err := s.e.Meta.ListGroups(c.Request.Context())
	if err != nil {
		s.fail(c, err)
		return
	}
	type userVO struct {
		store.Admin
		GroupNames []string `json:"groupNames"`
	}
	out := make([]userVO, 0, len(rows))
	for _, a := range rows {
		names := make([]string, 0)
		for _, g := range groups {
			for _, uid := range g.MemberIDs {
				if uid == a.ID {
					names = append(names, g.Name)
					break
				}
			}
		}
		out = append(out, userVO{Admin: a, GroupNames: names})
	}
	httpx.OK(c, nonNil(out))
}

// createAdmin 新建一个用户。初始密码由创建者定，新用户首次登录后必须改掉。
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
	role, err := cleanRole(in.Role)
	if err != nil {
		s.fail(c, err)
		return
	}
	// 超级管理员不需要授权；普通用户的授权最多到读写。
	var grants []store.Grant
	if role == store.RoleSuperAdmin {
		grants = []store.Grant{}
	} else if grants, err = normalizeMemberGrants(in.Grants); err != nil {
		s.fail(c, err)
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
		UserName: in.UserName, PasswordHash: hash, Role: role, Grants: grants, NickName: in.NickName,
		RealName: strings.TrimSpace(in.RealName), Status: 1, MustChangePwd: true, CreatedAt: s.now(),
	}
	if err := s.e.Meta.InsertAdmin(c.Request.Context(), a); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, "新建用户", a.UserName, roleLabel(role)+grantsDetail(grants))
	httpx.OK(c, *a)
}

func roleLabel(role string) string {
	if role == store.RoleSuperAdmin {
		return "超级管理员"
	}
	return "普通用户"
}

func grantsDetail(grants []store.Grant) string {
	if len(grants) == 0 {
		return ""
	}
	return "，授权 " + strings.Join(grantSummary(grants), "；")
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
	var role string
	if in.Role != nil {
		r, err := cleanRole(*in.Role)
		if err != nil {
			s.fail(c, err)
			return
		}
		role = r
	}
	ctx := c.Request.Context()
	target, err := s.e.Meta.GetAdmin(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	me := currentAdmin(c)
	var notes []string
	permChanged := false
	newRole, newGrants := target.Role, target.Grants
	if in.Role != nil && role != target.Role {
		if target.ID == me.ID {
			httpx.Fail(c, httpx.Invalid("不能修改自己的角色"))
			return
		}
		if target.IsSuperAdmin() {
			// 降级之前先确认还有别的启用中的超级管理员。
			if n, err := s.enabledSuperAdminsExcept(ctx, id); err != nil {
				s.fail(c, err)
				return
			} else if n == 0 {
				httpx.Fail(c, httpx.Invalid("至少要留一个启用的超级管理员"))
				return
			}
		}
		newRole, permChanged = role, true
		notes = append(notes, "角色："+roleLabel(role))
	}
	if in.Grants != nil {
		// 授权按改完之后的角色校验：超级管理员不需要授权，普通用户最多到读写。
		var grants []store.Grant
		if newRole == store.RoleSuperAdmin {
			grants = []store.Grant{}
		} else if grants, err = normalizeMemberGrants(*in.Grants); err != nil {
			s.fail(c, err)
			return
		}
		if !sameGrants(newGrants, grants) {
			newGrants, permChanged = grants, true
			notes = append(notes, "授权"+grantsDetail(grants))
		}
	}
	if permChanged {
		if err := s.e.Meta.UpdateAdminRoleGrants(ctx, id, newRole, newGrants); err != nil {
			s.fail(c, err)
			return
		}
		updated := target
		updated.Role, updated.Grants = newRole, newGrants
		n, err := s.reconcileOwnedKeys(ctx, updated)
		if err != nil {
			s.fail(c, err)
			return
		}
		if n > 0 {
			notes = append(notes, fmt.Sprintf("已停用其名下超出权限的 %d 个密钥", n))
		}
	}
	if in.Status != nil && *in.Status != target.Status {
		if *in.Status == 0 {
			if target.ID == me.ID {
				httpx.Fail(c, httpx.Invalid("不能停用自己"))
				return
			}
			if target.IsSuperAdmin() {
				if n, err := s.enabledSuperAdminsExcept(ctx, id); err != nil {
					s.fail(c, err)
					return
				} else if n == 0 {
					httpx.Fail(c, httpx.Invalid("至少要留一个启用的超级管理员"))
					return
				}
			}
		}
		// 停用的同时，这个账号已登录的会话会被清掉；停用还要连带停掉其名下正在使用的密钥。
		if err := s.e.Meta.UpdateAdminStatus(ctx, id, *in.Status); err != nil {
			s.fail(c, err)
			return
		}
		if *in.Status == 0 {
			n, err := s.e.Meta.DisableKeysByOwner(ctx, id)
			if err != nil {
				s.fail(c, err)
				return
			}
			notes = append(notes, fmt.Sprintf("停用（同时停用名下 %d 个密钥）", n))
		} else {
			notes = append(notes, "启用")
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
	if len(notes) > 0 {
		s.audit(c, "修改用户", a.UserName, strings.Join(notes, "；"))
	}
	httpx.OK(c, a)
}

func sameGrants(a, b []store.Grant) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// resetAdminPassword 给别的用户重设密码。新密码生效后，对方已登录的会话全部下线，并且下次登录必须改密码。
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
	s.audit(c, "重置用户密码", target.UserName, "")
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
	if target.Status == 1 && target.IsSuperAdmin() {
		if n, err := s.enabledSuperAdminsExcept(ctx, id); err != nil {
			s.fail(c, err)
			return
		} else if n == 0 {
			httpx.Fail(c, httpx.Invalid("至少要留一个启用的超级管理员"))
			return
		}
	}
	// 删除用户会一并删掉其名下的全部访问密钥。
	if err := s.e.Meta.DeleteAdmin(ctx, id); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, "删除用户", target.UserName, "")
	httpx.OK(c, nil)
}
