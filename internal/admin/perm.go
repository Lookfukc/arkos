package admin

import (
	"context"
	"strings"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
	"gitee.com/xie-fanlei/arkos/internal/store"
)

func permRank(p string) int {
	switch p {
	case "readonly":
		return 1
	case "readwrite":
		return 2
	case "admin":
		return 3
	default:
		return 0
	}
}

// requireSuperAdmin 仅超级管理员可访问的中间件。
func (s *Server) requireSuperAdmin(c *gin.Context) {
	if !currentAdmin(c).IsSuperAdmin() {
		httpx.Fail(c, httpx.Forbidden("需要超级管理员权限"))
		c.Abort()
		return
	}
	c.Next()
}

// memberGrants 去掉管理权限：普通用户和用户组最多只有读写，历史数据里混进来的管理授权不算数。
func memberGrants(in []store.Grant) []store.Grant {
	out := make([]store.Grant, 0, len(in))
	for _, g := range in {
		if g.Perm != "admin" {
			out = append(out, g)
		}
	}
	return out
}

// effectiveGrants 返回用户的有效授权：直接授权 ∪ 所属所有用户组的授权。
func (s *Server) effectiveGrants(ctx context.Context, a store.Admin) ([]store.Grant, error) {
	grants, _, err := s.memberAccess(ctx, a)
	return grants, err
}

// memberAccess 一次读出用户「自己 + 所属用户组」给出的东西：有效授权和控制台里的界面限制。
// 超级管理员什么都行，授权是全部桶的管理权、没有任何限制。
func (s *Server) memberAccess(ctx context.Context, a store.Admin) (grants []store.Grant, restrictions []string, err error) {
	if a.IsSuperAdmin() {
		return []store.Grant{{Bucket: "*", Prefix: "", Perm: "admin"}}, nil, nil
	}
	out := memberGrants(a.Grants)
	groups, err := s.e.Meta.ListUserGroups(ctx, a.ID)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool, len(groups))
	for _, g := range groups {
		out = append(out, memberGrants(g.Grants)...)
		for _, r := range g.Restrictions {
			seen[r] = true
		}
	}
	return out, orderRestrictions(seen), nil
}

// orderRestrictions 把一组限制代码按固定顺序排成列表。
func orderRestrictions(seen map[string]bool) []string {
	var out []string
	for _, r := range restrictionOrder {
		// 库里万一存了不认识的代码，直接忽略，不能让它变成一条拦人的规则。
		if seen[r] {
			out = append(out, r)
		}
	}
	return out
}

// canSeeBucket 判断用户是否能看到某个桶（只要对该桶或通配桶有任意有效授权）。
func canSeeBucket(a store.Admin, grants []store.Grant, bucket string) bool {
	if a.IsSuperAdmin() {
		return true
	}
	for _, g := range grants {
		if (g.Bucket == "*" || g.Bucket == bucket) && permRank(g.Perm) >= 1 {
			return true
		}
	}
	return false
}

// readsWholeBucket 判断这组授权里有没有一条能读到整个桶的：对这个桶（或全部桶）不带前缀的读授权。
// 没有的时候，用户只看得到桶里的某几条路径，整个桶的对象数、大小这些数字就不该给他。
func readsWholeBucket(grants []store.Grant, bucket string) bool {
	for _, g := range grants {
		if (g.Bucket == "*" || g.Bucket == bucket) && g.Prefix == "" && permRank(g.Perm) >= 1 {
			return true
		}
	}
	return false
}

// readablePrefixes 取这组授权在这个桶里能读到的前缀（不带前缀的那种不算，那是整个桶）；
// 被更外层前缀包住的不再单独列。
func readablePrefixes(grants []store.Grant, bucket string) []string {
	var all []string
	for _, g := range grants {
		if (g.Bucket == "*" || g.Bucket == bucket) && g.Prefix != "" && permRank(g.Perm) >= 1 {
			all = append(all, g.Prefix)
		}
	}
	out := make([]string, 0, len(all))
	for _, p := range all {
		covered := false
		for _, q := range out {
			if p == q || strings.HasPrefix(p, q) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, p)
		}
	}
	return out
}

// canAccessObject 判断用户是否对 bucket/key 拥有至少 needPerm（readonly | readwrite | admin）的权限。
func canAccessObject(a store.Admin, grants []store.Grant, bucket, key, needPerm string) bool {
	if a.IsSuperAdmin() {
		return true
	}
	need := permRank(needPerm)
	for _, g := range grants {
		if g.Bucket != "*" && g.Bucket != bucket {
			continue
		}
		if g.Prefix != "" && !strings.HasPrefix(key, g.Prefix) {
			continue
		}
		if permRank(g.Perm) >= need {
			return true
		}
	}
	return false
}

// grantCoveredBy 判断单条子授权 child 是否完全被 parent 集合覆盖（防止普通用户签发越权密钥）。
func grantCoveredBy(child store.Grant, parents []store.Grant) bool {
	need := permRank(child.Perm)
	if need == 0 {
		return false
	}
	for _, p := range parents {
		if permRank(p.Perm) < need {
			continue
		}
		if p.Bucket != "*" && p.Bucket != child.Bucket {
			continue
		}
		if p.Prefix != "" && !strings.HasPrefix(child.Prefix, p.Prefix) {
			continue
		}
		return true
	}
	return false
}

// grantsSubsetOf 校验 child 里的每条授权都不超出 parent 的权限范围。
func grantsSubsetOf(child, parent []store.Grant) bool {
	for _, g := range child {
		if !grantCoveredBy(g, parent) {
			return false
		}
	}
	return true
}

// checkBucketAccess 在管理口对象处理函数开头校验权限；无权时直接返回 403 并返回 false。
func (s *Server) checkBucketAccess(c *gin.Context, bucket, key, needPerm string) bool {
	a := currentAdmin(c)
	if a.IsSuperAdmin() {
		return true
	}
	grants, err := s.effectiveGrants(c.Request.Context(), a)
	if err != nil {
		s.fail(c, err)
		return false
	}
	if key == "" {
		if needPerm == "readonly" {
			if canSeeBucket(a, grants, bucket) {
				return true
			}
		} else if canAccessObject(a, grants, bucket, "", needPerm) {
			return true
		}
	} else if canAccessObject(a, grants, bucket, key, needPerm) {
		return true
	}
	httpx.Fail(c, httpx.Forbidden("没有该存储桶或路径的操作权限"))
	return false
}

// checkUploadAccess 校验对一次分片上传（按它的桶和对象名）的权限；上传任务不存在时直接回 404。
func (s *Server) checkUploadAccess(c *gin.Context, bucket, uploadID, needPerm string) bool {
	u, err := s.e.Meta.GetUpload(c.Request.Context(), uploadID)
	if err != nil || u.Bucket != bucket {
		httpx.Fail(c, httpx.NotFound("上传任务不存在或已结束"))
		return false
	}
	return s.checkBucketAccess(c, u.Bucket, u.Key, needPerm)
}

// listablePrefix 判断带前缀限制的用户能否看到一个公共前缀（目录）。
func listablePrefix(grants []store.Grant, bucket, prefix string) bool {
	for _, g := range grants {
		if (g.Bucket == "*" || g.Bucket == bucket) && permRank(g.Perm) >= 1 && (g.Prefix == "" || strings.HasPrefix(prefix, g.Prefix)) {
			return true
		}
	}
	return false
}

// filterList 按用户权限过滤一次列表结果：只留下读得到对象和进得去的目录。
func (s *Server) filterList(c *gin.Context, bucket string, res *store.ListResult) (*store.ListResult, bool) {
	a := currentAdmin(c)
	if a.IsSuperAdmin() {
		return res, true
	}
	grants, err := s.effectiveGrants(c.Request.Context(), a)
	if err != nil {
		s.fail(c, err)
		return res, false
	}
	objs := make([]store.Object, 0, len(res.Objects))
	for _, o := range res.Objects {
		if canAccessObject(a, grants, bucket, o.Key, "readonly") {
			objs = append(objs, o)
		}
	}
	prefixes := make([]string, 0, len(res.Prefixes))
	for _, p := range res.Prefixes {
		if listablePrefix(grants, bucket, p) {
			prefixes = append(prefixes, p)
		}
	}
	res.Objects, res.Prefixes = objs, prefixes
	return res, true
}
