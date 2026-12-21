package admin

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
	"gitee.com/xie-fanlei/arkos/internal/store"
)

type groupIn struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Grants      []grantIn `json:"grants"`
	MemberIDs   []int64   `json:"memberIds"`
	// Restrictions 是关掉的控制台操作；修改时不传表示不改。
	Restrictions []string `json:"restrictions"`
}

func (s *Server) listGroups(c *gin.Context) {
	groups, err := s.e.Meta.ListGroups(c.Request.Context())
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, groups)
}

func (s *Server) createGroup(c *gin.Context) {
	var in groupIn
	if !bindJSON(c, &in) {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 64 {
		httpx.Fail(c, httpx.Invalid("用户组名称不能为空且不超过 64 个字"))
		return
	}
	grants, err := normalizeMemberGrants(in.Grants)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	members, err := s.cleanMembers(c.Request.Context(), in.MemberIDs)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	restrictions, err := normalizeRestrictions(in.Restrictions)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	g := &store.UserGroup{
		Name:         name,
		Description:  strings.TrimSpace(in.Description),
		Grants:       grants,
		MemberIDs:    members,
		Restrictions: restrictions,
		CreatedAt:    s.now(),
	}
	if err := s.e.Meta.InsertGroup(c.Request.Context(), g); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actGroupCreate, g.Name, nil)
	httpx.OK(c, g)
}

func (s *Server) updateGroup(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.Fail(c, httpx.Invalid("用户组编号不合法"))
		return
	}
	var in groupIn
	if !bindJSON(c, &in) {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 64 {
		httpx.Fail(c, httpx.Invalid("用户组名称不能为空且不超过 64 个字"))
		return
	}
	grants, err := normalizeMemberGrants(in.Grants)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ctx := c.Request.Context()
	old, err := s.e.Meta.GetGroup(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	g := &store.UserGroup{
		ID:     id,
		Name:   name,
		Grants: grants,
	}
	// 成员不传表示不改。
	if in.MemberIDs != nil {
		if g.MemberIDs, err = s.cleanMembers(ctx, in.MemberIDs); err != nil {
			httpx.Fail(c, err)
			return
		}
	}
	// 界面限制不传表示不改；传了就整体替换，传空列表是清空。
	if in.Restrictions != nil {
		if g.Restrictions, err = normalizeRestrictions(in.Restrictions); err != nil {
			httpx.Fail(c, err)
			return
		}
	}
	g.Description = strings.TrimSpace(in.Description)
	// 授权、成员和界面限制在同一个事务里落库，校验不过时什么都不会改。
	if err := s.e.Meta.UpdateGroup(ctx, g); err != nil {
		s.fail(c, err)
		return
	}
	updated, err := s.e.Meta.GetGroup(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	// 组授权或成员变动后，成员名下超出新权限的密钥要停掉。
	// 被移出组的成员也要核对：它失去了这个组给它的授权。
	n, err := s.reconcileMembers(ctx, unionIDs(old.MemberIDs, updated.MemberIDs))
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actGroupUpdate, updated.Name, disabledKeysDetail(n))
	httpx.OK(c, updated)
}

// cleanMembers 校验用户组成员：必须是存在的普通用户，重复的只留一个。
// 超级管理员本来就能管理全部存储桶，放进用户组只会让人误以为它的权限来自这个组。
func (s *Server) cleanMembers(ctx context.Context, ids []int64) ([]int64, error) {
	out := make([]int64, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	users, err := s.e.Meta.ListAdmins(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]store.Admin, len(users))
	for _, u := range users {
		byID[u.ID] = u
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		u, ok := byID[id]
		if !ok {
			return nil, httpx.Invalid("成员里有找不到的用户，请刷新后重试")
		}
		if u.IsSuperAdmin() {
			return nil, httpx.Invalidf("超级管理员不能加入用户组：%s", u.UserName)
		}
		out = append(out, id)
	}
	return out, nil
}

// unionIDs 合并两组用户编号，重复的只算一次。
func unionIDs(a, b []int64) []int64 {
	out := make([]int64, 0, len(a)+len(b))
	seen := make(map[int64]bool, len(a)+len(b))
	for _, list := range [][]int64{a, b} {
		for _, id := range list {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// reconcileMembers 逐个核对成员名下的密钥，返回停掉的密钥总数。
func (s *Server) reconcileMembers(ctx context.Context, userIDs []int64) (int, error) {
	total := 0
	for _, uid := range userIDs {
		a, err := s.e.Meta.GetAdmin(ctx, uid)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return total, err
		}
		n, err := s.reconcileOwnedKeys(ctx, a)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (s *Server) deleteGroup(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.Fail(c, httpx.Invalid("用户组编号不合法"))
		return
	}
	g, err := s.e.Meta.GetGroup(c.Request.Context(), id)
	if err != nil {
		s.fail(c, err)
		return
	}
	if err := s.e.Meta.DeleteGroup(c.Request.Context(), id); err != nil {
		s.fail(c, err)
		return
	}
	// 组没了，只靠这个组拿到权限的成员，名下密钥要跟着停掉。
	n, err := s.reconcileMembers(c.Request.Context(), g.MemberIDs)
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actGroupDelete, g.Name, disabledKeysDetail(n))
	httpx.OK(c, nil)
}

// disabledKeysDetail 是「顺带停掉了成员名下几个超出权限的密钥」的详情；一个都没停就没有详情。
func disabledKeysDetail(n int) any {
	if n <= 0 {
		return nil
	}
	return gin.H{"disabledKeys": n}
}
