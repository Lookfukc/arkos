package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/config"
	"gitee.com/xie-fanlei/arkos/internal/s3"
)

func newTestApp(t *testing.T) (*app, *config.Config) {
	t.Helper()
	cfg := &config.Config{
		DataDir: t.TempDir(), Address: "127.0.0.1:0", ConsoleAddress: "127.0.0.1:0",
		Region: "us-east-1", AdminUser: "admin", AccessTTL: time.Hour, RefreshTTL: 24 * time.Hour,
	}
	// 只在测试失败时才会看到这里的输出，所以把服务端的内部错误直接打到 stderr，方便定位。
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	a, err := newApp(context.Background(), cfg, "test", log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.stop)
	return a, cfg
}

func send(t *testing.T, req *http.Request) (int, string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// api 调管理接口：body 为空表示不带请求体，token 为空表示不登录。
func api(t *testing.T, base, method, path, token string, body any) (int, map[string]json.RawMessage) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	status, text := send(t, req)
	var env map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &env); err != nil {
		t.Fatalf("%s %s：管理接口的响应不是 JSON（%d）：%s", method, path, status, text)
	}
	return status, env
}

// signIn 登录并完成首次改密码，返回能正常使用的访问令牌。
func signIn(t *testing.T, base, user, password string) string {
	t.Helper()
	status, env := api(t, base, http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": user, "password": password})
	if status != http.StatusOK {
		t.Fatalf("登录失败（%d）：%s", status, env["msg"])
	}
	var vo struct {
		AccessToken   string `json:"accessToken"`
		MustChangePwd bool   `json:"mustChangePwd"`
	}
	if err := json.Unmarshal(env["data"], &vo); err != nil {
		t.Fatal(err)
	}
	if !vo.MustChangePwd {
		return vo.AccessToken
	}
	status, env = api(t, base, http.MethodPut, "/api/v1/auth/password", vo.AccessToken,
		map[string]string{"oldPassword": password, "newPassword": password + "-changed"})
	if status != http.StatusOK {
		t.Fatalf("改初始密码失败（%d）：%s", status, env["msg"])
	}
	if err := json.Unmarshal(env["data"], &vo); err != nil {
		t.Fatal(err)
	}
	return vo.AccessToken
}

func sha256Hex(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }

// TestPortsAreSeparated 是这个项目存在的理由：从数据口的地址打不开控制台和管理接口，
// 反过来管理口上也没有 S3 接口。用的是和 main 完全相同的装配，走真实的 HTTP。
func TestPortsAreSeparated(t *testing.T) {
	a, _ := newTestApp(t)
	if len(a.password) < 16 {
		t.Fatalf("没给初始密码时应当生成一个够长的随机密码：%q", a.password)
	}

	data := httptest.NewServer(a.data)
	defer data.Close()
	console := httptest.NewServer(a.console)
	defer console.Close()

	token := signIn(t, console.URL, "admin", a.password)

	// 管理口：带上令牌进得了管理接口。
	status, env := api(t, console.URL, http.MethodGet, "/api/v1/overview", token, nil)
	if status != http.StatusOK || !strings.Contains(string(env["data"]), `"bucketCount":0`) {
		t.Fatalf("管理口上的概览接口不正常（%d）：%s", status, env["data"])
	}

	// 数据口：健康检查可用。
	if status, body := send(t, mustRequest(t, http.MethodGet, data.URL+"/healthz", "")); status != 200 || body != "ok\n" {
		t.Fatalf("数据口的健康检查不正常（%d）：%q", status, body)
	}
	// 数据口：把控制台和管理的路径原样打过去——带不带令牌、GET 还是 POST——
	// 得到的都只能是 S3 的回答，绝不能出现管理接口的 JSON 或控制台的页面。
	for _, p := range []string{"/", "/api/v1/overview", "/api/v1/keys", "/api/v1/logs/logins", "/api/v1/auth/login", "/console", "/login"} {
		for _, tok := range []string{"", token} {
			for _, m := range []string{http.MethodGet, http.MethodPost} {
				req := mustRequest(t, m, data.URL+p, `{}`)
				if tok != "" {
					req.Header.Set("Authorization", "Bearer "+tok)
				}
				status, body := send(t, req)
				if strings.Contains(body, `"code"`) || strings.Contains(strings.ToLower(body), "<!doctype html") {
					t.Fatalf("数据口上漏出了管理口的内容：%s %s（令牌=%t，%d）：%s", m, p, tok != "", status, body)
				}
			}
		}
	}

	// 管理口：S3 的请求打过来，得到的不会是 S3 的回答——要么是控制台页面，
	// 要么（前端还没构建时）是一句说明，唯独没有 S3 的 XML。
	ak, sk := "AKIDTEST", "test-secret"
	status, body := send(t, signed(t, http.MethodGet, console.URL+"/", "", ak, sk, nil))
	if strings.Contains(body, "ListAllMyBucketsResult") || strings.HasPrefix(strings.TrimSpace(body), "<?xml") {
		t.Fatalf("管理口上不该有 S3 接口（%d）：%s", status, body)
	}
}

// TestShareLinkAcrossPorts 走一遍把两个口连起来的唯一一条线：
// 控制台生成分享链接，链接在数据口上生效；控制台的内部身份除了签链接以外什么都做不了。
func TestShareLinkAcrossPorts(t *testing.T) {
	a, cfg := newTestApp(t)
	data := httptest.NewServer(a.data)
	defer data.Close()
	console := httptest.NewServer(a.console)
	defer console.Close()
	cfg.PublicURL = data.URL // 没配 ARKOS_PUBLIC_URL 时按请求推断；测试里直接指定，免得推断出 0 端口

	token := signIn(t, console.URL, "admin", a.password)
	if status, env := api(t, console.URL, http.MethodPost, "/api/v1/buckets", token, map[string]string{"name": "share"}); status != 200 {
		t.Fatalf("建桶失败（%d）：%s", status, env["msg"])
	}

	// 程序用自己的密钥经 S3 接口传一个私有对象。
	status, env := api(t, console.URL, http.MethodPost, "/api/v1/keys", token, map[string]any{
		"name": "app", "grants": []map[string]string{{"bucket": "share", "perm": "readwrite"}},
	})
	var key struct {
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
	}
	if err := json.Unmarshal(env["data"], &key); err != nil {
		t.Fatal(err)
	}
	if status != 200 || key.AccessKey == "" || key.SecretKey == "" {
		t.Fatalf("创建密钥失败（%d）：%s", status, env["msg"])
	}
	const content = "shared content"
	if status, body := send(t, signed(t, http.MethodPut, data.URL+"/share/hello.txt", content, key.AccessKey, key.SecretKey,
		map[string]string{"Content-Type": "text/plain"})); status != 200 {
		t.Fatalf("S3 上传失败（%d）：%s", status, body)
	}

	// 控制台生成分享链接，浏览器不登录、桶也不公开，照样能从数据口下载。
	status, env = api(t, console.URL, http.MethodPost, "/api/v1/buckets/share/objects/presign", token,
		map[string]any{"key": "hello.txt", "expiresIn": 600})
	var link struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(env["data"], &link); err != nil {
		t.Fatal(err)
	}
	if status != 200 || !strings.HasPrefix(link.URL, data.URL+"/share/hello.txt?") {
		t.Fatalf("分享链接不正常（%d）：%s", status, env["data"])
	}
	if status, body := send(t, mustRequest(t, http.MethodGet, link.URL, "")); status != 200 || body != content {
		t.Fatalf("分享链接在数据口上不生效（%d）：%q", status, body)
	}
	// 改掉签名就失效。
	if status, _ := send(t, mustRequest(t, http.MethodGet, link.URL[:len(link.URL)-1]+"0", "")); status == 200 {
		t.Fatal("签名被改过的链接不该还能用")
	}
}

func mustRequest(t *testing.T, method, url, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// signed 给请求签上 SigV4 签名，headers 里的头会一起签进去。
func signed(t *testing.T, method, url, body, ak, sk string, headers map[string]string) *http.Request {
	t.Helper()
	req := mustRequest(t, method, url, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	s3.Sign(req, ak, sk, "us-east-1", sha256Hex(body), time.Now())
	return req
}
