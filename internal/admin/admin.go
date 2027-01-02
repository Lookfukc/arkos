// Package admin 是管理口：控制台页面加 /api/v1 管理接口。它只在 ARKOS_CONSOLE_ADDRESS 上监听，
// S3 数据口（internal/s3）上没有这里的任何一条路由，所以从数据口的地址打不开控制台。
//
// 鉴权：用户名密码登录换一对令牌（访问令牌 + 轮换的刷新令牌）。后台账号只属于管理口，
// 不能拿去访问 S3 接口；程序访问 S3 用的是「访问密钥」页里单独创建的密钥对。
package admin

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"

	"github.com/Lookfukc/arkos/internal/config"
	"github.com/Lookfukc/arkos/internal/httpx"
	"github.com/Lookfukc/arkos/internal/metrics"
	"github.com/Lookfukc/arkos/internal/s3"
	"github.com/Lookfukc/arkos/internal/store"
)

const (
	apiPrefix   = "/api/v1"
	ctxAdmin    = "arkos.admin"
	ctxSession  = "arkos.session"
	maxJSONSize = 1 << 20
	// 上传类接口的请求体上限：单个分片最大 5 GiB，再留一点给 multipart 表单的边框。
	maxUploadSize = 5<<30 + 1<<20
	// consoleAccessKey 是控制台在 S3 接口上的内部身份，只用来给分享链接签名，不出现在密钥表里。
	consoleAccessKey = "ARKOSCONSOLE"
)

// Server 是管理口。Routes 把它装成一个 http.Handler。
type Server struct {
	e         *store.Engine
	cfg       *config.Config
	log       *slog.Logger
	secret    []byte
	version   string
	now       func() time.Time
	startedAt time.Time
	limiter   *loginLimiter
	bcryptSem chan struct{}
	dummyHash []byte

	// adminMu 把管理员的增删改、停用串行化：「至少留一个启用的管理员」这条规矩要靠它才守得住。
	adminMu sync.Mutex

	// meter 非空时记每个请求的个数、耗时和收发字节（/metrics）。
	meter *metrics.HTTP
}

// New 建管理口。version 是版本号，给概览页显示。
func New(ctx context.Context, cfg *config.Config, e *store.Engine, version string, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	dummy, err := bcrypt.GenerateFromPassword([]byte(randomString(24, secretAlphabet)), bcryptCost)
	if err != nil {
		return nil, err
	}
	s := &Server{
		e: e, cfg: cfg, log: log, version: version,
		now: time.Now, startedAt: time.Now(), limiter: &loginLimiter{fails: map[string][]time.Time{}},
		bcryptSem: make(chan struct{}, bcryptConcurrency), dummyHash: dummy,
	}
	if err := s.loadSecret(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// PresignIdentity 给出控制台在 S3 接口上的内部身份，启动时登记到数据口（s3.Handler.SetPresignKey）。
func (s *Server) PresignIdentity() (accessKey, secretKey string) {
	return consoleAccessKey, s.ConsoleSecret()
}

// ConsoleSecret 是控制台内部身份在 S3 接口上的密钥：由管理口的签名密钥派生，不落盘、不展示。
func (s *Server) ConsoleSecret() string {
	mac := hmacSHA256(s.secret, []byte("console-presign-key"))
	return hex.EncodeToString(mac)[:40]
}

// Routes 装出管理口的全部路由。console 是控制台静态页的处理函数（没有匹配到的路径交给它做前端路由）。
func (s *Server) Routes(console http.Handler) http.Handler {
	r := gin.New() // 不用默认的 Logger/Recovery：日志格式和 panic 处理与 S3 口保持一致
	if s.cfg.TrustProxy {
		_ = r.SetTrustedProxies([]string{"0.0.0.0/0", "::/0"})
	} else {
		// 默认不信任 X-Forwarded-For：否则谁都能伪造来源 IP，登录限速和日志里的 IP 都不可信。
		_ = r.SetTrustedProxies(nil)
	}
	r.Use(s.requestID, s.recoverer, secureHeaders, s.requestLog)
	r.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok\n") })
	// 就绪检查：集群能对外服务了才返回 200（进程在不在看 /healthz）。
	r.GET("/readyz", func(c *gin.Context) {
		if !s.e.Ready(c.Request.Context()) {
			c.String(http.StatusServiceUnavailable, "not ready\n")
			return
		}
		c.String(http.StatusOK, "ok\n")
	})

	api := r.Group(apiPrefix, s.alignMeta)
	j := api.Group("", s.limitBody(maxJSONSize))
	j.POST("/auth/login", s.login)
	j.POST("/auth/refresh", s.refresh)

	a := j.Group("", s.requireAuth)
	a.GET("/auth/profile", s.profile)
	a.PUT("/auth/password", s.changePassword)
	a.POST("/auth/logout", s.logout)
	a.POST("/auth/logout-all", s.logoutAll)
	a.GET("/overview", s.overview)
	a.GET("/reports", s.reports)

	a.GET("/buckets", s.listBuckets)
	a.POST("/buckets", s.requireSuperAdmin, s.createBucket)
	a.GET("/buckets/:name", s.bucketDetail)
	a.PUT("/buckets/:name", s.requireSuperAdmin, s.updateBucket)
	a.DELETE("/buckets/:name", s.requireSuperAdmin, s.deleteBucket)
	a.GET("/buckets/:name/objects", s.listObjects)
	a.DELETE("/buckets/:name/objects", s.deleteObject)
	a.POST("/buckets/:name/objects/delete", s.deleteObjects)
	a.POST("/buckets/:name/objects/folder", s.createFolder)
	a.POST("/buckets/:name/objects/copy", s.copyObject)
	a.POST("/buckets/:name/objects/presign", s.presign)
	a.POST("/buckets/:name/objects/ticket", s.downloadTicket)
	// 下载靠一张短时效的凭证放在地址里（浏览器直接打开链接时带不了 Authorization 头），所以不挂在 requireAuth 下。
	j.GET("/buckets/:name/objects/download", s.download)

	a.GET("/keys", s.listKeys)
	a.POST("/keys", s.createKey)
	a.PUT("/keys/:accessKey", s.updateKey)
	a.DELETE("/keys/:accessKey", s.deleteKey)

	// 用户管理；仅超级管理员可访问
	a.GET("/users", s.requireSuperAdmin, s.listAdmins)
	a.POST("/users", s.requireSuperAdmin, s.withAdminLock(s.createAdmin))
	a.PUT("/users/:id", s.requireSuperAdmin, s.withAdminLock(s.updateAdmin))
	a.PUT("/users/:id/password", s.requireSuperAdmin, s.withAdminLock(s.resetAdminPassword))
	a.DELETE("/users/:id", s.requireSuperAdmin, s.withAdminLock(s.deleteAdmin))

	// 用户组管理（仅超级管理员）
	a.GET("/groups", s.requireSuperAdmin, s.listGroups)
	a.POST("/groups", s.requireSuperAdmin, s.createGroup)
	a.PUT("/groups/:id", s.requireSuperAdmin, s.updateGroup)
	a.DELETE("/groups/:id", s.requireSuperAdmin, s.deleteGroup)

	// 集群节点管理（仅超级管理员）
	a.GET("/cluster", s.requireSuperAdmin, s.clusterInfo)
	a.GET("/cluster/shards", s.requireSuperAdmin, s.clusterShards)
	a.GET("/cluster/volumes", s.requireSuperAdmin, s.clusterVolumes)
	a.PUT("/cluster/replicas", s.requireSuperAdmin, s.setClusterReplicas)
	a.PUT("/cluster/nodes/:id/voter", s.requireSuperAdmin, s.setNodeVoter)
	a.DELETE("/cluster/nodes/:id", s.requireSuperAdmin, s.removeClusterNode)

	a.GET("/logs/logins", s.loginLogs)
	a.GET("/logs/ops", s.opLogs)

	// 上传类接口的请求体可能是好几个 G，单独放宽体积上限。
	u := api.Group("", s.requireAuth, s.limitBody(maxUploadSize))
	u.POST("/buckets/:name/objects/upload", s.upload)
	u.POST("/buckets/:name/objects/uploads", s.initUpload)
	u.PUT("/buckets/:name/objects/uploads/:uploadId/parts/:partNumber", s.uploadPart)
	u.GET("/buckets/:name/objects/uploads/:uploadId", s.uploadProgress)
	u.POST("/buckets/:name/objects/uploads/:uploadId/complete", s.completeUpload)
	u.DELETE("/buckets/:name/objects/uploads/:uploadId", s.abortUpload)

	r.NoRoute(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, apiPrefix+"/") {
			httpx.Fail(c, httpx.NotFound("接口不存在"))
			return
		}
		console.ServeHTTP(c.Writer, c.Request)
	})
	return r
}

// requireAuth 验明请求：令牌签名有效、会话还在、账号没停用、密码没被改过。
// 还欠着「首次登录改密码」的账号，除了改密码和个人信息以外的接口一律不放行。
func (s *Server) requireAuth(c *gin.Context) {
	const bearer = "Bearer "
	unauthorized := func() {
		httpx.Fail(c, httpx.Unauthorized(msgLoginExpired))
	}
	token, ok := strings.CutPrefix(c.GetHeader("Authorization"), bearer)
	if !ok {
		unauthorized()
		return
	}
	now := s.now()
	cl, err := s.parseAccessToken(token, now)
	if err != nil {
		unauthorized()
		return
	}
	ctx := c.Request.Context()
	sess, err := s.e.Meta.GetSession(ctx, cl.SID)
	if err != nil || sess.AdminID != cl.UID || !now.Before(sess.ExpiresAt) {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.fail(c, err)
			return
		}
		unauthorized()
		return
	}
	a, err := s.e.Meta.GetAdmin(ctx, cl.UID)
	if err != nil || a.Status != 1 || a.TokenVersion != cl.TV {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.fail(c, err)
			return
		}
		unauthorized()
		return
	}
	c.Set(ctxAdmin, a)
	c.Set(ctxSession, sess)
	if a.MustChangePwd && !strings.HasPrefix(c.FullPath(), apiPrefix+"/auth/") {
		httpx.Fail(c, httpx.Forbidden(msgNeedChangePwd))
		return
	}
	c.Next()
}

func currentAdmin(c *gin.Context) store.Admin {
	a, _ := c.Get(ctxAdmin)
	return a.(store.Admin)
}

// withAdminLock 让一个处理函数在持有 adminMu 的情况下执行。
func (s *Server) withAdminLock(h gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		s.adminMu.Lock()
		defer s.adminMu.Unlock()
		h(c)
	}
}

func currentSession(c *gin.Context) store.Session {
	s, _ := c.Get(ctxSession)
	return s.(store.Session)
}

// clientIP 取请求的来源 IP（不含端口）。
func clientIP(c *gin.Context) string {
	ip := c.ClientIP()
	if host, _, err := net.SplitHostPort(ip); err == nil {
		return host
	}
	return ip
}

// s3URL 给出浏览器访问 S3 数据口的基址：配了 ARKOS_PUBLIC_URL 就用它，
// 否则按控制台请求的域名加上数据口的端口来推断（两个口通常同机部署）。
func (s *Server) s3URL(c *gin.Context) string {
	if s.cfg.PublicURL != "" {
		return s.cfg.PublicURL
	}
	scheme := s3.RequestScheme(c.Request, s.cfg.TrustProxy)
	host := c.Request.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if _, port, err := net.SplitHostPort(s.cfg.Address); err == nil {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	return scheme + "://" + host
}

func (s *Server) limitBody(n int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, n)
		c.Next()
	}
}

func secureHeaders(c *gin.Context) {
	h := c.Writer.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	if strings.HasPrefix(c.Request.URL.Path, apiPrefix+"/") {
		h.Set("Cache-Control", "no-store")
	}
	c.Next()
}

func (s *Server) recoverer(c *gin.Context) {
	defer func() {
		if rec := recover(); rec != nil {
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			s.log.Error("管理接口处理时出错", "method", c.Request.Method, "path", c.Request.URL.Path, "panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
			if c.Writer.Written() {
				c.Abort()
			} else {
				httpx.Fail(c, httpx.NewError(http.StatusInternalServerError, "服务内部错误"))
			}
		}
	}()
	c.Next()
}

// alignMeta 让管理接口读到最新的元数据：集群里哪个节点都能接请求，本机不是主节点时
// 先把自己的元数据对齐到主节点当前的进度，别的节点上刚做的改动这里马上能看到。
// 单节点、或者自己就是主节点时什么都不做。
func (s *Server) alignMeta(c *gin.Context) {
	s.e.Barrier(c.Request.Context())
	// 对齐过一次就够了：这次请求里后面的读不再各对齐一遍，否则一次请求要多等好几轮
	c.Request = c.Request.WithContext(s.e.Barrier(c.Request.Context()))
	c.Next()
}

func (s *Server) requestLog(c *gin.Context) {
	start := time.Now()
	c.Next()
	if c.Request.URL.Path == "/healthz" || c.Request.URL.Path == "/readyz" {
		return
	}
	status := c.Writer.Status()
	fields := []any{"method", c.Request.Method, "path", c.Request.URL.Path, "ip", clientIP(c), "status", status, "latency", time.Since(start)}
	if status >= http.StatusInternalServerError {
		s.log.ErrorContext(c.Request.Context(), "管理接口请求失败", fields...)
	} else if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		s.log.InfoContext(c.Request.Context(), "管理接口请求", fields...)
	}
}

// bindJSON 读请求体并解析成 JSON；解析不了时已经写好了失败响应，返回 false。
func bindJSON(c *gin.Context, v any) bool {
	if err := c.ShouldBindJSON(v); err != nil {
		failBind(c, err)
		return false
	}
	return true
}

// bindOptionalJSON 和 bindJSON 一样，但允许不带请求体——不带就当全用默认值。
func bindOptionalJSON(c *gin.Context, v any) bool {
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		failBind(c, err)
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	if err := json.Unmarshal(raw, v); err != nil {
		failBind(c, err)
		return false
	}
	return true
}

func failBind(c *gin.Context, err error) {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		httpx.Fail(c, httpx.NewError(http.StatusRequestEntityTooLarge, "请求体太大"))
	} else {
		httpx.Fail(c, httpx.Invalid("请求参数有误"))
	}
}

// fail 把错误写成统一响应：存储层的错误换成说得清的说明，其余按内部错误处理并记日志。
func (s *Server) fail(c *gin.Context, err error) {
	e := storeError(err)
	if e.Status == http.StatusInternalServerError {
		s.log.Error("管理接口内部错误", "path", c.Request.URL.Path, "err", err)
		e = httpx.NewError(http.StatusInternalServerError, "服务内部错误")
	}
	httpx.Fail(c, e)
}
