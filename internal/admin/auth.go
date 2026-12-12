package admin

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"

	"arkos/internal/httpx"
	"arkos/internal/store"
)

// 登录防爆破：同一个「账号 + 来源 IP」在窗口期内失败达到上限后，窗口内剩下的时间一律拒绝。
const (
	loginWindow  = 15 * time.Minute
	loginMaxFail = 5
	// 同时做密码哈希校验的上限：bcrypt 很吃 CPU，不设上限的话登录接口就成了打满 CPU 的入口。
	bcryptConcurrency = 4
	minPasswordLen    = 8
	maxPasswordLen    = 72 // bcrypt 只看前 72 字节，超长的直接拒绝而不是悄悄截断
)

var (
	msgLoginFailed   = "用户名或密码错误"
	msgLoginExpired  = "登录已失效，请重新登录"
	msgNeedChangePwd = "首次登录请先修改密码"
	bcryptCost       = 12
)

type loginVO struct {
	AccessToken   string      `json:"accessToken"`
	RefreshToken  string      `json:"refreshToken"`
	TokenType     string      `json:"tokenType"`
	ExpiresIn     int64       `json:"expiresIn"`
	MustChangePwd bool        `json:"mustChangePwd"`
	Profile       store.Admin `json:"profile"`
}

type loginLimiter struct {
	mu    sync.Mutex
	fails map[string][]time.Time
}

func (l *loginLimiter) blocked(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(key, now)) >= loginMaxFail
}

func (l *loginLimiter) fail(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fails == nil {
		l.fails = map[string][]time.Time{}
	}
	// 顺手清掉过期的条目，免得被轮换 IP 的扫描把表撑大。
	if len(l.fails) > 1024 {
		for k := range l.fails {
			if len(l.recent(k, now)) == 0 {
				delete(l.fails, k)
			}
		}
	}
	l.fails[key] = append(l.recent(key, now), now)
}

func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, key)
}

// recent 取出窗口期内的失败时刻（同时丢掉过期的），调用方须已持锁。
func (l *loginLimiter) recent(key string, now time.Time) []time.Time {
	if l.fails == nil {
		return nil
	}
	old := l.fails[key]
	keep := old[:0]
	for _, t := range old {
		if now.Sub(t) < loginWindow {
			keep = append(keep, t)
		}
	}
	l.fails[key] = keep
	return keep
}

// Bootstrap 在库里一个管理员都没有时，用配置里的用户名密码建第一个管理员。
// 配置里没给密码就随机生成，并要求首次登录后修改；生成的密码只在这里返回一次，由启动日志打印。
func (s *Server) Bootstrap(ctx context.Context) (string, error) {
	n, err := s.e.Meta.CountAdmins(ctx)
	if err != nil || n > 0 {
		return "", err
	}
	// 用户名不区分大小写：一律按小写保存和查找。
	name := strings.ToLower(strings.TrimSpace(s.cfg.AdminUser))
	if !validUserName(name) {
		return "", errors.New("ARKOS_ADMIN_USER 不合法：" + userNameRule)
	}
	password, generated := s.cfg.AdminPassword, false
	if password == "" {
		password, generated = randomString(16, passwordAlphabet), true
	}
	if err := checkPassword(password); err != nil {
		return "", errors.New("ARKOS_ADMIN_PASSWORD 不合法：" + err.Error())
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return "", err
	}
	a := &store.Admin{UserName: name, PasswordHash: string(hash), NickName: name, Status: 1, MustChangePwd: generated, CreatedAt: s.now()}
	if err := s.e.Meta.InsertAdmin(ctx, a); err != nil {
		return "", err
	}
	if generated {
		return password, nil
	}
	return "", nil
}

// loadSecret 取管理口的令牌签名密钥：优先用 ARKOS_SECRET_KEY，没配就读库里存的，都没有就生成一个落库。
// 换了密钥，所有已登录的控制台都会掉线。
func (s *Server) loadSecret(ctx context.Context) error {
	if k := s.cfg.SecretKey; k != "" {
		if len(k) < 16 {
			return errors.New("ARKOS_SECRET_KEY 至少 16 位")
		}
		s.secret = []byte(k)
		return nil
	}
	v, err := s.e.Meta.GetSetting(ctx, "secret_key")
	if err != nil && !errors.Is(err, store.ErrSettingNotFound) {
		return err
	}
	if len(v) < 32 {
		v = randomHex(32)
		if err := s.e.Meta.SetSetting(ctx, "secret_key", v); err != nil {
			return err
		}
	}
	s.secret = []byte(v)
	return nil
}

func (s *Server) login(c *gin.Context) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !bindJSON(c, &in) {
		return
	}
	ctx := c.Request.Context()
	now := s.now()
	username := strings.ToLower(strings.TrimSpace(in.Username))
	ip := clientIP(c)
	key := strings.ToLower(username) + "|" + ip

	deny := func(msg string, status int, adminID int64, logMsg string) {
		s.writeLoginLog(ctx, adminID, username, ip, c, 0, logMsg)
		httpx.Fail(c, httpx.NewError(status, msg))
	}
	if s.limiter.blocked(key, now) {
		deny("失败次数过多，请 15 分钟后再试", http.StatusTooManyRequests, 0, "尝试次数过多")
		return
	}
	a, err := s.e.Meta.GetAdminByName(ctx, username)
	if errors.Is(err, store.ErrNotFound) {
		// 账号不存在也走一遍哈希校验，让响应耗时和密码错误一样，免得被人据此枚举账号。
		_ = s.bcryptCompare([]byte(in.Password), s.dummyHash)
		s.limiter.fail(key, now)
		deny(msgLoginFailed, http.StatusUnauthorized, 0, msgLoginFailed)
		return
	}
	if err != nil {
		s.fail(c, err)
		return
	}
	if err := s.bcryptCompare([]byte(in.Password), []byte(a.PasswordHash)); err != nil {
		s.limiter.fail(key, now)
		deny(msgLoginFailed, http.StatusUnauthorized, a.ID, msgLoginFailed)
		return
	}
	// 密码对上了才说账号的状态：停用与否只告诉持有正确密码的人。
	if a.Status != 1 {
		deny("账号已停用", http.StatusForbidden, a.ID, "账号已停用")
		return
	}
	s.limiter.reset(key)

	vo, ok := s.newSession(c, a, now)
	if !ok {
		return
	}
	if err := s.e.Meta.SetAdminLastLogin(ctx, a.ID, now); err != nil {
		s.log.Warn("更新最后登录时间失败", "err", err)
	}
	s.writeLoginLog(ctx, a.ID, a.UserName, ip, c, 1, "")
	httpx.OK(c, vo)
}

// bcryptCompare 做密码校验；同一时刻最多 bcryptConcurrency 个，多出来的排队。
func (s *Server) bcryptCompare(password, hash []byte) error {
	s.bcryptSem <- struct{}{}
	defer func() { <-s.bcryptSem }()
	return bcrypt.CompareHashAndPassword(hash, password)
}

// refresh 用刷新令牌换一对新令牌。
func (s *Server) refresh(c *gin.Context) {
	var in struct {
		RefreshToken string `json:"refreshToken"`
	}
	if !bindJSON(c, &in) {
		return
	}
	vo, ok := s.rotate(c, in.RefreshToken, s.now())
	if ok {
		httpx.OK(c, vo)
	}
}

// rotate 校验刷新令牌并换成新的一对。令牌对不上或已过期，整个会话作废：
// 用过的刷新令牌又被拿来刷新，说明它泄漏后被人重放，双方都得重新登录。
func (s *Server) rotate(c *gin.Context, token string, now time.Time) (loginVO, bool) {
	sid, secret, err := splitRefreshToken(token)
	if err != nil {
		httpx.Fail(c, httpx.Unauthorized(msgLoginExpired))
		return loginVO{}, false
	}
	ctx := c.Request.Context()
	revoke := func() (loginVO, bool) {
		_ = s.e.Meta.DeleteSession(context.WithoutCancel(ctx), sid)
		httpx.Fail(c, httpx.Unauthorized(msgLoginExpired))
		return loginVO{}, false
	}
	sess, err := s.e.Meta.GetSession(ctx, sid)
	if errors.Is(err, store.ErrNotFound) {
		httpx.Fail(c, httpx.Unauthorized(msgLoginExpired))
		return loginVO{}, false
	}
	if err != nil {
		s.fail(c, err)
		return loginVO{}, false
	}
	if subtle.ConstantTimeCompare([]byte(tokenHash(secret)), []byte(sess.TokenHash)) != 1 || !now.Before(sess.ExpiresAt) {
		return revoke()
	}
	a, err := s.e.Meta.GetAdmin(ctx, sess.AdminID)
	if errors.Is(err, store.ErrNotFound) {
		return revoke()
	}
	if err != nil {
		s.fail(c, err)
		return loginVO{}, false
	}
	if a.Status != 1 {
		return revoke()
	}
	_, next := newRefreshToken()
	if err := s.e.Meta.RotateSession(ctx, sid, tokenHash(next), now.Add(s.cfg.RefreshTTL)); err != nil {
		s.fail(c, err)
		return loginVO{}, false
	}
	access, err := s.signAccessToken(a, sid, now)
	if err != nil {
		s.fail(c, err)
		return loginVO{}, false
	}
	s.fillEffectiveGrants(c.Request.Context(), &a)
	return loginVO{
		AccessToken: access, RefreshToken: sid + "." + next, TokenType: "Bearer",
		ExpiresIn: int64(s.cfg.AccessTTL / time.Second), MustChangePwd: a.MustChangePwd, Profile: a,
	}, true
}

// newSession 给 a 建一个新会话并返回登录结果；出错时已经写了失败响应。
func (s *Server) newSession(c *gin.Context, a store.Admin, now time.Time) (loginVO, bool) {
	sid, secret := newRefreshToken()
	sess := store.Session{ID: sid, AdminID: a.ID, TokenHash: tokenHash(secret), IP: clientIP(c), UserAgent: userAgent(c), CreatedAt: now, ExpiresAt: now.Add(s.cfg.RefreshTTL)}
	if err := s.e.Meta.InsertSession(c.Request.Context(), sess); err != nil {
		s.fail(c, err)
		return loginVO{}, false
	}
	access, err := s.signAccessToken(a, sid, now)
	if err != nil {
		s.fail(c, err)
		return loginVO{}, false
	}
	s.fillEffectiveGrants(c.Request.Context(), &a)
	return loginVO{
		AccessToken: access, RefreshToken: sid + "." + secret, TokenType: "Bearer",
		ExpiresIn: int64(s.cfg.AccessTTL / time.Second), MustChangePwd: a.MustChangePwd, Profile: a,
	}, true
}

func (s *Server) logout(c *gin.Context) {
	if err := s.e.Meta.DeleteSession(c.Request.Context(), currentSession(c).ID); err != nil {
		s.log.Warn("删除会话失败", "err", err)
	}
	httpx.OK(c, nil)
}

func (s *Server) logoutAll(c *gin.Context) {
	if err := s.e.Meta.DeleteAdminSessions(c.Request.Context(), currentAdmin(c).ID, ""); err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, nil)
}

func (s *Server) profile(c *gin.Context) {
	a := currentAdmin(c)
	s.fillEffectiveGrants(c.Request.Context(), &a)
	httpx.OK(c, a)
}

// fillEffectiveGrants 把用户最终生效的权限（直接授权 + 所属用户组）写进要返回的那份资料里。
// 查不出来就留空：真正拦越权的是每个接口里的鉴权，这里只是给前端画界面用。
func (s *Server) fillEffectiveGrants(ctx context.Context, a *store.Admin) {
	grants, err := s.effectiveGrants(ctx, *a)
	if err != nil {
		s.log.Warn("读取用户有效权限失败", "user", a.UserName, "err", err)
		return
	}
	if grants == nil {
		grants = []store.Grant{}
	}
	a.EffectiveGrants = grants
}

func (s *Server) updateProfile(c *gin.Context) {
	var in struct {
		NickName string `json:"nickName"`
		RealName string `json:"realName"`
		Avatar   string `json:"avatar"`
	}
	if !bindJSON(c, &in) {
		return
	}
	in.NickName, in.RealName = strings.TrimSpace(in.NickName), strings.TrimSpace(in.RealName)
	switch {
	case in.NickName == "" || len([]rune(in.NickName)) > 32:
		httpx.Fail(c, httpx.Invalid("昵称 1–32 个字"))
		return
	case len([]rune(in.RealName)) > 32:
		httpx.Fail(c, httpx.Invalid("姓名最多 32 个字"))
		return
	case len(in.Avatar) > 256:
		httpx.Fail(c, httpx.Invalid("头像地址太长"))
		return
	}
	a := currentAdmin(c)
	if err := s.e.Meta.UpdateAdminProfile(c.Request.Context(), a.ID, in.NickName, in.RealName, in.Avatar); err != nil {
		s.fail(c, err)
		return
	}
	a, err := s.e.Meta.GetAdmin(c.Request.Context(), a.ID)
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, a)
}

// changePassword 修改自己的密码。改完后这个账号在别处的登录全部作废，当前这一处换一个新会话继续用。
func (s *Server) changePassword(c *gin.Context) {
	var in struct {
		OldPassword string `json:"oldPassword"`
		NewPassword string `json:"newPassword"`
	}
	if !bindJSON(c, &in) {
		return
	}
	if err := checkPassword(in.NewPassword); err != nil {
		httpx.Fail(c, httpx.Invalid(err.Error()))
		return
	}
	me := currentAdmin(c)
	if err := s.bcryptCompare([]byte(in.OldPassword), []byte(me.PasswordHash)); err != nil {
		httpx.Fail(c, httpx.Invalid("原密码不正确"))
		return
	}
	if in.OldPassword == in.NewPassword {
		httpx.Fail(c, httpx.Invalid("新密码不能和原密码相同"))
		return
	}
	hash, err := s.hashPassword(in.NewPassword)
	if err != nil {
		s.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	// 这一步会清掉该账号的全部会话，并把密码版本加一（旧令牌随之作废）。
	if err := s.e.Meta.UpdateAdminPassword(ctx, me.ID, string(hash), false); err != nil {
		s.fail(c, err)
		return
	}
	a, err := s.e.Meta.GetAdmin(ctx, me.ID)
	if err != nil {
		s.fail(c, err)
		return
	}
	vo, ok := s.newSession(c, a, s.now())
	if !ok {
		return
	}
	s.audit(c, "修改密码", a.UserName, "")
	httpx.OK(c, vo)
}

func (s *Server) writeLoginLog(ctx context.Context, adminID int64, name, ip string, c *gin.Context, status int, msg string) {
	browser, platform := parseUserAgent(userAgent(c))
	err := s.e.Meta.InsertLoginLog(context.WithoutCancel(ctx), store.LoginLog{
		AdminID: adminID, UserName: truncate(name, 64), IP: ip, Browser: browser, Platform: platform,
		Status: status, ErrorMsg: msg, CreatedAt: s.now(),
	})
	if err != nil {
		s.log.Warn("写登录日志失败", "err", err)
	}
}

func checkPassword(pw string) error {
	switch {
	case len(pw) < minPasswordLen:
		return errors.New("密码至少 8 位")
	case len(pw) > maxPasswordLen:
		return errors.New("密码最多 72 字节")
	}
	return nil
}

// parseUserAgent 从 UA 里粗略取出浏览器与系统名，只给登录日志展示用。
func parseUserAgent(ua string) (browser, platform string) {
	ua = strings.ToLower(ua)
	switch {
	case strings.Contains(ua, "edg/"):
		browser = "Edge"
	case strings.Contains(ua, "micromessenger"):
		browser = "微信"
	case strings.Contains(ua, "firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "chrome/"):
		browser = "Chrome"
	case strings.Contains(ua, "safari/"):
		browser = "Safari"
	case ua == "":
		browser = "未知"
	default:
		browser = "其他"
	}
	switch {
	case strings.Contains(ua, "windows"):
		platform = "Windows"
	case strings.Contains(ua, "mac os"):
		platform = "macOS"
	case strings.Contains(ua, "android"):
		platform = "Android"
	case strings.Contains(ua, "iphone"), strings.Contains(ua, "ipad"):
		platform = "iOS"
	case strings.Contains(ua, "linux"):
		platform = "Linux"
	case ua == "":
		platform = "未知"
	default:
		platform = "其他"
	}
	return browser, platform
}

// userAgent 截断后返回，免得超长的 UA 把日志表撑大。
func userAgent(c *gin.Context) string {
	return truncate(c.GetHeader("User-Agent"), 200)
}

// truncate 按字节截断，并退到完整的 UTF-8 字符边界上。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
