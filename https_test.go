package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/config"
	"gitee.com/xie-fanlei/arkos/internal/s3"
)

// tlsProxy 扮演 README「HTTPS 与反向代理」里那个终结 TLS 的反向代理（Nginx / Caddy）：
// 对外只收 HTTPS，转给 arkos 的明文端口时 Host 原样带上，再加两个转发头。
type tlsProxy struct {
	srv     *httptest.Server
	target  string       // arkos 的明文地址，arkos 起来之后再填
	visitor *http.Client // 把这个代理当成 example.com 来访问
}

func newTLSProxy(t *testing.T, clientIP string) *tlsProxy {
	t.Helper()
	p := &tlsProxy{}
	p.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 和 Nginx 一样：Host、Content-Length 原样带过去，请求体边收边转，不落盘。
		up, err := http.NewRequestWithContext(r.Context(), r.Method, p.target+r.URL.RequestURI(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		up.Host, up.ContentLength = r.Host, r.ContentLength
		for k, vs := range r.Header {
			up.Header[k] = vs
		}
		up.Header.Set("X-Forwarded-For", clientIP)
		up.Header.Set("X-Forwarded-Proto", "https")
		resp, err := http.DefaultClient.Do(up)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			w.Header()[k] = vs
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(p.srv.Close)
	// httptest 自带的证书就是签给 example.com 的，所以外面这一侧直接用域名访问，
	// 只是把这个域名解析到代理自己的监听地址上。
	cli := p.srv.Client()
	cli.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, p.srv.Listener.Addr().String())
	}
	p.visitor = cli
	return p
}

// base 是外面看到的地址。
func (p *tlsProxy) base() string {
	_, port, _ := net.SplitHostPort(p.srv.Listener.Addr().String())
	return "https://example.com:" + port
}

// s3Call 经数据口的代理发一个签好名的 S3 请求，返回还没读的响应。
func s3Call(t *testing.T, cli *http.Client, method, target, body, ak, sk string) *http.Response {
	t.Helper()
	req := signed(t, method, target, body, ak, sk, map[string]string{"Content-Type": "application/octet-stream"})
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// TestBehindTLSProxy 按 README「HTTPS 与反向代理」的做法部署一遍：arkos 的两个口都只在明文端口上服务，
// 外面由终结 TLS 的反向代理提供 HTTPS，ARKOS_PUBLIC_URL 填 https 地址、ARKOS_TRUST_PROXY 打开。
func TestBehindTLSProxy(t *testing.T) {
	const clientIP = "203.0.113.7"
	dataProxy, consoleProxy := newTLSProxy(t, clientIP), newTLSProxy(t, clientIP)
	dataBase, consoleBase := dataProxy.base(), consoleProxy.base()
	dcli, ccli := dataProxy.visitor, consoleProxy.visitor

	a := newTestAppWith(t, &config.Config{
		DataDir: t.TempDir(), Address: "127.0.0.1:0", ConsoleAddress: "127.0.0.1:0",
		Region: "us-east-1", AdminUser: "admin", AccessTTL: time.Hour, RefreshTTL: 24 * time.Hour,
		PublicURL: dataBase, TrustProxy: true,
	})
	data, console := httptest.NewServer(a.data), httptest.NewServer(a.console)
	t.Cleanup(data.Close)
	t.Cleanup(console.Close)
	dataProxy.target, consoleProxy.target = data.URL, console.URL

	// 控制台：经 HTTPS 登录，概览里的 S3 地址是对外的 https 地址，
	// 登录日志里记的是转发头带来的真实地址，而不是 arkos 看到的代理地址。
	token := signInBy(t, ccli, consoleBase, "admin", a.password)
	status, env := apiBy(t, ccli, consoleBase, http.MethodGet, "/api/v1/overview", token, nil)
	if status != http.StatusOK || !strings.Contains(string(env["data"]), `"s3Endpoint":"`+dataBase+`"`) {
		t.Fatalf("概览里的 S3 地址不是对外的 https 地址（%d）：%s", status, env["data"])
	}
	if status, env = apiBy(t, ccli, consoleBase, http.MethodGet, "/api/v1/logs/logins", token, nil); status != http.StatusOK || !strings.Contains(string(env["data"]), clientIP) {
		t.Fatalf("登录日志里应该记下转发头带来的 %s（%d）：%s", clientIP, status, env["data"])
	}

	if status, env := apiBy(t, ccli, consoleBase, http.MethodPost, "/api/v1/buckets", token, map[string]string{"name": "share"}); status != http.StatusOK {
		t.Fatalf("建桶失败（%d）：%s", status, env["msg"])
	}
	status, env = apiBy(t, ccli, consoleBase, http.MethodPost, "/api/v1/keys", token, map[string]any{
		"name": "app", "grants": []map[string]string{{"bucket": "share", "perm": "readwrite"}},
	})
	var key struct {
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
	}
	if err := json.Unmarshal(env["data"], &key); err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || key.AccessKey == "" || key.SecretKey == "" {
		t.Fatalf("创建密钥失败（%d）：%s", status, env["msg"])
	}

	// S3：签名里带着 Host，代理把 Host 原样带过来，验签才过得去。
	const content = "shared content"
	if status, body := sendBy(t, dcli, signed(t, http.MethodPut, dataBase+"/share/hello.txt", content, key.AccessKey, key.SecretKey,
		map[string]string{"Content-Type": "text/plain"})); status != http.StatusOK {
		t.Fatalf("经 HTTPS 上传失败（%d）：%s", status, body)
	}

	// 控制台生成的分享链接是对外的 https 地址，从数据口的代理上能下载。
	status, env = apiBy(t, ccli, consoleBase, http.MethodPost, "/api/v1/buckets/share/objects/presign", token,
		map[string]any{"key": "hello.txt", "expiresIn": 600})
	var link struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(env["data"], &link); err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || !strings.HasPrefix(link.URL, dataBase+"/share/hello.txt?") {
		t.Fatalf("分享链接不是对外的 https 地址（%d）：%s", status, env["data"])
	}
	if status, body := sendBy(t, dcli, mustRequest(t, http.MethodGet, link.URL, "")); status != http.StatusOK || body != content {
		t.Fatalf("分享链接经 HTTPS 下载不了（%d）：%q", status, body)
	}

	// 分片上传：完成后的 Location 也是对外的 https 地址，子目录里的 / 不会被编成 %2F。
	mp := dataBase + "/share/dir/a b.bin"
	resp := s3Call(t, dcli, http.MethodPost, mp+"?uploads", "", key.AccessKey, key.SecretKey)
	body, _ := io.ReadAll(resp.Body)
	var init s3.InitiateMultipartUploadResult
	if err := xml.Unmarshal(body, &init); err != nil || resp.StatusCode != http.StatusOK || init.UploadID == "" {
		t.Fatalf("创建分片上传失败（%d）：%s %v", resp.StatusCode, body, err)
	}
	uploadID := url.QueryEscape(init.UploadID)
	resp = s3Call(t, dcli, http.MethodPut, mp+"?uploadId="+uploadID+"&partNumber=1", "part one", key.AccessKey, key.SecretKey)
	_, _ = io.Copy(io.Discard, resp.Body)
	etag := resp.Header.Get("ETag")
	if resp.StatusCode != http.StatusOK || etag == "" {
		t.Fatalf("上传分片失败（%d）：%s", resp.StatusCode, etag)
	}
	resp = s3Call(t, dcli, http.MethodPost, mp+"?uploadId="+uploadID,
		`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>`+etag+`</ETag></Part></CompleteMultipartUpload>`,
		key.AccessKey, key.SecretKey)
	body, _ = io.ReadAll(resp.Body)
	var done s3.CompleteMultipartUploadResult
	if err := xml.Unmarshal(body, &done); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("完成分片上传失败（%d）：%s %v", resp.StatusCode, body, err)
	}
	if want := dataBase + "/share/dir/a%20b.bin"; done.Location != want {
		t.Fatalf("Location = %q，want %q", done.Location, want)
	}

	// 数据口外面套了代理也还是数据口：匿名也好、带着控制台的令牌也好，拿到的只能是 S3 的拒绝，拿不到控制台。
	for _, p := range []string{"/", "/login", "/api/v1/overview"} {
		for _, tok := range []string{"", token} {
			req := mustRequest(t, http.MethodGet, dataBase+p, "")
			if tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			status, body := sendBy(t, dcli, req)
			if status == http.StatusOK || !strings.HasPrefix(strings.TrimSpace(body), "<?xml") || !strings.Contains(body, "<Error>") {
				t.Fatalf("数据口经 HTTPS 暴露了不该有的内容：%s（令牌=%t，%d）：%s", p, tok != "", status, body)
			}
		}
	}
}
