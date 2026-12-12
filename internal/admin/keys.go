package admin

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
	"gitee.com/xie-fanlei/arkos/internal/store"
)

const (
	permReadOnly  = "readonly"
	permReadWrite = "readwrite"
	permAdmin     = "admin"
	maxGrants     = 64
	maxKeyName    = 64
)

// grantIn 是前端给来的一条授权：桶（"*" 表示全部桶）、前缀、权限。
type grantIn struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
	Perm   string `json:"perm"`
}

type keyIn struct {
	Name      string     `json:"name"`
	Grants    []grantIn  `json:"grants"`
	ExpiresAt *time.Time `json:"expiresAt"` // 不填表示永不过期
}

type keyUpdateIn struct {
	keyIn
	Enabled *bool `json:"enabled"`
}

// normalizeGrants 把授权整理成存储层的形状：权限名归一，同一个桶同一个前缀只留最后一条；
// 只要有一条管理权限，这个密钥就是管理密钥，其余授权都收成一条「全部桶」。
func normalizeGrants(in []grantIn) ([]store.Grant, error) {
	if len(in) == 0 {
		return nil, httpx.Invalid("至少给一条授权")
	}
	out := make([]store.Grant, 0, len(in))
	index := make(map[string]int, len(in))
	hasAdmin := false
	for _, g := range in {
		perm := strings.ToLower(strings.TrimSpace(g.Perm))
		if perm != permReadOnly && perm != permReadWrite && perm != permAdmin {
			return nil, httpx.Invalid("权限只能是 readonly、readwrite 或 admin")
		}
		bucket, prefix := strings.TrimSpace(g.Bucket), g.Prefix
		if bucket == "" {
			return nil, httpx.Invalid("授权里要填桶名，全部桶填 *")
		}
		if strings.Contains(prefix, "\\") || len(prefix) > store.MaxKeySize {
			return nil, httpx.Invalid("前缀里不能有反斜杠，也不能超过 1024 字节")
		}
		if perm == permAdmin {
			// 管理权限是整桶级别的，不给「某个前缀的管理员」这种含糊的东西。
			hasAdmin = true
			continue
		}
		if bucket == "*" && prefix != "" {
			return nil, httpx.Invalid("桶填 * 时前缀必须留空；只授权某个前缀请填具体的桶名")
		}
		if bucket != "*" {
			if err := store.ValidateBucketName(bucket); err != nil {
				return nil, httpx.Invalid("授权里的桶名不合法：" + bucket)
			}
		}
		k := bucket + "\x00" + prefix
		if i, ok := index[k]; ok {
			out[i].Perm = perm
		} else {
			index[k] = len(out)
			out = append(out, store.Grant{Bucket: bucket, Prefix: prefix, Perm: perm})
		}
	}
	if hasAdmin {
		// 管理权限覆盖一切，更窄的授权留着只会让人误以为它还有约束作用。
		return []store.Grant{{Bucket: "*", Perm: permAdmin}}, nil
	}
	if len(out) > maxGrants {
		return nil, httpx.Invalid("授权太多，一个密钥最多 64 条")
	}
	return out, nil
}

// checkExpiry 检查过期时间：不填表示永不过期，填了就必须晚于现在。
func (s *Server) checkExpiry(t *time.Time) (*time.Time, error) {
	if t == nil {
		return nil, nil
	}
	if !t.After(s.now()) {
		return nil, httpx.Invalid("过期时间必须晚于现在")
	}
	return t, nil
}

func (s *Server) listKeys(c *gin.Context) {
	keys, err := s.e.Meta.ListKeys(c.Request.Context())
	if err != nil {
		s.fail(c, err)
		return
	}
	a := currentAdmin(c)
	// 私钥只在创建时回显一次，列表里一律不给；普通用户只看得到自己名下的密钥。
	own := make([]store.AccessKey, 0, len(keys))
	for i := range keys {
		keys[i].SecretKey = ""
		if a.IsSuperAdmin() || keys[i].OwnerID == a.ID {
			own = append(own, keys[i])
		}
	}
	httpx.OK(c, nonNil(own))
}

// cleanGrants 把已是存储层形状的授权列表校验并整理一遍。
func cleanGrants(in []store.Grant) ([]store.Grant, error) {
	raw := make([]grantIn, 0, len(in))
	for _, g := range in {
		raw = append(raw, grantIn{Bucket: g.Bucket, Prefix: g.Prefix, Perm: g.Perm})
	}
	return normalizeGrants(raw)
}

// normalizeOptionalGrants 校验可以为空的授权列表（用户、用户组可以先不给任何授权）。
func normalizeOptionalGrants(in []grantIn) ([]store.Grant, error) {
	if len(in) == 0 {
		return []store.Grant{}, nil
	}
	return normalizeGrants(in)
}

// normalizeMemberGrants 校验普通用户和用户组的授权：最多到读写。
// 管理权限只属于超级管理员——给普通用户留一条管理授权，它就能据此签出一把管理全部存储桶的密钥。
func normalizeMemberGrants(in []grantIn) ([]store.Grant, error) {
	for _, g := range in {
		if strings.EqualFold(strings.TrimSpace(g.Perm), permAdmin) {
			return nil, httpx.Invalid("普通用户和用户组的授权最多到读写；管理权限只属于超级管理员")
		}
	}
	return normalizeOptionalGrants(in)
}

// createKey 创建一对访问密钥。私钥只在这次响应里出现一次，库里不存明文以外的副本、之后也查不回来。
func (s *Server) createKey(c *gin.Context) {
	var in keyIn
	if !bindJSON(c, &in) {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8.RuneCountInString(name) > maxKeyName {
		httpx.Fail(c, httpx.Invalid("名称不能为空，且不超过 64 个字符"))
		return
	}
	grants, err := normalizeGrants(in.Grants)
	if err != nil {
		s.fail(c, err)
		return
	}
	a := currentAdmin(c)
	if !a.IsSuperAdmin() {
		// 普通用户签发的密钥不能超出自己的有效权限（最小权限继承）。
		eff, err := s.effectiveGrants(c.Request.Context(), a)
		if err != nil {
			s.fail(c, err)
			return
		}
		if !grantsSubsetOf(grants, eff) {
			httpx.Fail(c, httpx.Forbidden("密钥的授权超出了你自己的权限范围"))
			return
		}
	}
	exp, err := s.checkExpiry(in.ExpiresAt)
	if err != nil {
		s.fail(c, err)
		return
	}
	k := store.AccessKey{
		AccessKey: randomString(20, keyAlphabet), SecretKey: randomString(40, secretAlphabet),
		Name: name, Grants: grants, Enabled: true, ExpiresAt: exp,
		OwnerID: a.ID, CreatedBy: a.UserName, CreatedAt: s.now(),
	}
	if err := s.e.Meta.InsertKey(c.Request.Context(), &k); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, "创建密钥", k.AccessKey, name+"，授权 "+strings.Join(grantSummary(grants), "；"))
	httpx.OK(c, k)
}

func (s *Server) updateKey(c *gin.Context) {
	var in keyUpdateIn
	if !bindJSON(c, &in) {
		return
	}
	ctx := c.Request.Context()
	k, err := s.e.Meta.GetKey(ctx, c.Param("accessKey"))
	if err != nil {
		s.fail(c, err)
		return
	}
	a := currentAdmin(c)
	if !a.IsSuperAdmin() && k.OwnerID != a.ID {
		httpx.Fail(c, httpx.Forbidden("只能修改自己名下的密钥"))
		return
	}
	if name := strings.TrimSpace(in.Name); name != "" {
		if utf8.RuneCountInString(name) > maxKeyName {
			httpx.Fail(c, httpx.Invalid("名称不超过 64 个字符"))
			return
		}
		k.Name = name
	}
	if in.Grants != nil {
		grants, err := normalizeGrants(in.Grants)
		if err != nil {
			s.fail(c, err)
			return
		}
		if !a.IsSuperAdmin() {
			eff, err := s.effectiveGrants(ctx, a)
			if err != nil {
				s.fail(c, err)
				return
			}
			if !grantsSubsetOf(grants, eff) {
				httpx.Fail(c, httpx.Forbidden("密钥的授权超出了你自己的权限范围"))
				return
			}
		}
		k.Grants = grants
	}
	if in.Enabled != nil {
		k.Enabled = *in.Enabled
	}
	// 过期时间是一次整体替换：不传就是永不过期。
	exp, err := s.checkExpiry(in.ExpiresAt)
	if err != nil {
		s.fail(c, err)
		return
	}
	k.ExpiresAt = exp
	if err := s.e.Meta.UpdateKey(ctx, &k); err != nil {
		s.fail(c, err)
		return
	}
	k.SecretKey = ""
	detail := fmt.Sprintf("启用：%t", k.Enabled)
	if k.ExpiresAt != nil {
		detail += "，" + k.ExpiresAt.Format(time.RFC3339) + " 过期"
	}
	s.audit(c, "修改密钥", k.AccessKey, detail)
	httpx.OK(c, k)
}

func (s *Server) deleteKey(c *gin.Context) {
	ctx := c.Request.Context()
	ak := c.Param("accessKey")
	k, err := s.e.Meta.GetKey(ctx, ak)
	if err != nil {
		s.fail(c, err)
		return
	}
	if a := currentAdmin(c); !a.IsSuperAdmin() && k.OwnerID != a.ID {
		httpx.Fail(c, httpx.Forbidden("只能删除自己名下的密钥"))
		return
	}
	if err := s.e.Meta.DeleteKey(ctx, ak); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, "删除密钥", ak, "")
	httpx.OK(c, nil)
}

// grantSummary 把授权写成一句句人话，进操作记录用。
func grantSummary(grants []store.Grant) []string {
	out := make([]string, 0, len(grants))
	for _, g := range grants {
		switch {
		case g.Perm == permAdmin:
			out = append(out, "全部桶的管理权限")
		case g.Bucket == "*":
			out = append(out, "全部桶的"+permName(g.Perm))
		case g.Prefix == "":
			out = append(out, g.Bucket+" 的"+permName(g.Perm))
		default:
			out = append(out, g.Bucket+"/"+g.Prefix+" 的"+permName(g.Perm))
		}
	}
	return out
}

func permName(perm string) string {
	if perm == permReadOnly {
		return "只读权限"
	}
	return "读写权限"
}
