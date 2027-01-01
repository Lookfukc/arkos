package admin

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"

	"github.com/Lookfukc/arkos/internal/config"
	"github.com/Lookfukc/arkos/internal/s3"
	"github.com/Lookfukc/arkos/internal/store"
)

const (
	testRegion  = "us-east-1"
	rootUser    = "admin"
	changedPass = "changed-password"
)

type env struct {
	t        *testing.T
	e        *store.Engine
	srv      *Server
	s3       *s3.Handler
	rootPass string // 第一个管理员的初始密码
}

// discardLogger 造一个什么都不打的日志器；设了 ARKOS_TEST_LOG 就打到标准错误，排错时用。
func discardLogger() *slog.Logger {
	if os.Getenv("ARKOS_TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newEnv 起一套管理口和数据口。adminPassword 为空时走「随机生成初始密码」的首次启动流程。
func newEnvWith(t *testing.T, adminPassword string) *env {
	t.Helper()
	gin.SetMode(gin.TestMode)
	// bcrypt 的代价是按线上定的，测试里降到最低，否则每个用例都要干等好几秒。
	oldCost := bcryptCost
	bcryptCost = bcrypt.MinCost
	t.Cleanup(func() { bcryptCost = oldCost })

	log := discardLogger()
	e, err := store.Open(t.TempDir(), store.Options{}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	cfg := &config.Config{
		Region: testRegion, PublicURL: "http://s3.test", AdminUser: rootUser, AdminPassword: adminPassword,
		AccessTTL: time.Hour, RefreshTTL: 24 * time.Hour,
	}
	srv, err := New(context.Background(), cfg, e, "test", log)
	if err != nil {
		t.Fatal(err)
	}
	en := &env{t: t, e: e, srv: srv, rootPass: adminPassword}
	if generated, _, err := srv.Bootstrap(context.Background()); err != nil {
		t.Fatal(err)
	} else if generated != "" {
		en.rootPass = generated
	}

	h := s3.New(e, testRegion, nil, log)
	ak, sk := srv.PresignIdentity()
	h.SetPresignKey(ak, sk)
	en.s3 = h
	return en
}

func newEnv(t *testing.T) *env { return newEnvWith(t, "") }

// signIn 用第一个管理员登录，把首次登录必须改的密码改掉，返回能正常使用的访问令牌。
func (en *env) signIn() string {
	en.t.Helper()
	vo := en.login(rootUser, en.rootPass)
	return en.changePassword(vo.AccessToken, en.rootPass, changedPass).AccessToken
}

type reply struct {
	Status int
	Code   int
	Msg    string
	Data   json.RawMessage
}

var consoleStub = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "console", http.StatusTeapot) // 能走到这里说明请求被交给了控制台页面
})

// serve 把请求交给管理口，响应必须是统一格式。
func (en *env) serve(req *http.Request) reply {
	en.t.Helper()
	w := en.serveRaw(req)
	var body struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		en.t.Fatalf("%s %s：响应不是 JSON（HTTP %d）：%q", req.Method, req.URL, w.Code, w.Body.String())
	}
	return reply{Status: w.Code, Code: body.Code, Msg: body.Msg, Data: body.Data}
}

// serveRaw 把请求交给管理口，原样返回响应，给不是 JSON 的接口用（下载、健康检查、控制台页面）。
func (en *env) serveRaw(req *http.Request) *httptest.ResponseRecorder {
	en.t.Helper()
	w := httptest.NewRecorder()
	en.srv.Routes(consoleStub).ServeHTTP(w, req)
	return w
}

// do 调管理接口：body 是 string 时原样发送，其余转成 JSON；token 为空表示不登录。
func (en *env) do(method, path, token string, body any) reply {
	en.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			en.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, "http://console.test"+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return en.serve(req)
}

// want 断言状态码，并把 data 解进 out（out 为 nil 时不看 data）。
func (r reply) want(t *testing.T, status int, out any) {
	t.Helper()
	if r.Status != status || r.Code != status {
		t.Fatalf("期望 %d，实际 HTTP %d / code %d：%s", status, r.Status, r.Code, r.Msg)
	}
	if out == nil {
		return
	}
	if len(r.Data) == 0 || string(r.Data) == "null" {
		t.Fatalf("期望 %d 带数据，实际没有：%s", status, r.Msg)
	}
	if err := json.Unmarshal(r.Data, out); err != nil {
		t.Fatalf("解析响应数据失败: %v", err)
	}
}

func (en *env) login(name, pass string) loginVO {
	en.t.Helper()
	var vo loginVO
	en.do(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": name, "password": pass}).
		want(en.t, http.StatusOK, &vo)
	if vo.AccessToken == "" || vo.RefreshToken == "" || vo.TokenType != "Bearer" {
		en.t.Fatalf("登录结果不完整：%+v", vo)
	}
	return vo
}

// changePassword 替当前登录改密码，返回新的登录结果。
func (en *env) changePassword(token, old, new string) loginVO {
	en.t.Helper()
	var vo loginVO
	en.do(http.MethodPut, "/api/v1/auth/password", token, map[string]string{"oldPassword": old, "newPassword": new}).
		want(en.t, http.StatusOK, &vo)
	return vo
}

// upload 走控制台的简单上传：multipart 表单，file 字段是文件内容，key 是完整对象名（空则用文件名）。
func (en *env) upload(token, bucket, key, filename string, content []byte, contentType string) reply {
	en.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if key != "" {
		if err := mw.WriteField("key", key); err != nil {
			en.t.Fatal(err)
		}
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%s`, strconv.Quote(filename)))
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	part, err := mw.CreatePart(h)
	if err != nil {
		en.t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		en.t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		en.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://console.test/api/v1/buckets/"+bucket+"/objects/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	return en.serve(req)
}

// putPart 走控制台传一个分片；md5sum 不为 nil 时带上 Content-MD5。
func (en *env) putPart(token, base string, partNumber int, content, md5sum []byte) reply {
	en.t.Helper()
	req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("http://console.test%s/parts/%d", base, partNumber), bytes.NewReader(content))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	if md5sum != nil {
		req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(md5sum))
	}
	return en.serve(req)
}

// ticket 给对象签一张下载凭证。
func (en *env) ticket(token, bucket, key string) string {
	en.t.Helper()
	var tk struct {
		Ticket    string `json:"ticket"`
		ExpiresIn int    `json:"expiresIn"`
	}
	en.do(http.MethodPost, "/api/v1/buckets/"+bucket+"/objects/ticket", token, map[string]string{"key": key}).
		want(en.t, http.StatusOK, &tk)
	if tk.Ticket == "" || tk.ExpiresIn != 60 {
		en.t.Fatalf("下载凭证不完整：%+v", tk)
	}
	return tk.Ticket
}

// download 用凭证从管理口下载对象（浏览器直接打开的那种链接），原样返回响应。
func (en *env) download(bucket, key, ticket, disposition string) *httptest.ResponseRecorder {
	en.t.Helper()
	q := url.Values{"key": {key}, "ticket": {ticket}}
	if disposition != "" {
		q.Set("disposition", disposition)
	}
	return en.serveRaw(httptest.NewRequest(http.MethodGet,
		"http://console.test/api/v1/buckets/"+bucket+"/objects/download?"+q.Encode(), nil))
}

func sha256Hex(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }

// s3Do 给请求签上签名后交给数据口。ak 为空表示匿名请求；headers 会一起签进去。
func (en *env) s3Do(method, path, ak, sk, body string, headers map[string]string) *httptest.ResponseRecorder {
	en.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://s3.test"+path, rd)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if ak != "" {
		s3.Sign(req, ak, sk, testRegion, sha256Hex(body), time.Now())
	}
	w := httptest.NewRecorder()
	en.s3.ServeHTTP(w, req)
	return w
}

type pageVO struct {
	Total int64           `json:"total"`
	Pages int64           `json:"pages"`
	Rows  json.RawMessage `json:"rows"`
}

type keyVO struct {
	AccessKey string `json:"accessKey"`
	SecretKey string `json:"secretKey"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
}

type linkVO struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt"`
	ExpiresIn int    `json:"expiresIn"`
}

func id(n int64) string { return "/" + strconv.FormatInt(n, 10) }

// ---------------------------------------------------------------- 首次启动与登录

func TestFirstRunGeneratesPassword(t *testing.T) {
	en := newEnv(t)
	ctx := context.Background()

	// 没给密码时生成一个够长的随机密码，并要求首次登录后改掉。
	if len(en.rootPass) < 16 {
		t.Fatalf("生成的初始密码太短：%q", en.rootPass)
	}
	admins, err := en.e.Meta.ListAdmins(ctx)
	if err != nil || len(admins) != 1 || admins[0].UserName != rootUser || !admins[0].MustChangePwd {
		t.Fatalf("应当只有 %s 一个管理员，且待改密码：%+v %v", rootUser, admins, err)
	}
	// 两个库各自生成的密码不能一样；散列里也看不出明文。
	if other := newEnv(t); other.rootPass == en.rootPass || strings.Contains(admins[0].PasswordHash, en.rootPass) {
		t.Fatal("初始密码应当每次随机生成")
	}

	// 再启动一次（同一个库再走一遍启动流程）：不重建、不改密码，初始密码原样再交回来。
	if pw, created, err := en.srv.Bootstrap(ctx); err != nil || pw != en.rootPass || created {
		t.Fatalf("已有管理员时应当原样交回初始密码、不重建：%q %v", pw, err)
	}
	if n, err := en.e.Meta.CountAdmins(ctx); err != nil || n != 1 {
		t.Fatalf("重启不该再建管理员：%d %v", n, err)
	}
	if vo := en.login(rootUser, en.rootPass); !vo.MustChangePwd {
		t.Fatal("生成的初始密码必须要求首次登录后修改")
	}
}

// TestInitialPasswordShownUntilChanged 随机生成的初始密码在改掉之前每次启动都会再交回来，改掉之后不再交回。
func TestInitialPasswordShownUntilChanged(t *testing.T) {
	en := newEnv(t)
	ctx := context.Background()
	restart := func() string {
		t.Helper()
		// 重启：还是同一个库，换一个新的管理口，配置和第一次一样没给密码。
		cfg := &config.Config{Region: testRegion, PublicURL: "http://s3.test", AdminUser: rootUser, AccessTTL: time.Hour, RefreshTTL: time.Hour}
		s, err := New(ctx, cfg, en.e, "test", discardLogger())
		if err != nil {
			t.Fatal(err)
		}
		pw, created, err := s.Bootstrap(ctx)
		if err != nil || created {
			t.Fatalf("重启时不该出错，也不该重建管理员：%q %v", pw, err)
		}
		return pw
	}
	if pw := restart(); pw != en.rootPass {
		t.Fatalf("没改密码就重启，应当把同一个初始密码再交回来，得到 %q", pw)
	}

	en.signIn()
	if pw := restart(); pw != "" {
		t.Fatalf("密码改掉之后不该再交回初始密码，得到 %q", pw)
	}
	if _, err := en.e.Meta.GetSetting(ctx, store.BootstrapPasswordKey); !errors.Is(err, store.ErrSettingNotFound) {
		t.Fatalf("密码改掉之后存着的那份原文应当删掉：%v", err)
	}
}

// TestInitialPasswordDroppedAfterReset 别的管理员给首个管理员重设了密码：存着的旧初始密码跟着删掉，不再打印。
func TestInitialPasswordDroppedAfterReset(t *testing.T) {
	en := newEnv(t)
	ctx := context.Background()
	hash, err := en.srv.hashPassword("ops-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := en.e.Meta.InsertAdmin(ctx, &store.Admin{UserName: "ops", PasswordHash: hash, Role: store.RoleSuperAdmin, Status: 1}); err != nil {
		t.Fatal(err)
	}
	root, err := en.e.Meta.GetAdminByName(ctx, rootUser)
	if err != nil {
		t.Fatal(err)
	}
	tok := en.login("ops", "ops-password").AccessToken
	en.do(http.MethodPut, "/api/v1/users"+id(root.ID)+"/password", tok, map[string]string{"password": "reset-pass-1"}).want(t, http.StatusOK, nil)

	if pw, _, err := en.srv.Bootstrap(ctx); err != nil || pw != "" {
		t.Fatalf("首个管理员的密码被重设之后不该再交回旧的初始密码：%q %v", pw, err)
	}
	if _, err := en.e.Meta.GetSetting(ctx, store.BootstrapPasswordKey); !errors.Is(err, store.ErrSettingNotFound) {
		t.Fatalf("重设之后存着的那份原文应当删掉：%v", err)
	}
	// 被重设的账号不受影响：新密码照常登录，并且要改密码。
	if vo := en.login(rootUser, "reset-pass-1"); !vo.MustChangePwd {
		t.Fatal("重设后的密码应当要求首次登录修改")
	}
}

func TestConfiguredPasswordNeedsNoChange(t *testing.T) {
	// 部署的人自己指定的密码：不强制改，也不会被当成「生成的密码」打印出来。
	en := newEnvWith(t, "my-own-password")
	vo := en.login(rootUser, "my-own-password")
	if vo.MustChangePwd {
		t.Fatal("自己指定的密码不该强制修改")
	}
	en.do(http.MethodGet, "/api/v1/buckets", vo.AccessToken, nil).want(t, http.StatusOK, nil)
	if strings.Contains(fmt.Sprint(vo), "my-own-password") || vo.Profile.PasswordHash != "" {
		t.Fatal("登录结果里不该出现密码")
	}
}

// 密码只要求非空：一位也能用，自己指定的初始密码、改密码、新建用户都是。
func TestOneCharacterPasswordIsAccepted(t *testing.T) {
	en := newEnvWith(t, "1")
	vo := en.login(rootUser, "1")
	if vo.MustChangePwd {
		t.Fatal("自己指定的一位密码不该强制修改")
	}

	// 改成另一位可以；空的不行。
	en.do(http.MethodPut, "/api/v1/auth/password", vo.AccessToken, map[string]string{"oldPassword": "1", "newPassword": "2"}).
		want(t, http.StatusOK, nil)
	vo = en.login(rootUser, "2")
	if vo.MustChangePwd {
		t.Fatal("改完之后不该强制修改")
	}
	en.do(http.MethodPut, "/api/v1/auth/password", vo.AccessToken, map[string]string{"oldPassword": "2", "newPassword": ""}).
		want(t, http.StatusBadRequest, nil)

	// 新建用户同样只要求非空。
	en.do(http.MethodPost, "/api/v1/users", vo.AccessToken, map[string]string{"userName": "bob", "password": "x"}).want(t, http.StatusOK, nil)
	if b := en.login("bob", "x"); !b.MustChangePwd {
		t.Fatal("新建用户的密码应当要求首次登录修改")
	}
}

func TestBootstrapRejectsBadConfig(t *testing.T) {
	// 宁可启动失败，也不建一个密码超长或用户名不合规的管理员。
	for _, c := range []struct{ user, pass, want string }{
		{"admin", strings.Repeat("p", 73), "ARKOS_ADMIN_PASSWORD"},
		{"bad name", "long-enough-pass", "ARKOS_ADMIN_USER"},
		{"ab", "long-enough-pass", "ARKOS_ADMIN_USER"},
		{"Admin", "long-enough-pass", ""}, // 大小写不敏感：统一按小写保存
	} {
		ctx := context.Background()
		e, err := store.Open(t.TempDir(), store.Options{}, discardLogger())
		if err != nil {
			t.Fatal(err)
		}
		s, err := New(ctx, &config.Config{AdminUser: c.user, AdminPassword: c.pass, AccessTTL: time.Hour, RefreshTTL: time.Hour}, e, "test", discardLogger())
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = s.Bootstrap(ctx)
		if c.want == "" {
			a, gerr := e.Meta.GetAdminByName(ctx, "admin")
			if gerr != nil || a.UserName != "admin" {
				t.Errorf("用户名 %q 应当按小写成 admin：%+v %v", c.user, a, gerr)
			}
		} else if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q / %q 应当报 %s，实际：%v", c.user, c.pass, c.want, err)
		} else if n, _ := e.Meta.CountAdmins(ctx); n != 0 {
			t.Errorf("%q / %q 出错后不该留下管理员，实际 %d 个", c.user, c.pass, n)
		}
		_ = e.Close()
	}
}

func TestFirstLoginMustChangePassword(t *testing.T) {
	en := newEnv(t)

	// 没登录：一律 401，并且也是统一格式。
	for _, p := range []string{"/api/v1/overview", "/api/v1/buckets", "/api/v1/keys", "/api/v1/logs/logins", "/api/v1/auth/profile"} {
		en.do(http.MethodGet, p, "", nil).want(t, http.StatusUnauthorized, nil)
	}
	en.do(http.MethodGet, "/api/v1/overview", "not-a-token", nil).want(t, http.StatusUnauthorized, nil)

	// 密码错、账号不存在：回同一句话，免得被拿来枚举账号。
	for _, c := range [][2]string{{rootUser, "wrong-password"}, {"nobody", "whatever-pass"}} {
		r := en.do(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": c[0], "password": c[1]})
		r.want(t, http.StatusUnauthorized, nil)
		if r.Msg != msgLoginFailed {
			t.Fatalf("登录失败的提示应当统一：%q", r.Msg)
		}
	}

	vo := en.login(rootUser, en.rootPass)
	if vo.Profile.UserName != rootUser || vo.ExpiresIn != 3600 {
		t.Fatalf("登录结果不对：%+v", vo)
	}

	// 没改初始密码前，除了改密码和个人信息，别的都不放行。
	en.do(http.MethodGet, "/api/v1/overview", vo.AccessToken, nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, "/api/v1/buckets", vo.AccessToken, map[string]string{"name": "photos"}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodGet, "/api/v1/auth/profile", vo.AccessToken, nil).want(t, http.StatusOK, nil)

	// 改密码：原密码不对、新密码为空、和原来一样，都不行。
	for _, in := range []map[string]string{
		{"oldPassword": "wrong-password", "newPassword": changedPass},
		{"oldPassword": en.rootPass, "newPassword": ""},
		{"oldPassword": en.rootPass, "newPassword": en.rootPass},
	} {
		en.do(http.MethodPut, "/api/v1/auth/password", vo.AccessToken, in).want(t, http.StatusBadRequest, nil)
	}

	// 另一处也登录着。改完密码，别处的会话全部作废，当前这一处换成新会话继续用。
	other := en.login(rootUser, en.rootPass)
	next := en.changePassword(vo.AccessToken, en.rootPass, changedPass)
	en.do(http.MethodGet, "/api/v1/overview", next.AccessToken, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/overview", vo.AccessToken, nil).want(t, http.StatusUnauthorized, nil)
	en.do(http.MethodGet, "/api/v1/overview", other.AccessToken, nil).want(t, http.StatusUnauthorized, nil)
	en.do(http.MethodPost, "/api/v1/auth/refresh", "", map[string]string{"refreshToken": other.RefreshToken}).
		want(t, http.StatusUnauthorized, nil)

	// 旧密码不能再登录；新密码可以，且不再要求改密码。
	en.do(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": "ADMIN", "password": en.rootPass}).
		want(t, http.StatusUnauthorized, nil)
	fresh := en.login("Admin", changedPass)
	if fresh.MustChangePwd {
		t.Fatal("改过密码后不该再要求改")
	}

	// 登录日志：每一次尝试都记了，成功的记成功，失败的记原因。
	var page pageVO
	en.do(http.MethodGet, "/api/v1/logs/logins", fresh.AccessToken, nil).want(t, http.StatusOK, &page)
	var rows []store.LoginLog
	if err := json.Unmarshal(page.Rows, &rows); err != nil {
		t.Fatal(err)
	}
	if page.Total != 6 || len(rows) != 6 {
		t.Fatalf("应当记下 6 次登录尝试，实际 %d / %d", page.Total, len(rows))
	}
	for _, r := range rows {
		if r.IP == "" || r.CreatedAt.IsZero() || (r.Status == 1) != (r.ErrorMsg == "") {
			t.Errorf("登录日志不完整：%+v", r)
		}
	}
}

func TestRefreshRotationAndLogout(t *testing.T) {
	en := newEnv(t)
	vo := en.login(rootUser, en.rootPass)
	refresh := func(token string) reply {
		return en.do(http.MethodPost, "/api/v1/auth/refresh", "", map[string]string{"refreshToken": token})
	}

	// 刷新换一对新令牌，旧的那对里刷新令牌作废。
	next := loginVO{}
	refresh(vo.RefreshToken).want(t, http.StatusOK, &next)
	if next.RefreshToken == "" || next.RefreshToken == vo.RefreshToken || next.AccessToken == vo.AccessToken {
		t.Fatalf("刷新后应当是一对全新的令牌：%+v", next)
	}
	en.do(http.MethodGet, "/api/v1/auth/profile", next.AccessToken, nil).want(t, http.StatusOK, nil)

	// 用过的刷新令牌又被拿来刷新：当作泄漏后的重放，整个会话作废，连新令牌也一起。
	refresh(vo.RefreshToken).want(t, http.StatusUnauthorized, nil)
	refresh(next.RefreshToken).want(t, http.StatusUnauthorized, nil)
	en.do(http.MethodGet, "/api/v1/auth/profile", next.AccessToken, nil).want(t, http.StatusUnauthorized, nil)

	// 伪造的、残缺的刷新令牌。
	for _, bad := range []string{"", "abc", "abc.def", "." + vo.RefreshToken} {
		refresh(bad).want(t, http.StatusUnauthorized, nil)
	}

	// 退出只影响当前这一处；全部退出才把该账号的会话清光。
	a, b := en.login(rootUser, en.rootPass), en.login(rootUser, en.rootPass)
	en.do(http.MethodPost, "/api/v1/auth/logout", a.AccessToken, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/auth/profile", a.AccessToken, nil).want(t, http.StatusUnauthorized, nil)
	en.do(http.MethodGet, "/api/v1/auth/profile", b.AccessToken, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, "/api/v1/auth/logout-all", b.AccessToken, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/auth/profile", b.AccessToken, nil).want(t, http.StatusUnauthorized, nil)
	refresh(b.RefreshToken).want(t, http.StatusUnauthorized, nil)
}

// TestRefreshTokenIsSingleUse 同一个刷新令牌同时拿来刷新多次，只有一次换得成：
// 其余的按重放处理，会话整个作废，换出来的那一对也跟着失效。
func TestRefreshTokenIsSingleUse(t *testing.T) {
	en := newEnv(t)
	vo := en.login(rootUser, en.rootPass)
	h := en.srv.Routes(consoleStub)

	const n = 8
	codes := make(chan int, n)
	for range n {
		go func() {
			body, _ := json.Marshal(map[string]string{"refreshToken": vo.RefreshToken})
			req := httptest.NewRequest(http.MethodPost, "http://console.test/api/v1/auth/refresh", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			codes <- w.Code
		}()
	}
	ok := 0
	for range n {
		if <-codes == http.StatusOK {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("同一个刷新令牌应当只有一次换得成，实际成功 %d 次", ok)
	}
	en.do(http.MethodGet, "/api/v1/auth/profile", vo.AccessToken, nil).want(t, http.StatusUnauthorized, nil)
	en.do(http.MethodPost, "/api/v1/auth/refresh", "", map[string]string{"refreshToken": vo.RefreshToken}).
		want(t, http.StatusUnauthorized, nil)
}

func TestLoginRateLimit(t *testing.T) {
	en := newEnv(t)
	wrong := func() reply {
		return en.do(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": rootUser, "password": "wrong-password"})
	}
	for i := 0; i < loginMaxFail; i++ {
		wrong().want(t, http.StatusUnauthorized, nil)
	}
	// 达到上限后，密码对了也先拒绝，提示等一会儿再来。
	r := en.do(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": rootUser, "password": en.rootPass})
	r.want(t, http.StatusTooManyRequests, nil)

	// 限的是「账号 + 来源 IP」：换一个来源不受影响。
	req := httptest.NewRequest(http.MethodPost, "http://console.test/api/v1/auth/login",
		strings.NewReader(`{"username":"admin","password":"`+en.rootPass+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "198.51.100.7:1234"
	en.serve(req).want(t, http.StatusOK, nil)

	// 窗口过去后恢复。
	en.srv.now = func() time.Time { return time.Now().Add(loginWindow + time.Minute) }
	en.do(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": rootUser, "password": en.rootPass}).
		want(t, http.StatusOK, nil)
}

// ---------------------------------------------------------------- 桶与对象

func TestBucketAndObjectFlow(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	const api = "/api/v1/buckets"

	// 建桶：名字不合规、重名，都给说得清的拒绝理由。
	en.do(http.MethodPost, api, tok, map[string]string{"name": "Bad_Name"}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPost, api, tok, map[string]string{"name": ""}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPost, api, tok, map[string]string{"name": "photos"}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, api, tok, map[string]string{"name": "photos"}).want(t, http.StatusConflict, nil)
	en.do(http.MethodGet, api+"/nope", tok, nil).want(t, http.StatusNotFound, nil)

	// 控制台传上来的东西，在 S3 接口上就是同一个对象。
	var o store.Object
	en.upload(tok, "photos", "", "a b.txt", []byte("hello arkos"), "text/plain").want(t, http.StatusOK, &o)
	if o.Key != "a b.txt" || o.Size != 11 || o.Bucket != "photos" || o.ContentType != "text/plain" || o.ETag == "" {
		t.Fatalf("上传结果不对：%+v", o)
	}
	// 桶没公开时，匿名在 S3 接口上读不到。
	if w := en.s3Do(http.MethodGet, "/photos/a%20b.txt", "", "", "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("私有桶匿名读应当 403，实际 %d：%s", w.Code, w.Body.String())
	}

	// 浏览器没给类型时按内容判断；判断要先读开头，读过的那段一个字节都不能丢。
	raw := bytes.Repeat([]byte("0123456789abcdef"), 128) // 2 KiB，比嗅探窗口长
	en.upload(tok, "photos", "logs/raw.bin", "raw.bin", raw, "").want(t, http.StatusOK, &o)
	if o.ContentType != "text/plain; charset=utf-8" {
		t.Fatalf("应当按内容判断出类型，实际 %q", o.ContentType)
	}
	if w := en.download("photos", "logs/raw.bin", en.ticket(tok, "photos", "logs/raw.bin"), ""); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), raw) {
		t.Fatalf("嗅探过类型的内容不完整：%d，%d 字节（应为 %d）", w.Code, w.Body.Len(), len(raw))
	}

	// 目录与列表。
	en.do(http.MethodPost, api+"/photos/objects/folder", tok, map[string]string{"prefix": "docs/"}).want(t, http.StatusOK, nil)
	en.upload(tok, "photos", "docs/b.txt", "b.txt", []byte("doc"), "text/plain").want(t, http.StatusOK, nil)
	en.upload(tok, "photos", "docs/deep/c.txt", "c.txt", []byte("deep"), "text/plain").want(t, http.StatusOK, nil)

	list := objectPageVO{}
	en.do(http.MethodGet, api+"/photos/objects", tok, nil).want(t, http.StatusOK, &list)
	if keys(list.Objects) != "a b.txt" || strings.Join(list.Prefixes, ",") != "docs/,logs/" || list.Truncated {
		t.Fatalf("根目录列表不对：%+v", list)
	}
	en.do(http.MethodGet, api+"/photos/objects?prefix=docs/", tok, nil).want(t, http.StatusOK, &list)
	if keys(list.Objects) != "docs/,docs/b.txt" || strings.Join(list.Prefixes, ",") != "docs/deep/" {
		t.Fatalf("目录内列表不对：%+v", list)
	}
	// delimiter 传空就是平铺，不要目录。
	en.do(http.MethodGet, api+"/photos/objects?delimiter=", tok, nil).want(t, http.StatusOK, &list)
	if keys(list.Objects) != "a b.txt,docs/,docs/b.txt,docs/deep/c.txt,logs/raw.bin" || len(list.Prefixes) != 0 {
		t.Fatalf("平铺列表不对：%+v", list)
	}
	// 分页：每页条数有上限；带着上一页给的 token 接着往下取。
	en.do(http.MethodGet, api+"/photos/objects?limit=1001", tok, nil).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodGet, api+"/photos/objects?limit=2", tok, nil).want(t, http.StatusOK, &list)
	if keys(list.Objects) != "a b.txt" || strings.Join(list.Prefixes, ",") != "docs/" || !list.Truncated || list.NextToken == "" {
		t.Fatalf("第一页不对：%+v", list)
	}
	en.do(http.MethodGet, api+"/photos/objects?limit=2&token="+url.QueryEscape(list.NextToken), tok, nil).want(t, http.StatusOK, &list)
	if len(list.Objects) != 0 || strings.Join(list.Prefixes, ",") != "logs/" || list.Truncated {
		t.Fatalf("第二页不对：%+v", list)
	}

	// 复制。
	en.do(http.MethodPost, api+"/photos/objects/copy", tok, map[string]string{"sourceKey": "a b.txt", "targetKey": "copy.txt"}).
		want(t, http.StatusOK, &o)
	if o.Key != "copy.txt" || o.Size != 11 {
		t.Fatalf("复制结果不对：%+v", o)
	}
	en.do(http.MethodPost, api+"/photos/objects/copy", tok, map[string]string{"sourceKey": "missing.txt", "targetKey": "x.txt"}).
		want(t, http.StatusNotFound, nil)
	en.do(http.MethodPost, api+"/photos/objects/copy", tok, map[string]string{"sourceKey": "a b.txt", "targetBucket": "nope", "targetKey": "x.txt"}).
		want(t, http.StatusNotFound, nil)

	// 分享链接：生成一次就留一次痕（下面查操作记录时要用到）。
	en.do(http.MethodPost, api+"/photos/objects/presign", tok, map[string]any{"key": "a b.txt", "expiresIn": 60}).want(t, http.StatusOK, nil)

	// 下载链接：带凭证、不登录也能下；凭证改过、和对象对不上、过期了都不行。
	tk := en.ticket(tok, "photos", "a b.txt")
	if w := en.download("photos", "a b.txt", tk, ""); w.Code != 200 || w.Body.String() != "hello arkos" ||
		w.Header().Get("Content-Type") != "text/plain" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("下载不对：%d %q %q", w.Code, w.Body.String(), w.Header())
	}
	en.wantCode(en.download("photos", "a b.txt", "", ""), http.StatusUnauthorized)
	en.wantCode(en.download("photos", "a b.txt", tk+"x", ""), http.StatusUnauthorized)
	// 改中间一个字符才保证改到了凭证的内容——只动最后一位的话，Base64 末尾的空闲位变了、解出来的字节没变。
	forged := []byte(tk)
	if forged[len(forged)/2] == 'A' {
		forged[len(forged)/2] = 'B'
	} else {
		forged[len(forged)/2] = 'A'
	}
	en.wantCode(en.download("photos", "a b.txt", string(forged), ""), http.StatusUnauthorized)
	en.wantCode(en.download("photos", "copy.txt", tk, ""), http.StatusUnauthorized)
	en.srv.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	en.wantCode(en.download("photos", "a b.txt", tk, ""), http.StatusUnauthorized)
	en.srv.now = time.Now

	// 经 S3 接口传上来的网页类内容，到了控制台的域名下不能当页面执行。
	html := []byte("<html><script>alert(1)</script></html>")
	en.upload(tok, "photos", "page.html", "page.html", html, "text/html").want(t, http.StatusOK, nil)
	en.upload(tok, "photos", "logo.svg", "logo.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), "image/svg+xml").want(t, http.StatusOK, nil)
	en.upload(tok, "photos", "logo.png", "logo.png", []byte("\x89PNG\r\n\x1a\n"), "image/png").want(t, http.StatusOK, nil)
	en.upload(tok, "photos", "doc.pdf", "doc.pdf", []byte("%PDF-1.4"), "application/pdf").want(t, http.StatusOK, nil)
	for _, c := range []struct{ key, wantDisposition, wantCSP string }{
		{"page.html", "attachment", "sandbox"},
		{"logo.svg", "attachment", "sandbox"},
		{"logo.png", "inline", "sandbox"},
		{"doc.pdf", "inline", ""}, // 浏览器的 PDF 阅读器自带隔离，套沙箱反而显示不了
	} {
		w := en.download("photos", c.key, en.ticket(tok, "photos", c.key), "inline")
		got := w.Header().Get("Content-Disposition")
		if w.Code != 200 || !strings.HasPrefix(got, c.wantDisposition+";") || w.Header().Get("Content-Security-Policy") != c.wantCSP {
			t.Errorf("%s 内联显示的响应头不对：%d %q CSP=%q", c.key, w.Code, got, w.Header().Get("Content-Security-Policy"))
		}
	}
	// 不要求内联时，能安全显示的类型也一律当附件下载。
	w := en.download("photos", "logo.png", en.ticket(tok, "photos", "logo.png"), "")
	if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("默认应当作为附件下载：%q", w.Header().Get("Content-Disposition"))
	}

	// 删除目录就是连里面的东西一起删。
	en.do(http.MethodDelete, api+"/photos/objects?key=docs%2F", tok, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, api+"/photos/objects?delimiter=", tok, nil).want(t, http.StatusOK, &list)
	if keys(list.Objects) != "a b.txt,copy.txt,doc.pdf,logo.png,logo.svg,logs/raw.bin,page.html" {
		t.Fatalf("删目录后列表不对：%+v", list)
	}
	// 批量删除；删一个不存在的对象和 S3 一样算成功。
	en.do(http.MethodPost, api+"/photos/objects/delete", tok, map[string]any{"keys": []string{"a b.txt", "copy.txt", "not-there"}}).
		want(t, http.StatusOK, nil)
	en.do(http.MethodDelete, api+"/photos/objects?key=not-there", tok, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, api+"/photos/objects?delimiter=", tok, nil).want(t, http.StatusOK, &list)
	if list.Objects == nil || len(list.Objects) != 5 {
		t.Fatalf("批量删除后列表不对：%+v", list)
	}
	// 不存在的桶里没有对象可列。
	en.do(http.MethodGet, api+"/nope/objects", tok, nil).want(t, http.StatusNotFound, nil)

	// 公开读：开了之后匿名就能在 S3 接口上读，关了就又读不到。
	en.do(http.MethodPut, api+"/photos", tok, map[string]bool{"publicRead": true}).want(t, http.StatusOK, nil)
	if w := en.s3Do(http.MethodGet, "/photos/logo.png", "", "", "", nil); w.Code != 200 {
		t.Fatalf("公开桶匿名读应当 200，实际 %d：%s", w.Code, w.Body.String())
	}
	en.do(http.MethodPut, api+"/photos", tok, map[string]bool{"publicRead": false}).want(t, http.StatusOK, nil)
	if w := en.s3Do(http.MethodGet, "/photos/logo.png", "", "", "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("取消公开后匿名读应当 403，实际 %d", w.Code)
	}

	// 删桶：不空时不带 force 删不掉；带了就连里面的东西一起删。
	en.do(http.MethodDelete, api+"/photos", tok, nil).want(t, http.StatusConflict, nil)
	en.do(http.MethodDelete, api+"/photos?force=true", tok, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, api+"/photos", tok, nil).want(t, http.StatusNotFound, nil)

	// 概览与操作记录跟着对得上。
	var ov overviewVO
	en.do(http.MethodGet, "/api/v1/overview", tok, nil).want(t, http.StatusOK, &ov)
	if ov.BucketCount != 0 || ov.ObjectCount != 0 || ov.UsedBytes != 0 || ov.AccessKeys != 0 || ov.Users != 1 || ov.Groups != 0 ||
		ov.Version != "test" || ov.Region != testRegion || ov.CapacityBytes <= 0 || ov.FreeBytes <= 0 || ov.FreeBytes > ov.CapacityBytes {
		t.Fatalf("概览不对：%+v", ov)
	}
	var page pageVO
	en.do(http.MethodGet, "/api/v1/logs/ops?pageNum=1&pageSize=200", tok, nil).want(t, http.StatusOK, &page)
	var ops []store.OpLog
	if err := json.Unmarshal(page.Rows, &ops); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, op := range ops {
		got[op.Action]++
		if op.UserName != rootUser || op.IP == "" || op.CreatedAt.IsZero() {
			t.Errorf("操作记录不完整：%+v", op)
		}
	}
	// 删一个不存在的对象也算一次成功的删除（和 S3 一样是幂等的），照样留痕，所以「删除对象」有两条。
	// 动作存的是固定代码，详情存的是 JSON 数据，文案由控制台按查看者的语言现拼。
	want := map[string]int{
		"password.change": 1, "bucket.create": 1, "object.upload": 8, "folder.create": 1, "object.copy": 1,
		"shareLink.create": 1, "object.delete": 2, "objects.delete": 1, "bucket.update": 2, "bucket.delete": 1,
	}
	if page.Total != 19 || len(ops) != 19 || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("关键操作该逐条记进操作记录，期望 %v，实际 %d 条（取回 %d 条）：%v", want, page.Total, len(ops), got)
	}
	for _, op := range ops {
		if op.Detail == "" {
			continue
		}
		var detail map[string]any
		if err := json.Unmarshal([]byte(op.Detail), &detail); err != nil || detail == nil {
			t.Errorf("操作记录的详情应是 JSON 对象：%s %q", op.Action, op.Detail)
		}
	}
}

func keys(objects []store.Object) string {
	out := make([]string, 0, len(objects))
	for _, o := range objects {
		out = append(out, o.Key)
	}
	return strings.Join(out, ",")
}

// wantCode 断言一个原样返回的响应（下载、健康检查这类不是 JSON 的接口）的状态码。
func (en *env) wantCode(w *httptest.ResponseRecorder, status int) {
	en.t.Helper()
	if w.Code != status {
		en.t.Fatalf("期望 %d，实际 %d：%q", status, w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------- 密钥与分享链接

func TestKeysAndPresign(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "photos"}).want(t, http.StatusOK, nil)
	en.upload(tok, "photos", "private/a.txt", "a.txt", []byte("secret doc"), "text/plain").want(t, http.StatusOK, nil)

	// 授权写得不合规的都拒掉，并且说清楚哪里不对。
	one := func(bucket, prefix, perm string) []grantIn {
		return []grantIn{{Bucket: bucket, Prefix: prefix, Perm: perm}}
	}
	for _, in := range []map[string]any{
		{"name": "k"}, // 没有授权
		{"name": "k", "grants": one("photos", "", "root")},         // 权限名不对
		{"name": "k", "grants": one("*", "a/", "readonly")},        // 全部桶不能带前缀
		{"name": "k", "grants": one("Bad_Name", "", "readonly")},   // 桶名不合规
		{"name": "k", "grants": one("", "", "readonly")},           // 没填桶
		{"name": "k", "grants": one("photos", "a\\b", "readonly")}, // 前缀里有反斜杠
		{"grants": one("photos", "", "readonly")},                  // 没填名称
		{"name": strings.Repeat("n", 65), "grants": one("photos", "", "readonly")},
		{"name": "k", "grants": one("photos", "", "readonly"), "expiresAt": "2020-01-01T00:00:00Z"}, // 过期时间在过去
	} {
		en.do(http.MethodPost, "/api/v1/keys", tok, in).want(t, http.StatusBadRequest, nil)
	}

	// 创建：私钥只在这一次回显。
	var k keyVO
	en.do(http.MethodPost, "/api/v1/keys", tok, map[string]any{
		"name": "web", "grants": []grantIn{
			{Bucket: "photos", Prefix: "private/", Perm: "readonly"},
			{Bucket: "photos", Prefix: "private/", Perm: "READWRITE"}, // 同一个前缀给了两次，以最后一次为准
			{Bucket: "photos", Prefix: "private/", Perm: "admin"},     // 管理权限收成一条「全部桶」
		},
	}).want(t, http.StatusOK, &k)
	if len(k.AccessKey) != 20 || len(k.SecretKey) != 40 || !k.Enabled || k.Name != "web" {
		t.Fatalf("创建结果不对：%+v", k)
	}
	stored, err := en.e.Meta.GetKey(context.Background(), k.AccessKey)
	if err != nil || len(stored.Grants) != 1 || stored.Grants[0] != (store.Grant{Bucket: "*", Perm: permAdmin}) {
		t.Fatalf("授权归一后应当只剩一条全部桶的管理权限：%+v", stored)
	}

	// 改个名字：修改接口也不回显私钥。结果解到一个新的变量里——
	// 往旧变量上解的话，响应里没有的字段会留着创建时的值，查不出「有没有回显」。
	var upd keyVO
	en.do(http.MethodPut, "/api/v1/keys/"+k.AccessKey, tok, map[string]any{"name": "web-app"}).want(t, http.StatusOK, &upd)
	if upd.SecretKey != "" || upd.Name != "web-app" || upd.AccessKey != k.AccessKey {
		t.Fatalf("修改后不该回显私钥：%+v", upd)
	}
	k.Name = upd.Name
	// 列表里也没有私钥。
	var list []keyVO
	en.do(http.MethodGet, "/api/v1/keys", tok, nil).want(t, http.StatusOK, &list)
	if len(list) != 1 || list[0].AccessKey != k.AccessKey || list[0].SecretKey != "" {
		t.Fatalf("密钥列表不对：%+v", list)
	}
	en.do(http.MethodDelete, "/api/v1/keys/"+k.AccessKey, tok, nil).want(t, http.StatusOK, nil)

	// 一对只读密钥：它在 S3 接口上能做的，就是授权里写的那些，多一点也不行。
	en.do(http.MethodPost, "/api/v1/keys", tok, map[string]any{"name": "reader", "grants": one("photos", "private/", "readonly")}).
		want(t, http.StatusOK, &k)
	ak, sk := k.AccessKey, k.SecretKey
	if w := en.s3Do(http.MethodGet, "/photos/private/a.txt", ak, sk, "", nil); w.Code != 200 || w.Body.String() != "secret doc" {
		t.Fatalf("只读密钥读不到授权范围内的对象：%d %s", w.Code, w.Body.String())
	}
	if w := en.s3Do(http.MethodPut, "/photos/private/b.txt", ak, sk, "x", nil); w.Code != http.StatusForbidden {
		t.Fatalf("只读密钥不该能写：%d %s", w.Code, w.Body.String())
	}
	if w := en.s3Do(http.MethodGet, "/photos/other.txt", ak, sk, "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("只读密钥不该能读授权范围外的对象：%d %s", w.Code, w.Body.String())
	}
	if w := en.s3Do(http.MethodGet, "/", ak, sk, "", nil); w.Code != 200 {
		t.Fatalf("任何有效的密钥都该能列出桶：%d", w.Code)
	}

	// 改授权：换成整个桶的读写。
	en.do(http.MethodPut, "/api/v1/keys/"+ak, tok, map[string]any{"grants": one("photos", "", "readwrite")}).want(t, http.StatusOK, nil)
	if w := en.s3Do(http.MethodPut, "/photos/b.txt", ak, sk, "written", map[string]string{"Content-Type": "text/plain"}); w.Code != 200 {
		t.Fatalf("改成读写后应当能写：%d %s", w.Code, w.Body.String())
	}
	// 停用后立刻失效，删掉更是。
	en.do(http.MethodPut, "/api/v1/keys/"+ak, tok, map[string]bool{"enabled": false}).want(t, http.StatusOK, nil)
	if w := en.s3Do(http.MethodGet, "/photos/b.txt", ak, sk, "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("停用的密钥不该还能用：%d", w.Code)
	}
	en.do(http.MethodDelete, "/api/v1/keys/"+ak, tok, nil).want(t, http.StatusOK, nil)
	if w := en.s3Do(http.MethodGet, "/photos/b.txt", ak, sk, "", nil); w.Code == 200 {
		t.Fatal("删掉的密钥不该还能用")
	}
	en.do(http.MethodGet, "/api/v1/keys", tok, nil).want(t, http.StatusOK, &list)
	if list == nil || len(list) != 0 {
		t.Fatalf("删完后列表应当是空的（而不是 null）：%+v", list)
	}
	en.do(http.MethodPut, "/api/v1/keys/no-such-key", tok, map[string]bool{"enabled": false}).want(t, http.StatusNotFound, nil)

	// 控制台的分享链接：不用登录，也不要求桶公开。
	var link linkVO
	en.do(http.MethodPost, "/api/v1/buckets/photos/objects/presign", tok, map[string]any{"key": "private/a.txt", "expiresIn": 600}).
		want(t, http.StatusOK, &link)
	if !strings.HasPrefix(link.URL, "http://s3.test/photos/private/a.txt?") || link.ExpiresIn != 600 || link.ExpiresAt == "" {
		t.Fatalf("分享链接不对：%+v", link)
	}
	if w := en.rawGet(link.URL); w.Code != 200 || w.Body.String() != "secret doc" {
		t.Fatalf("分享链接在数据口上不生效：%d %q", w.Code, w.Body.String())
	}
	// 改掉签名就失效。
	if w := en.rawGet(link.URL[:len(link.URL)-1] + "0"); w.Code == 200 {
		t.Fatal("签名被改过的链接不该还能用")
	}
	// 对象名里有中文和空格也能签对。
	en.upload(tok, "photos", "分享 链接.txt", "x.txt", []byte("shared"), "text/plain").want(t, http.StatusOK, nil)
	en.do(http.MethodPost, "/api/v1/buckets/photos/objects/presign", tok, map[string]any{"key": "分享 链接.txt"}).
		want(t, http.StatusOK, &link)
	if w := en.rawGet(link.URL); w.Code != 200 || w.Body.String() != "shared" || link.ExpiresIn != 3600 {
		t.Fatalf("中文对象名的分享链接不对：%d %q %d", w.Code, w.Body.String(), link.ExpiresIn)
	}
	// 有效期最长 7 天，方法只有下载和上传。
	en.do(http.MethodPost, "/api/v1/buckets/photos/objects/presign", tok, map[string]any{"key": "a.txt", "expiresIn": 604801}).
		want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPost, "/api/v1/buckets/photos/objects/presign", tok, map[string]any{"key": "a.txt", "method": "DELETE"}).
		want(t, http.StatusBadRequest, nil)

	// 上传用的分享链接：拿着它的人能往这一个对象名里写，别的做不了。
	en.do(http.MethodPost, "/api/v1/buckets/photos/objects/presign", tok, map[string]any{"key": "incoming/a.txt", "method": "PUT", "expiresIn": 60}).
		want(t, http.StatusOK, &link)
	if w := en.rawRequest(http.MethodPut, link.URL, "uploaded by link"); w.Code != 200 {
		t.Fatalf("上传链接不生效：%d %s", w.Code, w.Body.String())
	}
	if w := en.s3DoAnon(http.MethodGet, "http://s3.test/photos/incoming/a.txt"); w.Code != http.StatusForbidden {
		t.Fatalf("私有桶里经链接传上来的对象，匿名不该能读：%d", w.Code)
	}

	// 控制台的内部身份只用来给分享链接签名：拿它去签普通请求，数据口不认。
	if w := en.s3Do(http.MethodGet, "/", consoleAccessKey, en.srv.ConsoleSecret(), "", nil); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), "InvalidAccessKeyId") {
		t.Fatalf("内部身份不该能签普通请求：%d %s", w.Code, w.Body.String())
	}

	// 上传方存在对象里的「内联显示」响应头，控制台下载时不采纳。
	other := keyVO{}
	en.do(http.MethodPost, "/api/v1/keys", tok, map[string]any{"name": "app", "grants": one("photos", "", "readwrite")}).want(t, http.StatusOK, &other)
	if w := en.s3Do(http.MethodPut, "/photos/pic.png", other.AccessKey, other.SecretKey, "png", map[string]string{
		"Content-Type": "image/png", "Content-Disposition": `inline; filename="evil.html"`, "x-amz-meta-content-disposition": `inline; filename="evil.html"`,
	}); w.Code != 200 {
		t.Fatalf("S3 上传失败：%d %s", w.Code, w.Body.String())
	}
	w := en.download("photos", "pic.png", en.ticket(tok, "photos", "pic.png"), "inline")
	if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "inline; filename=pic.png") {
		t.Fatalf("上传方给的内联响应头不该被采纳：%q", w.Header().Get("Content-Disposition"))
	}
}

// rawRequest 把请求原样交给数据口。
func (en *env) rawRequest(method, url, body string) *httptest.ResponseRecorder {
	en.t.Helper()
	w := httptest.NewRecorder()
	en.s3.ServeHTTP(w, httptest.NewRequest(method, url, strings.NewReader(body)))
	return w
}

func (en *env) rawGet(url string) *httptest.ResponseRecorder {
	en.t.Helper()
	return en.rawRequest(http.MethodGet, url, "")
}

func (en *env) s3DoAnon(method, url string) *httptest.ResponseRecorder {
	en.t.Helper()
	w := httptest.NewRecorder()
	en.s3.ServeHTTP(w, httptest.NewRequest(method, url, nil))
	return w
}

// ---------------------------------------------------------------- 管理员

func TestAdminManagement(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	const api = "/api/v1/users"
	profile := func(token string) reply { return en.do(http.MethodGet, "/api/v1/auth/profile", token, nil) }

	// 用户名和密码不合规的都拒掉。
	for _, name := range []string{"ab", "-abc", "has space", "中文用户名", strings.Repeat("a", 33)} {
		en.do(http.MethodPost, api, tok, map[string]string{"userName": name, "password": "another-pass"}).want(t, http.StatusBadRequest, nil)
	}
	en.do(http.MethodPost, api, tok, map[string]string{"userName": "bob", "password": ""}).want(t, http.StatusBadRequest, nil)

	// 新建：用户名统一成小写，首个密码由创建者定，首次登录后必须改。
	var bob store.Admin
	en.do(http.MethodPost, api, tok, map[string]string{"userName": "Bob", "password": "bob-password"}).want(t, http.StatusOK, &bob)
	if bob.UserName != "bob" || !bob.MustChangePwd || bob.ID == 1 || bob.PasswordHash != "" {
		t.Fatalf("新建结果不对：%+v", bob)
	}
	en.do(http.MethodPost, api, tok, map[string]string{"userName": "BOB", "password": "bob-password"}).want(t, http.StatusConflict, nil)

	var list []store.Admin
	en.do(http.MethodGet, api, tok, nil).want(t, http.StatusOK, &list)
	if len(list) != 2 {
		t.Fatalf("管理员列表不对：%+v", list)
	}

	// 不能删自己，也不能停用自己。
	en.do(http.MethodDelete, api+"/1", tok, nil).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPut, api+"/1", tok, map[string]int{"status": 0}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPut, api+"/1", tok, map[string]int{"status": 2}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPut, api+"/999", tok, map[string]int{"status": 0}).want(t, http.StatusNotFound, nil)

	// bob 首次登录：先改密码才能用。
	b := en.login("bob", "bob-password")
	profile(b.AccessToken).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/buckets", b.AccessToken, nil).want(t, http.StatusForbidden, nil)
	b = en.changePassword(b.AccessToken, "bob-password", "bob-changed")
	en.do(http.MethodGet, "/api/v1/buckets", b.AccessToken, nil).want(t, http.StatusOK, nil)

	// 停用 bob：他已登录的会话随之失效，密码对也不让登录；启用后恢复。
	en.do(http.MethodPut, api+id(bob.ID), tok, map[string]int{"status": 0}).want(t, http.StatusOK, nil)
	profile(b.AccessToken).want(t, http.StatusUnauthorized, nil)
	en.do(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": "bob", "password": "bob-changed"}).
		want(t, http.StatusForbidden, nil)
	en.do(http.MethodPut, api+id(bob.ID), tok, map[string]int{"status": 1}).want(t, http.StatusOK, nil)
	b = en.login("bob", "bob-changed")
	if b.MustChangePwd {
		t.Fatal("启用后不该再要求改密码")
	}

	// 管理员可以停用别的用户；普通用户看不到也碰不了用户管理接口（默认新建的是普通用户）。
	var carol store.Admin
	en.do(http.MethodPost, api, tok, map[string]string{"userName": "carol", "password": "carol-password"}).want(t, http.StatusOK, &carol)
	if carol.Role != store.RoleUser {
		t.Fatalf("未指定角色时应为普通用户，实际 %q", carol.Role)
	}
	en.do(http.MethodPut, api+id(carol.ID), tok, map[string]int{"status": 0}).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, api, b.AccessToken, nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPut, api+id(carol.ID), b.AccessToken, map[string]int{"status": 0}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodDelete, api+id(bob.ID), b.AccessToken, nil).want(t, http.StatusForbidden, nil)
	profile(b.AccessToken).want(t, http.StatusOK, &bob)
	if bob.UserName != "bob" || bob.Status != 1 {
		t.Fatalf("个人资料结果不对：%+v", bob)
	}

	// 重置密码：对方的旧会话全部下线，旧密码作废，新密码首次登录要改。
	en.do(http.MethodPut, api+id(bob.ID)+"/password", tok, map[string]string{"password": "reset-pass-1"}).want(t, http.StatusOK, nil)
	profile(b.AccessToken).want(t, http.StatusUnauthorized, nil)
	en.do(http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": "bob", "password": "bob-changed"}).
		want(t, http.StatusUnauthorized, nil)
	if b2 := en.login("bob", "reset-pass-1"); !b2.MustChangePwd {
		t.Fatal("重置后的密码应当要求首次登录修改")
	}
	en.do(http.MethodPut, api+"/999/password", tok, map[string]string{"password": "reset-pass-1"}).want(t, http.StatusNotFound, nil)

	// 删除。
	en.do(http.MethodDelete, api+"/999", tok, nil).want(t, http.StatusNotFound, nil)
	en.do(http.MethodDelete, api+id(carol.ID), tok, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, api, tok, nil).want(t, http.StatusOK, &list)
	if len(list) != 2 || list[0].UserName != "admin" || list[1].UserName != "bob" {
		t.Fatalf("删除后列表不对：%+v", list)
	}
}

// ---------------------------------------------------------------- 大团队：角色、授权、用户组、配额

type grantMap = map[string]string

func TestTeamPermissions(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	const users, groups = "/api/v1/users", "/api/v1/groups"

	en.do(http.MethodGet, "/api/v1/users", tok, nil).want(t, http.StatusOK, nil)
	// 还没有用户组的时候列出来是空数组 []，不是 null：页面按数组读它。
	var none []store.UserGroup
	en.do(http.MethodGet, groups, tok, nil).want(t, http.StatusOK, &none)
	if none == nil {
		t.Fatal("没有用户组时应该回空数组 []，不该回 null")
	}
	for _, name := range []string{"team", "secret"} {
		en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": name}).want(t, http.StatusOK, nil)
	}
	en.upload(tok, "team", "docs/a.txt", "a.txt", []byte("hello"), "text/plain").want(t, http.StatusOK, nil)
	en.upload(tok, "team", "private/b.txt", "b.txt", []byte("secret!"), "text/plain").want(t, http.StatusOK, nil)

	// 新建普通用户并直接授权：team 桶的 docs/ 前缀可读写。
	var dev store.Admin
	en.do(http.MethodPost, users, tok, map[string]any{
		"userName": "dev", "password": "dev-password", "role": "user",
		"grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readwrite"}},
	}).want(t, http.StatusOK, &dev)
	if dev.Role != store.RoleUser || len(dev.Grants) != 1 {
		t.Fatalf("新建用户结果不对：%+v", dev)
	}
	// 角色名乱填、超级管理员带授权都拒掉或忽略。
	en.do(http.MethodPost, users, tok, map[string]string{"userName": "x1", "password": "dev-password", "role": "boss"}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPost, users, tok, map[string]string{"userName": "x2", "password": "dev-password", "role": "bogus"}).want(t, http.StatusBadRequest, nil)
	// 普通用户不能带管理授权——否则他能据此签出一把管理全部存储桶的密钥。
	en.do(http.MethodPost, users, tok, map[string]any{
		"userName": "x3", "password": "dev-password", "role": "user",
		"grants": []grantMap{{"bucket": "*", "perm": "admin"}},
	}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPut, users+id(dev.ID), tok, map[string]any{
		"grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "admin"}},
	}).want(t, http.StatusBadRequest, nil)

	d := en.login("dev", "dev-password")
	en.changePassword(d.AccessToken, "dev-password", "dev-changed")
	d = en.login("dev", "dev-changed")
	dt := d.AccessToken
	if d.Profile.Role != store.RoleUser {
		t.Fatalf("登录结果应带角色：%+v", d.Profile)
	}

	// 只看得到被授权的桶；概览只统计自己看得到的桶和自己的密钥。
	// dev 只有 team 桶 docs/ 的权限，docs/ 外的 private/b.txt 不算进他的对象数。
	var buckets []bucketVO
	en.do(http.MethodGet, "/api/v1/buckets", dt, nil).want(t, http.StatusOK, &buckets)
	if len(buckets) != 1 || buckets[0].Name != "team" {
		t.Fatalf("普通用户的桶列表不对：%+v", buckets)
	}
	var ov overviewVO
	en.do(http.MethodGet, "/api/v1/overview", dt, nil).want(t, http.StatusOK, &ov)
	if ov.BucketCount != 1 || ov.ObjectCount != 1 || ov.Users != 0 || ov.Groups != 0 {
		t.Fatalf("普通用户的概览不对：%+v", ov)
	}

	// 越权的操作一律 403。
	en.do(http.MethodGet, "/api/v1/buckets/secret", dt, nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodGet, "/api/v1/buckets/secret/objects", dt, nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, "/api/v1/buckets", dt, map[string]string{"name": "mine"}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPut, "/api/v1/buckets/team", dt, map[string]any{"publicRead": true}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodDelete, "/api/v1/buckets/team", dt, nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodGet, users, dt, nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodGet, groups, dt, nil).want(t, http.StatusForbidden, nil)

	// 列表按前缀过滤：根目录只看得到 docs/，看不到 private/。
	var page objectPageVO
	en.do(http.MethodGet, "/api/v1/buckets/team/objects", dt, nil).want(t, http.StatusOK, &page)
	if len(page.Objects) != 0 || len(page.Prefixes) != 1 || page.Prefixes[0] != "docs/" {
		t.Fatalf("根目录列表应只有 docs/：%+v", page)
	}
	en.do(http.MethodGet, "/api/v1/buckets/team/objects?prefix=private/", dt, nil).want(t, http.StatusOK, &page)
	if len(page.Objects) != 0 {
		t.Fatalf("private/ 下的对象不该出现：%+v", page)
	}

	// 授权前缀内可以上传、下载，前缀外不行。
	en.upload(dt, "team", "docs/c.txt", "c.txt", []byte("new"), "text/plain").want(t, http.StatusOK, nil)
	en.upload(dt, "team", "private/c.txt", "c.txt", []byte("new"), "text/plain").want(t, http.StatusForbidden, nil)
	en.do(http.MethodDelete, "/api/v1/buckets/team/objects?key=docs/a.txt", dt, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodDelete, "/api/v1/buckets/team/objects?key=private/b.txt", dt, nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, "/api/v1/buckets/team/objects/ticket", dt, map[string]string{"key": "docs/c.txt"}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, "/api/v1/buckets/team/objects/ticket", dt, map[string]string{"key": "private/b.txt"}).want(t, http.StatusForbidden, nil)
	// 分片上传：任务开始不了；别人开的任务也碰不了。
	en.do(http.MethodPost, "/api/v1/buckets/team/objects/uploads", dt, map[string]string{"key": "private/big.bin"}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, "/api/v1/buckets/team/objects/uploads", dt, map[string]string{"key": "docs/big.bin"}).want(t, http.StatusOK, nil)
	en.do(http.MethodDelete, "/api/v1/buckets/team/objects/uploads/no-such-id", dt, nil).want(t, http.StatusNotFound, nil)

	// 密钥归属：只能签发自己权限范围内的密钥，只看得到自己名下的密钥。
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "too-wide", "grants": []grantMap{{"bucket": "*", "perm": "readonly"}},
	}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "too-deep", "grants": []grantMap{{"bucket": "team", "prefix": "", "perm": "readonly"}},
	}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "too-strong", "grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "admin"}},
	}).want(t, http.StatusForbidden, nil)
	var dk store.AccessKey
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "dev-docs", "grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readonly"}},
	}).want(t, http.StatusOK, &dk)
	if dk.OwnerID != dev.ID || dk.SecretKey == "" {
		t.Fatalf("密钥归属不对：%+v", dk)
	}
	var myKeys, allKeys []store.AccessKey
	en.do(http.MethodGet, "/api/v1/keys", dt, nil).want(t, http.StatusOK, &myKeys)
	if len(myKeys) != 1 || myKeys[0].AccessKey != dk.AccessKey || myKeys[0].SecretKey != "" {
		t.Fatalf("普通用户的密钥列表不对：%+v", myKeys)
	}
	en.do(http.MethodPost, "/api/v1/keys", tok, map[string]any{
		"name": "root-key", "grants": []grantMap{{"bucket": "*", "perm": "admin"}},
	}).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/keys", tok, nil).want(t, http.StatusOK, &allKeys)
	if len(allKeys) != 2 {
		t.Fatalf("超级管理员应看到全部密钥：%+v", allKeys)
	}
	// 挑一把不是 dev 自己的密钥（列表顺序不保证）。
	other := allKeys[0]
	if other.AccessKey == dk.AccessKey {
		other = allKeys[1]
	}
	en.do(http.MethodDelete, "/api/v1/keys/"+other.AccessKey, dt, nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPut, "/api/v1/keys/"+other.AccessKey, dt, map[string]any{"enabled": false}).want(t, http.StatusForbidden, nil)

	// 用 dev 的密钥走 S3 接口：授权前缀内可读，前缀外不可读。
	en.wantCode(en.s3Do(http.MethodGet, "/team/docs/c.txt", dk.AccessKey, dk.SecretKey, "", nil), http.StatusOK)
	en.wantCode(en.s3Do(http.MethodGet, "/team/private/b.txt", dk.AccessKey, dk.SecretKey, "", nil), http.StatusForbidden)

	// 日志：普通用户只看得到自己的。
	en.do(http.MethodGet, "/api/v1/logs/logins", dt, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/logs/ops", dt, nil).want(t, http.StatusOK, nil)

	// 用户组：dev 加入 viewers 后继承「secret 桶只读」。
	var g store.UserGroup
	en.do(http.MethodPost, groups, tok, map[string]any{
		"name": "viewers", "description": "只读", "memberIds": []int64{dev.ID},
		"grants": []grantMap{{"bucket": "secret", "perm": "readonly"}},
	}).want(t, http.StatusOK, &g)
	en.do(http.MethodPost, groups, tok, map[string]any{"name": "viewers", "grants": []grantMap{}}).want(t, http.StatusConflict, nil)
	// 用户组同样不能带管理授权；成员必须是存在的普通用户。
	en.do(http.MethodPost, groups, tok, map[string]any{
		"name": "bosses", "memberIds": []int64{dev.ID}, "grants": []grantMap{{"bucket": "*", "perm": "admin"}},
	}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPost, groups, tok, map[string]any{"name": "bosses", "memberIds": []int64{1}}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPost, groups, tok, map[string]any{"name": "bosses", "memberIds": []int64{9999}}).want(t, http.StatusBadRequest, nil)
	// 被拒的修改不能留下半截状态：授权和成员在同一个事务里，校验不过就什么都没改。
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "renamed", "grants": []grantMap{}, "memberIds": []int64{9999},
	}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "viewers", "grants": []grantMap{{"bucket": "secret", "perm": "admin"}}, "memberIds": []int64{dev.ID},
	}).want(t, http.StatusBadRequest, nil)
	if gs, err := en.e.Meta.ListGroups(context.Background()); err != nil || len(gs) != 1 || gs[0].Name != "viewers" || len(gs[0].Grants) != 1 || len(gs[0].MemberIDs) != 1 {
		t.Fatalf("被拒的修改不应留下任何改动：%+v %v", gs, err)
	}
	en.do(http.MethodGet, "/api/v1/buckets", dt, nil).want(t, http.StatusOK, &buckets)
	if len(buckets) != 2 {
		t.Fatalf("加入用户组后应多看得到一个桶：%+v", buckets)
	}
	en.do(http.MethodGet, "/api/v1/buckets/secret/objects", dt, nil).want(t, http.StatusOK, nil)
	en.upload(dt, "secret", "x.txt", "x.txt", []byte("x"), "text/plain").want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, "/api/v1/buckets/secret/objects/ticket", dt, map[string]string{"key": "x.txt"}).want(t, http.StatusOK, nil)
	var users2 []struct {
		store.Admin
		GroupNames []string `json:"groupNames"`
	}
	en.do(http.MethodGet, users, tok, nil).want(t, http.StatusOK, &users2)
	if len(users2) != 2 || len(users2[1].GroupNames) != 1 || users2[1].GroupNames[0] != "viewers" {
		t.Fatalf("用户列表应带出所属用户组：%+v", users2)
	}

	// 组授权收紧后：桶仍可见，但前缀外的对象碰不了。
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "viewers", "grants": []grantMap{{"bucket": "secret", "prefix": "public/", "perm": "readonly"}}, "memberIds": []int64{dev.ID},
	}).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/buckets", dt, nil).want(t, http.StatusOK, &buckets)
	if len(buckets) != 2 {
		t.Fatalf("组授权收紧后 secret 桶仍应可见：%+v", buckets)
	}
	en.do(http.MethodPost, "/api/v1/buckets/secret/objects/ticket", dt, map[string]string{"key": "x.txt"}).want(t, http.StatusForbidden, nil)
	en.wantCode(en.s3Do(http.MethodGet, "/team/docs/c.txt", dk.AccessKey, dk.SecretKey, "", nil), http.StatusOK)

	// 收回 dev 的直接授权：名下超出权限的密钥随之停用。
	en.do(http.MethodPut, users+id(dev.ID), tok, map[string]any{"role": "user", "grants": []grantMap{}}).want(t, http.StatusOK, nil)
	if k, err := en.e.Meta.GetKey(context.Background(), dk.AccessKey); err != nil || k.Enabled {
		t.Fatalf("收回授权后密钥应被停用：%+v %v", k, err)
	}

	// 不能改自己的角色；超级管理员可以停用别的超级管理员，但谁都不能停用自己。
	en.do(http.MethodPut, "/api/v1/users/1", tok, map[string]any{"role": "user"}).want(t, http.StatusBadRequest, nil)
	var root2 store.Admin
	en.do(http.MethodPost, users, tok, map[string]any{"userName": "root2", "password": "root2-pass", "role": "super_admin"}).want(t, http.StatusOK, &root2)
	en.do(http.MethodGet, groups, tok, nil).want(t, http.StatusOK, nil)
	r2 := en.changePassword(en.login("root2", "root2-pass").AccessToken, "root2-pass", "root2-changed").AccessToken
	en.do(http.MethodPut, "/api/v1/users/1", r2, map[string]int{"status": 0}).want(t, http.StatusOK, nil)
	en.do(http.MethodPut, users+id(root2.ID), r2, map[string]int{"status": 0}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPut, users+id(root2.ID), r2, map[string]any{"role": "user"}).want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPut, "/api/v1/users/1", r2, map[string]int{"status": 1}).want(t, http.StatusOK, nil)
	// admin 被停用过，旧会话已失效，重新登录。
	tok = en.login(rootUser, changedPass).AccessToken

	// 停用用户：会话失效，名下密钥一起停；删除用户：名下密钥一并删除。
	var eve store.Admin
	en.do(http.MethodPost, users, tok, map[string]any{
		"userName": "eve", "password": "eve-password", "role": "user",
		"grants": []grantMap{{"bucket": "secret", "perm": "readonly"}},
	}).want(t, http.StatusOK, &eve)
	e := en.changePassword(en.login("eve", "eve-password").AccessToken, "eve-password", "eve-changed")
	var ek store.AccessKey
	en.do(http.MethodPost, "/api/v1/keys", e.AccessToken, map[string]any{
		"name": "eve-key", "grants": []grantMap{{"bucket": "secret", "perm": "readonly"}},
	}).want(t, http.StatusOK, &ek)
	en.do(http.MethodPut, users+id(dev.ID), tok, map[string]int{"status": 0}).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/auth/profile", dt, nil).want(t, http.StatusUnauthorized, nil)
	en.do(http.MethodPut, users+id(eve.ID), tok, map[string]int{"status": 0}).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/auth/profile", e.AccessToken, nil).want(t, http.StatusUnauthorized, nil)
	if k, err := en.e.Meta.GetKey(context.Background(), ek.AccessKey); err != nil || k.Enabled {
		t.Fatalf("停用用户后其密钥应被停用：%+v %v", k, err)
	}
	en.do(http.MethodDelete, users+id(eve.ID), tok, nil).want(t, http.StatusOK, nil)
	if _, err := en.e.Meta.GetKey(context.Background(), ek.AccessKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("删除用户后其密钥应被删除：%v", err)
	}
	// 只靠用户组拿到权限的人：组删掉以后，他的密钥跟着失效。
	var frank store.Admin
	en.do(http.MethodPost, users, tok, map[string]any{
		"userName": "frank", "password": "frank-password", "role": "user",
	}).want(t, http.StatusOK, &frank)
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "viewers", "grants": []grantMap{{"bucket": "secret", "prefix": "public/", "perm": "readonly"}}, "memberIds": []int64{dev.ID, frank.ID},
	}).want(t, http.StatusOK, nil)
	f := en.changePassword(en.login("frank", "frank-password").AccessToken, "frank-password", "frank-changed")
	var fk store.AccessKey
	en.do(http.MethodPost, "/api/v1/keys", f.AccessToken, map[string]any{
		"name": "frank-key", "grants": []grantMap{{"bucket": "secret", "prefix": "public/", "perm": "readonly"}},
	}).want(t, http.StatusOK, &fk)
	// 把 frank 移出用户组：他名下只靠这个组拿到权限的密钥要跟着停掉。
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "viewers", "grants": []grantMap{{"bucket": "secret", "prefix": "public/", "perm": "readonly"}}, "memberIds": []int64{dev.ID},
	}).want(t, http.StatusOK, nil)
	if k, err := en.e.Meta.GetKey(context.Background(), fk.AccessKey); err != nil || k.Enabled {
		t.Fatalf("被移出用户组后密钥应被停用：%+v %v", k, err)
	}
	// 不传成员表示不改成员，只改说明。
	var g3 store.UserGroup
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "viewers", "description": "只读", "grants": []grantMap{{"bucket": "secret", "prefix": "public/", "perm": "readonly"}},
	}).want(t, http.StatusOK, &g3)
	if len(g3.MemberIDs) != 1 || g3.MemberIDs[0] != dev.ID || g3.Description != "只读" {
		t.Fatalf("不传成员时不应改动成员：%+v", g3)
	}
	// frank 重新入组，密钥手动恢复，接着验证删组。
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "viewers", "grants": []grantMap{{"bucket": "secret", "prefix": "public/", "perm": "readonly"}}, "memberIds": []int64{dev.ID, frank.ID, frank.ID},
	}).want(t, http.StatusOK, &g3)
	if len(g3.MemberIDs) != 2 {
		t.Fatalf("重复的成员应只算一个：%+v", g3)
	}
	en.do(http.MethodPut, "/api/v1/keys/"+fk.AccessKey, tok, map[string]any{"enabled": true}).want(t, http.StatusOK, nil)
	en.do(http.MethodDelete, groups+id(g.ID), tok, nil).want(t, http.StatusOK, nil)
	if k, err := en.e.Meta.GetKey(context.Background(), fk.AccessKey); err != nil || k.Enabled {
		t.Fatalf("删除用户组后只靠该组授权的密钥应被停用：%+v %v", k, err)
	}
	en.do(http.MethodGet, "/api/v1/buckets", dt, nil).want(t, http.StatusUnauthorized, nil)
}

// 用户组的界面限制：勾了的操作，成员在控制台里做不了（接口 403），没勾的照常；
// 限制是所属各组的并集；它只管控制台，成员名下的密钥走 S3 接口不受影响。
func TestGroupRestrictions(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	const base, groups = "/api/v1/buckets/team", "/api/v1/groups"
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "team"}).want(t, http.StatusOK, nil)
	en.upload(tok, "team", "a.txt", "a.txt", []byte("hello"), "text/plain").want(t, http.StatusOK, nil)

	// dev 自己没有任何授权，权限全来自用户组。
	var dev store.Admin
	en.do(http.MethodPost, "/api/v1/users", tok, map[string]any{
		"userName": "dev", "password": "dev-password", "role": "user",
	}).want(t, http.StatusOK, &dev)

	// 有不认识的限制项就整份拒掉，组不会建出来。
	en.do(http.MethodPost, groups, tok, map[string]any{
		"name": "careful", "memberIds": []int64{dev.ID}, "restrictions": []string{RestrictDelete, "format-disk"},
	}).want(t, http.StatusBadRequest, nil)

	var g store.UserGroup
	en.do(http.MethodPost, groups, tok, map[string]any{
		"name": "careful", "memberIds": []int64{dev.ID},
		"grants":       []grantMap{{"bucket": "team", "perm": "readwrite"}},
		"restrictions": []string{RestrictShare, RestrictDelete, RestrictDelete},
	}).want(t, http.StatusOK, &g)
	// 去重，按固定顺序排好，并且落了库。
	if len(g.Restrictions) != 2 || g.Restrictions[0] != RestrictDelete || g.Restrictions[1] != RestrictShare {
		t.Fatalf("用户组的限制项不对：%+v", g.Restrictions)
	}
	if saved, err := en.e.Meta.GetGroup(context.Background(), g.ID); err != nil || len(saved.Restrictions) != 2 {
		t.Fatalf("限制项应落库：%+v %v", saved, err)
	}

	d := en.changePassword(en.login("dev", "dev-password").AccessToken, "dev-password", "dev-changed")
	dt := d.AccessToken
	// 登录和个人资料里带出生效的限制，前端靠它决定画不画按钮。
	if len(d.Profile.Restrictions) != 2 || d.Profile.Restrictions[0] != RestrictDelete {
		t.Fatalf("登录结果应带出界面限制：%+v", d.Profile)
	}
	var me store.Admin
	en.do(http.MethodGet, "/api/v1/auth/profile", dt, nil).want(t, http.StatusOK, &me)
	if len(me.Restrictions) != 2 || len(me.EffectiveGrants) != 1 {
		t.Fatalf("个人资料应带出界面限制和有效授权：%+v", me)
	}

	// 关掉的是删除和分享链接；提示要说清是用户组关的。
	if got := en.do(http.MethodDelete, base+"/objects?key=a.txt", dt, nil); got.Status != http.StatusForbidden || got.Msg != "你所在的用户组不允许删除文件" {
		t.Errorf("删除应被用户组的限制拒掉：%d %q", got.Status, got.Msg)
	}
	if got := en.do(http.MethodPost, base+"/objects/delete", dt, map[string][]string{"keys": {"a.txt"}}); got.Status != http.StatusForbidden || got.Msg != "你所在的用户组不允许删除文件" {
		t.Errorf("批量删除应被用户组的限制拒掉：%d %q", got.Status, got.Msg)
	}
	if got := en.do(http.MethodPost, base+"/objects/presign", dt, map[string]string{"key": "a.txt"}); got.Status != http.StatusForbidden || got.Msg != "你所在的用户组不允许生成分享链接" {
		t.Errorf("分享链接应被用户组的限制拒掉：%d %q", got.Status, got.Msg)
	}
	req := httptest.NewRequest(http.MethodDelete, "http://console.test"+base+"/objects?key=a.txt", nil)
	req.Header.Set("Authorization", "Bearer "+dt)
	req.Header.Set("X-Lang", "en-US")
	if got := en.serve(req); got.Status != http.StatusForbidden || got.Msg != "A group you belong to doesn't allow deleting files" {
		t.Errorf("英文界面下的提示不对：%d %q", got.Status, got.Msg)
	}

	// 没关的照常：上传、新建文件夹、上传链接、复制、下载，开分片上传也行。
	en.upload(dt, "team", "b.txt", "b.txt", []byte("bb"), "text/plain").want(t, http.StatusOK, nil)
	en.do(http.MethodPost, base+"/objects/folder", dt, map[string]string{"prefix": "docs"}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, base+"/objects/presign", dt, map[string]string{"key": "a.txt", "method": "PUT"}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, base+"/objects/copy", dt, map[string]string{"sourceKey": "a.txt", "targetKey": "docs/copy.txt"}).want(t, http.StatusOK, nil)
	en.ticket(dt, "team", "a.txt")
	var up struct {
		UploadID string `json:"uploadId"`
	}
	en.do(http.MethodPost, base+"/objects/uploads", dt, map[string]string{"key": "big.bin"}).want(t, http.StatusOK, &up)
	uploadBase := base + "/objects/uploads/" + up.UploadID

	// 全部关掉：只剩浏览、下载，别的写操作一律 403。成员不传表示不改。
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "careful", "grants": []grantMap{{"bucket": "team", "perm": "readwrite"}},
		"restrictions": restrictionOrder,
	}).want(t, http.StatusOK, &g)
	if len(g.Restrictions) != len(restrictionOrder) || len(g.MemberIDs) != 1 {
		t.Fatalf("限制项应整体替换、成员不变：%+v", g)
	}
	en.upload(dt, "team", "c.txt", "c.txt", []byte("cc"), "text/plain").want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, base+"/objects/folder", dt, map[string]string{"prefix": "x"}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, base+"/objects/presign", dt, map[string]string{"key": "a.txt"}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, base+"/objects/presign", dt, map[string]string{"key": "a.txt", "method": "PUT"}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, base+"/objects/copy", dt, map[string]string{"sourceKey": "a.txt", "targetKey": "e.txt"}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodDelete, base+"/objects?key=b.txt", dt, nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, base+"/objects/uploads", dt, map[string]string{"key": "big2.bin"}).want(t, http.StatusForbidden, nil)
	// 限制之前开的那次分片上传也传不动了。
	en.putPart(dt, uploadBase, 1, []byte("part"), nil).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, uploadBase+"/complete", dt, nil).want(t, http.StatusForbidden, nil)
	// 读不受影响：a.txt 还在，列表、下载凭证照常。
	var page objectPageVO
	en.do(http.MethodGet, base+"/objects", dt, nil).want(t, http.StatusOK, &page)
	if len(page.Objects) != 2 || page.Objects[0].Key != "a.txt" || len(page.Prefixes) != 1 {
		t.Fatalf("被拒的操作不应改动文件：%+v", page)
	}
	en.ticket(dt, "team", "a.txt")

	// 改用户组时不带限制项：限制保持不变。传空列表才是清空。
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "careful", "description": "改名", "grants": []grantMap{{"bucket": "team", "perm": "readwrite"}},
	}).want(t, http.StatusOK, &g)
	if len(g.Restrictions) != len(restrictionOrder) || g.Description != "改名" {
		t.Fatalf("不传限制项时不应改动限制：%+v", g)
	}
	en.do(http.MethodPut, groups+id(g.ID), tok, map[string]any{
		"name": "careful", "grants": []grantMap{{"bucket": "team", "perm": "readwrite"}}, "restrictions": []string{},
	}).want(t, http.StatusOK, &g)
	if len(g.Restrictions) != 0 {
		t.Fatalf("空列表应清空限制：%+v", g.Restrictions)
	}
	en.do(http.MethodDelete, base+"/objects?key=b.txt", dt, nil).want(t, http.StatusOK, nil)

	// 在好几个组里：限制取并集，只要有一个组关了就是关的。
	en.do(http.MethodPost, groups, tok, map[string]any{
		"name": "no-upload", "memberIds": []int64{dev.ID}, "restrictions": []string{RestrictUpload},
	}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, groups, tok, map[string]any{
		"name": "no-copy", "memberIds": []int64{dev.ID}, "restrictions": []string{RestrictCopy},
	}).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/auth/profile", dt, nil).want(t, http.StatusOK, &me)
	if len(me.Restrictions) != 2 || me.Restrictions[0] != RestrictUpload || me.Restrictions[1] != RestrictCopy {
		t.Fatalf("限制应是所属各组的并集：%+v", me.Restrictions)
	}
	en.upload(dt, "team", "d.txt", "d.txt", []byte("dd"), "text/plain").want(t, http.StatusForbidden, nil)
	en.do(http.MethodPost, base+"/objects/copy", dt, map[string]string{"sourceKey": "a.txt", "targetKey": "f.txt"}).want(t, http.StatusForbidden, nil)

	// 限制只管控制台：dev 照常能给自己签一把读写的密钥，用它走 S3 接口上传、删除都不受限制。
	var dk store.AccessKey
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "dev-key", "grants": []grantMap{{"bucket": "team", "perm": "readwrite"}},
	}).want(t, http.StatusOK, &dk)
	en.wantCode(en.s3Do(http.MethodPut, "/team/c.txt", dk.AccessKey, dk.SecretKey, "cc", nil), http.StatusOK)
	en.wantCode(en.s3Do(http.MethodDelete, "/team/c.txt", dk.AccessKey, dk.SecretKey, "", nil), http.StatusNoContent)

	// 超级管理员不在用户组里，做什么都不受限制。
	en.do(http.MethodDelete, base+"/objects?key=a.txt", tok, nil).want(t, http.StatusOK, nil)
}

// 看不全整个桶的人拿不到整个桶的用量：桶详情、存储桶列表、概览都只统计他有权限查看的那几条路径。
func TestScopedBucketUsage(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	for _, name := range []string{"mixed", "open"} {
		en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": name}).want(t, http.StatusOK, nil)
	}
	// mixed：docs/ 下 2 个共 10 字节，private/ 下 1 个 100 字节；open 下 1 个 5 字节。
	en.upload(tok, "mixed", "docs/a.txt", "a.txt", []byte("aaaaa"), "text/plain").want(t, http.StatusOK, nil)
	en.upload(tok, "mixed", "docs/2026/b.txt", "b.txt", []byte("bbbbb"), "text/plain").want(t, http.StatusOK, nil)
	en.upload(tok, "mixed", "private/secret.bin", "s.bin", bytes.Repeat([]byte("x"), 100), "application/octet-stream").want(t, http.StatusOK, nil)
	en.upload(tok, "open", "readme.txt", "r.txt", []byte("hello"), "text/plain").want(t, http.StatusOK, nil)

	// 超级管理员：全桶的数字，不带 partial。
	var detail bucketVO
	en.do(http.MethodGet, "/api/v1/buckets/mixed", tok, nil).want(t, http.StatusOK, &detail)
	if detail.Objects != 3 || detail.Size != 110 || detail.Partial {
		t.Fatalf("超级管理员应看到整个桶的用量：%+v", detail)
	}
	var ov overviewVO
	en.do(http.MethodGet, "/api/v1/overview", tok, nil).want(t, http.StatusOK, &ov)
	if ov.ObjectCount != 4 || ov.UsedBytes != 115 {
		t.Fatalf("超级管理员的概览不对：%+v", ov)
	}

	// dev 只有 mixed 桶 docs/ 的授权；另给一条叠在里面的 docs/2026/，不能重复算。
	var dev store.Admin
	en.do(http.MethodPost, "/api/v1/users", tok, map[string]any{
		"userName": "dev", "password": "dev-password", "role": "user",
		"grants": []grantMap{
			{"bucket": "mixed", "prefix": "docs/2026/", "perm": "readonly"},
			{"bucket": "mixed", "prefix": "docs/", "perm": "readwrite"},
		},
	}).want(t, http.StatusOK, &dev)
	dt := en.changePassword(en.login("dev", "dev-password").AccessToken, "dev-password", "dev-changed").AccessToken

	en.do(http.MethodGet, "/api/v1/buckets/mixed", dt, nil).want(t, http.StatusOK, &detail)
	if detail.Objects != 2 || detail.Size != 10 || !detail.Partial {
		t.Fatalf("只看得到 docs/ 的人，桶详情只应统计 docs/ 下的对象：%+v", detail)
	}
	var rows []bucketVO
	en.do(http.MethodGet, "/api/v1/buckets", dt, nil).want(t, http.StatusOK, &rows)
	if len(rows) != 1 || rows[0].Name != "mixed" || rows[0].Objects != 2 || rows[0].Size != 10 || !rows[0].Partial {
		t.Fatalf("存储桶列表的用量应只统计看得到的部分：%+v", rows)
	}
	en.do(http.MethodGet, "/api/v1/overview", dt, nil).want(t, http.StatusOK, &ov)
	if ov.BucketCount != 1 || ov.ObjectCount != 2 || ov.UsedBytes != 10 || len(ov.BucketDist) != 1 || !ov.BucketDist[0].Partial {
		t.Fatalf("概览应只统计看得到的部分：%+v", ov)
	}

	// 能读整个桶的普通用户：数字和超级管理员一样，不带 partial。
	var eve store.Admin
	en.do(http.MethodPost, "/api/v1/users", tok, map[string]any{
		"userName": "eve", "password": "eve-password", "role": "user",
		"grants": []grantMap{{"bucket": "*", "perm": "readonly"}},
	}).want(t, http.StatusOK, &eve)
	et := en.changePassword(en.login("eve", "eve-password").AccessToken, "eve-password", "eve-changed").AccessToken
	en.do(http.MethodGet, "/api/v1/buckets/mixed", et, nil).want(t, http.StatusOK, &detail)
	if detail.Objects != 3 || detail.Size != 110 || detail.Partial {
		t.Fatalf("能读整个桶的人应看到整个桶的用量：%+v", detail)
	}
	en.do(http.MethodGet, "/api/v1/overview", et, nil).want(t, http.StatusOK, &ov)
	if ov.ObjectCount != 4 || ov.UsedBytes != 115 || ov.BucketDist[0].Partial || ov.BucketDist[1].Partial {
		t.Fatalf("能读整个桶的人的概览不对：%+v", ov)
	}
}

func TestBucketQuota(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]any{"name": "quota", "quotaBytes": 10}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]any{"name": "bad", "quotaBytes": -1}).want(t, http.StatusBadRequest, nil)

	var b bucketVO
	en.do(http.MethodGet, "/api/v1/buckets/quota", tok, nil).want(t, http.StatusOK, &b)
	if b.QuotaBytes != 10 {
		t.Fatalf("配额没存上：%+v", b)
	}
	// 桶的列表里也带着配额：「存储桶」页靠它显示配额和已用比例。
	var list []bucketVO
	en.do(http.MethodGet, "/api/v1/buckets", tok, nil).want(t, http.StatusOK, &list)
	if len(list) != 1 || list[0].QuotaBytes != 10 {
		t.Fatalf("列表里的配额不对：%+v", list)
	}
	en.upload(tok, "quota", "a.txt", "a.txt", []byte("1234"), "").want(t, http.StatusOK, nil)
	en.upload(tok, "quota", "b.txt", "b.txt", []byte("1234"), "").want(t, http.StatusOK, nil)
	r := en.upload(tok, "quota", "c.txt", "c.txt", []byte("123"), "")
	r.want(t, http.StatusForbidden, nil)
	if r.Msg != "存储桶容量不足：已用 8B，配额 10B，这次还要多占 3B" {
		t.Fatalf("配额提示应带上数字：%q", r.Msg)
	}
	// 覆盖同名对象按差值计：同样大小或更小可以，变大超过配额不行。
	en.upload(tok, "quota", "a.txt", "a.txt", []byte("4321"), "").want(t, http.StatusOK, nil)
	en.upload(tok, "quota", "a.txt", "a.txt", []byte("12345678"), "").want(t, http.StatusForbidden, nil)
	// 复制受配额约束；删除后腾出空间就能复制了。
	en.do(http.MethodPost, "/api/v1/buckets/quota/objects/copy", tok, map[string]string{"sourceKey": "a.txt", "targetKey": "copy.txt"}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodDelete, "/api/v1/buckets/quota/objects?key=b.txt", tok, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, "/api/v1/buckets/quota/objects/copy", tok, map[string]string{"sourceKey": "a.txt", "targetKey": "copy.txt"}).want(t, http.StatusOK, nil)
	// 超出配额的对象不会被登记。
	if n, err := en.e.Meta.CountObjects(context.Background(), "quota", ""); err != nil || n != 2 {
		t.Fatalf("配额内的对象数不对：%d %v", n, err)
	}
	// 调大配额、放开配额（0）后又能写了。
	en.upload(tok, "quota", "big.bin", "big.bin", []byte("12345678901"), "").want(t, http.StatusForbidden, nil)
	en.do(http.MethodPut, "/api/v1/buckets/quota", tok, map[string]any{"quotaBytes": 0}).want(t, http.StatusOK, nil)
	en.upload(tok, "quota", "big.bin", "big.bin", []byte("12345678901"), "").want(t, http.StatusOK, nil)
	// S3 接口上的配额错误码。
	var k store.AccessKey
	en.do(http.MethodPost, "/api/v1/keys", tok, map[string]any{"name": "k", "grants": []grantMap{{"bucket": "*", "perm": "readwrite"}}}).want(t, http.StatusOK, &k)
	en.do(http.MethodPut, "/api/v1/buckets/quota", tok, map[string]any{"quotaBytes": 20}).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/buckets", tok, nil).want(t, http.StatusOK, &list)
	if len(list) != 1 || list[0].QuotaBytes != 20 {
		t.Fatalf("改过配额之后列表里还是旧值：%+v", list)
	}
	body := "this is a long enough body to overflow the quota"
	w := en.s3Do(http.MethodPut, "/quota/overflow.bin", k.AccessKey, k.SecretKey, body, nil)
	en.wantCode(w, http.StatusForbidden)
	if !strings.Contains(w.Body.String(), "QuotaExceeded") || !strings.Contains(w.Body.String(), "used 19 of 20 bytes, this write adds 48 bytes") {
		t.Fatalf("S3 配额错误码或数字不对：%s", w.Body.String())
	}
}

// ---------------------------------------------------------------- 控制台的分片上传

func TestConsoleMultipartUpload(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "videos"}).want(t, http.StatusOK, nil)

	// 桶不存在。
	en.do(http.MethodPost, "/api/v1/buckets/nope/objects/uploads", tok, map[string]string{"key": "big.bin"}).want(t, http.StatusNotFound, nil)

	var init struct {
		UploadID string `json:"uploadId"`
	}
	en.do(http.MethodPost, "/api/v1/buckets/videos/objects/uploads", tok, map[string]string{"key": "/clips/big.bin", "contentType": "application/octet-stream"}).
		want(t, http.StatusOK, &init)
	if init.UploadID == "" {
		t.Fatal("没有返回 uploadId")
	}
	base := "/api/v1/buckets/videos/objects/uploads/" + init.UploadID

	p1 := bytes.Repeat([]byte("a"), store.MinPartSize+1)
	p2 := bytes.Repeat([]byte("b"), 1024)
	var part, part2 store.Part
	en.putPart(tok, base, 1, p1, nil).want(t, http.StatusOK, &part)
	en.putPart(tok, base, 2, p2, nil).want(t, http.StatusOK, &part2)
	sum := md5.Sum(p2)
	if part2.ETag != hex.EncodeToString(sum[:]) || part2.Size != int64(len(p2)) {
		t.Fatalf("分片结果不对：%+v", part2)
	}
	// 片号不合规、校验值对不上，都拒掉。
	en.putPart(tok, base, 0, p2, nil).want(t, http.StatusBadRequest, nil)
	en.putPart(tok, base, store.MaxParts+1, p2, nil).want(t, http.StatusBadRequest, nil)
	en.putPart(tok, base, 3, p2, bytes.Repeat([]byte{9}, md5.Size)).want(t, http.StatusBadRequest, nil)
	en.putPart(tok, "/api/v1/buckets/videos/objects/uploads/"+strings.Repeat("0", 32), 1, p2, nil).want(t, http.StatusNotFound, nil)

	// 进度：断点续传靠它。
	var prog struct {
		Upload store.Upload `json:"upload"`
		Parts  []store.Part `json:"parts"`
	}
	en.do(http.MethodGet, base, tok, nil).want(t, http.StatusOK, &prog)
	if prog.Upload.Key != "clips/big.bin" || prog.Upload.Bucket != "videos" || len(prog.Parts) != 2 {
		t.Fatalf("上传进度不对：%+v", prog)
	}
	// 换一个桶看同一个任务：看不到。
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "other"}).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/buckets/other/objects/uploads/"+init.UploadID, tok, nil).want(t, http.StatusNotFound, nil)

	// 合并：显式给清单时，分片标识对不上就拒。
	en.do(http.MethodPost, base+"/complete", tok, map[string]any{"parts": []map[string]any{{"partNumber": 1, "etag": "deadbeef"}}}).
		want(t, http.StatusBadRequest, nil)
	var o store.Object
	en.do(http.MethodPost, base+"/complete", tok, map[string]any{"parts": []map[string]any{
		{"partNumber": 1, "etag": part.ETag}, {"partNumber": 2, "etag": `"` + part2.ETag + `"`},
	}}).want(t, http.StatusOK, &o)
	if o.Key != "clips/big.bin" || o.Size != int64(len(p1)+len(p2)) || !strings.HasSuffix(o.ETag, "-2") {
		t.Fatalf("合并结果不对：%+v", o)
	}
	want := append(append([]byte{}, p1...), p2...)
	if w := en.download("videos", "clips/big.bin", en.ticket(tok, "videos", "clips/big.bin"), ""); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("合并后的内容和传上去的不一致：%d（%d 字节，应为 %d）", w.Code, w.Body.Len(), len(want))
	}
	// 合并后这个任务就结束了。
	en.do(http.MethodGet, base, tok, nil).want(t, http.StatusNotFound, nil)

	// 放弃：传过的分片一并清掉。
	en.do(http.MethodPost, "/api/v1/buckets/videos/objects/uploads", tok, map[string]string{"key": "clips/discard.bin"}).
		want(t, http.StatusOK, &init)
	base = "/api/v1/buckets/videos/objects/uploads/" + init.UploadID
	en.putPart(tok, base, 1, p1, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodDelete, base, tok, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, base, tok, nil).want(t, http.StatusNotFound, nil)

	// 不传分片清单：按已上传的全部分片、以片号顺序合并。
	en.do(http.MethodPost, "/api/v1/buckets/videos/objects/uploads", tok, map[string]string{"key": "clips/auto.bin"}).want(t, http.StatusOK, &init)
	base = "/api/v1/buckets/videos/objects/uploads/" + init.UploadID
	en.putPart(tok, base, 2, p2, nil).want(t, http.StatusOK, nil)
	en.putPart(tok, base, 1, p1, nil).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, base+"/complete", tok, nil).want(t, http.StatusOK, &o)
	if o.Size != int64(len(p1)+len(p2)) {
		t.Fatalf("按片号合并的结果不对：%+v", o)
	}
	// 一个分片都没传就合并：拒。
	en.do(http.MethodPost, "/api/v1/buckets/videos/objects/uploads", tok, map[string]string{"key": "clips/empty.bin"}).want(t, http.StatusOK, &init)
	en.do(http.MethodPost, "/api/v1/buckets/videos/objects/uploads/"+init.UploadID+"/complete", tok, nil).want(t, http.StatusBadRequest, nil)
}

// ---------------------------------------------------------------- 边界与防护

func TestRequestLimitsAndHeaders(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()

	// 请求体超过上限：回 413，而不是把内存吃光。内容得是「合法到超过上限为止」的 JSON——
	// 一开头就不合法的话，解析器在读满上限之前就报格式错误了，测不到上限。
	en.do(http.MethodPost, "/api/v1/buckets", tok, `"`+strings.Repeat("a", maxJSONSize+1)).want(t, http.StatusRequestEntityTooLarge, nil)
	// JSON 格式不对、字段不合规：400。
	en.do(http.MethodPost, "/api/v1/buckets", tok, "{not json").want(t, http.StatusBadRequest, nil)
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]any{"name": 123}).want(t, http.StatusBadRequest, nil)
	// 上传没带文件：400。
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "box"}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, "/api/v1/buckets/box/objects/upload", tok, map[string]string{"key": "x"}).want(t, http.StatusBadRequest, nil)

	// 管理接口的响应带安全头，并且不缓存。
	w := en.serveRaw(authorized(en, http.MethodGet, "/api/v1/overview", tok))
	for h, want := range map[string]string{
		"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "same-origin", "Cache-Control": "no-store",
	} {
		if got := w.Header().Get(h); got != want {
			t.Errorf("%s 应当是 %q，实际 %q", h, want, got)
		}
	}
	// 不存在的接口、方法不对：统一格式的 404，不会落到控制台页面上。
	en.do(http.MethodGet, "/api/v1/nope", tok, nil).want(t, http.StatusNotFound, nil)
	en.do(http.MethodDelete, "/api/v1/overview", tok, nil).want(t, http.StatusNotFound, nil)

	// 存活检查和就绪检查都不需要登录。
	for _, p := range []string{"/healthz", "/readyz"} {
		if w := en.serveRaw(httptest.NewRequest(http.MethodGet, p, nil)); w.Code != 200 || w.Body.String() != "ok\n" {
			t.Fatalf("%s 不对：%d %q", p, w.Code, w.Body.String())
		}
	}
	// 其余路径交给控制台页面（前端路由）。
	if w := en.serveRaw(httptest.NewRequest(http.MethodGet, "/buckets/photos", nil)); w.Code != http.StatusTeapot {
		t.Fatalf("非接口路径应当交给控制台页面，实际 %d", w.Code)
	}

	// 数据口上没有管理接口：同样的路径打过去，得到的绝不是管理接口的 JSON。
	for _, p := range []string{"/", "/api/v1/overview", "/api/v1/keys"} {
		if w := en.s3DoAnon(http.MethodGet, "http://s3.test"+p); strings.Contains(w.Body.String(), `"code"`) {
			t.Fatalf("数据口上漏出了管理接口：%s → %s", p, w.Body.String())
		}
	}
}

func authorized(en *env, method, path, token string) *http.Request {
	req := httptest.NewRequest(method, "http://console.test"+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestPresignKeyStaysOutOfLogs(t *testing.T) {
	// 访问密钥的私钥和用户的密码不进操作记录：记录里只放名称和授权范围。
	en := newEnv(t)
	tok := en.signIn()
	var k keyVO
	en.do(http.MethodPost, "/api/v1/keys", tok, map[string]any{"name": "web", "grants": []grantIn{{Bucket: "photos", Perm: "readonly"}}}).
		want(t, http.StatusOK, &k)
	next := en.changePassword(tok, changedPass, "third-password-1")
	var page pageVO
	en.do(http.MethodGet, "/api/v1/logs/ops", next.AccessToken, nil).want(t, http.StatusOK, &page)
	for _, secret := range []string{k.SecretKey, changedPass, "third-password-1", en.rootPass} {
		if strings.Contains(string(page.Rows), secret) {
			t.Fatalf("操作记录里不该出现密钥或密码：%q", secret)
		}
	}
}

// 控制台「分区」「卷」两个页签读的就是这两个接口：分区第一行是根分区，卷表里要有本机这一份的长度。
func TestClusterShardAndVolumeTables(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]any{"name": "tabs"}).want(t, http.StatusOK, nil)
	en.upload(tok, "tabs", "big.bin", "big.bin", []byte(strings.Repeat("x", 200<<10)), "application/octet-stream").want(t, http.StatusOK, nil)

	var shards struct {
		Shards []store.ShardView `json:"shards"`
	}
	en.do(http.MethodGet, "/api/v1/cluster/shards", tok, nil).want(t, http.StatusOK, &shards)
	if len(shards.Shards) != 2 {
		t.Fatalf("应该有根分区和一个对象分区：%+v", shards.Shards)
	}
	root, obj := shards.Shards[0], shards.Shards[1]
	if root.ID != "root" || root.Kind != "root" || !root.Here || root.Leader != en.e.NodeID() ||
		len(root.Replicas) != 1 || root.Voters != 1 || root.Applied == 0 {
		t.Fatalf("根分区那一行不对：%+v", root)
	}
	if obj.Kind != "object" || !obj.Here || obj.Leader != en.e.NodeID() || len(obj.Replicas) != 1 {
		t.Fatalf("对象分区那一行不对：%+v", obj)
	}

	var volumes struct {
		Volumes []store.VolumeView `json:"volumes"`
	}
	en.do(http.MethodGet, "/api/v1/cluster/volumes", tok, nil).want(t, http.StatusOK, &volumes)
	if len(volumes.Volumes) != 1 {
		t.Fatalf("应该有一个卷：%+v", volumes.Volumes)
	}
	if v := volumes.Volumes[0]; !v.Here || v.Length <= 64<<10 || v.Primary != en.e.NodeID() || v.State != "open" || len(v.Replicas) != 1 {
		t.Fatalf("卷那一行不对：%+v", v)
	}

	// 两个接口都只给超级管理员
	en.do(http.MethodGet, "/api/v1/cluster/shards", "not-a-token", nil).want(t, http.StatusUnauthorized, nil)
	en.do(http.MethodGet, "/api/v1/cluster/volumes", "not-a-token", nil).want(t, http.StatusUnauthorized, nil)
}
