package arkos_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	arkos "github.com/Lookfukc/arkos/sdk/go"
)

const (
	testAK     = "AKTEST00000000000001"
	testSK     = "SKTEST000000000000000000000000000001"
	testRegion = "us-east-1"
)

// recorded 是假服务端收到的一个请求，保留线路上的原样。
type recorded struct {
	method string
	host   string
	uri    string // 请求行里的路径和查询串
	header http.Header
	body   []byte
}

// fakeS3 记下收到的请求并按方法给出最小的响应，内容不作处理：这里的测试只关心 SDK 发出去的是什么。
type fakeS3 struct {
	mu  sync.Mutex
	got []recorded
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.got = append(f.got, recorded{method: r.Method, host: r.Host, uri: r.RequestURI, header: r.Header.Clone(), body: body})
	f.mu.Unlock()

	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("ETag", `"5d41402abc4b2a76b9719d911017c592"`)
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		_, _ = io.WriteString(w, "hello")
	case http.MethodHead:
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("ETag", `"5d41402abc4b2a76b9719d911017c592"`)
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.Header().Set("Content-Length", "5")
		w.WriteHeader(http.StatusOK)
	case http.MethodPut:
		w.Header().Set("ETag", `"0934f4d2d59b2a7b1e8a4b9c0d6f7a1e"`)
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeS3) requests() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.got...)
}

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, data []byte) []byte {
	// 这里独立写一遍 HMAC，不复用 SDK 里的实现
	const blockSize = 64
	k := append([]byte(nil), key...)
	if len(k) > blockSize {
		d := sha256.Sum256(k)
		k = d[:]
	}
	if len(k) < blockSize {
		k = append(k, make([]byte, blockSize-len(k))...)
	}
	ipad := make([]byte, blockSize)
	opad := make([]byte, blockSize)
	for i := 0; i < blockSize; i++ {
		ipad[i] = k[i] ^ 0x36
		opad[i] = k[i] ^ 0x5c
	}
	inner := sha256.Sum256(append(ipad, data...))
	outer := sha256.Sum256(append(opad, inner[:]...))
	return outer[:]
}

// testSigningKey 按 SigV4 的规定从密钥推出签名密钥。
func testSigningKey(secret, dateStamp, region string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	k = hmacSHA256(k, []byte(region))
	k = hmacSHA256(k, []byte("s3"))
	return hmacSHA256(k, []byte("aws4_request"))
}

// headerSignature 用请求线路上实际带着的内容重算一遍头部签名。
func headerSignature(req recorded, secret string) string {
	pathPart, rawQuery, _ := strings.Cut(req.uri, "?")
	var pairs []string
	if rawQuery != "" {
		pairs = strings.Split(rawQuery, "&")
		sort.Strings(pairs)
	}
	amzDate := req.header.Get("X-Amz-Date")
	payload := hexSHA256(req.body)
	canonicalRequest := strings.Join([]string{
		req.method,
		pathPart,
		strings.Join(pairs, "&"),
		"host:" + req.host + "\n" +
			"x-amz-content-sha256:" + payload + "\n" +
			"x-amz-date:" + amzDate + "\n",
		"host;x-amz-content-sha256;x-amz-date",
		payload,
	}, "\n")
	scope := amzDate[:8] + "/" + testRegion + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, scope, hexSHA256([]byte(canonicalRequest)),
	}, "\n")
	return hex.EncodeToString(hmacSHA256(testSigningKey(secret, amzDate[:8], testRegion), []byte(stringToSign)))
}

func TestRequestsAreSigned(t *testing.T) {
	srv := httptest.NewServer(&fakeS3{})
	t.Cleanup(srv.Close)

	c, err := arkos.New(srv.URL, testAK, testSK, arkos.Options{Region: testRegion})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	// 对象名里有空格、加号、斜杠和中文：路径在线路上的样子也是测试的一部分
	key := "a+b/中 文.txt"
	wantURI := "/sdk-bucket/a%2Bb/%E4%B8%AD%20%E6%96%87.txt"

	putInfo, err := c.Put(ctx, "sdk-bucket", key, []byte("hello"), arkos.PutOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	rc, getInfo, err := c.Get(ctx, "sdk-bucket", key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	rc.Close()
	headInfo, err := c.Head(ctx, "sdk-bucket", key)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if err := c.Delete(ctx, "sdk-bucket", key); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if string(body) != "hello" {
		t.Errorf("Get body = %q", body)
	}
	for name, info := range map[string]arkos.ObjectInfo{"Get": getInfo, "Head": headInfo} {
		if info.Key != key || info.Size != 5 || info.ETag != "5d41402abc4b2a76b9719d911017c592" || info.ContentType != "text/plain" {
			t.Errorf("%s info = %+v", name, info)
		}
		if want := time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC); !info.LastModified.Equal(want) {
			t.Errorf("%s LastModified = %v, want %v", name, info.LastModified, want)
		}
	}
	if putInfo.Size != 5 || putInfo.ETag != "0934f4d2d59b2a7b1e8a4b9c0d6f7a1e" {
		t.Errorf("Put info = %+v", putInfo)
	}

	got := srv.Config.Handler.(*fakeS3).requests()
	if len(got) != 4 {
		t.Fatalf("server got %d requests, want 4", len(got))
	}
	for i, want := range []string{http.MethodPut, http.MethodGet, http.MethodHead, http.MethodDelete} {
		if got[i].method != want {
			t.Errorf("request %d method = %q, want %q", i, got[i].method, want)
		}
		if got[i].uri != wantURI {
			t.Errorf("request %d uri = %q, want %q", i, got[i].uri, wantURI)
		}
		if got[i].host != srv.Listener.Addr().String() {
			t.Errorf("request %d host = %q", i, got[i].host)
		}
	}
	if string(got[0].body) != "hello" {
		t.Errorf("Put body = %q", got[0].body)
	}
	if ct := got[0].header.Get("Content-Type"); ct != "text/plain" {
		t.Errorf("Put Content-Type = %q", ct)
	}

	for i, req := range got {
		amzDate := req.header.Get("X-Amz-Date")
		if _, err := time.Parse("20060102T150405Z", amzDate); err != nil {
			t.Errorf("request %d X-Amz-Date = %q: %v", i, amzDate, err)
			continue
		}
		prefix := "AWS4-HMAC-SHA256 Credential=" + testAK + "/" + amzDate[:8] + "/" + testRegion + "/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature="
		auth := req.header.Get("Authorization")
		if !strings.HasPrefix(auth, prefix) {
			t.Errorf("request %d Authorization = %q", i, auth)
			continue
		}
		if sig, want := strings.TrimPrefix(auth, prefix), headerSignature(req, testSK); sig != want {
			t.Errorf("request %d signature = %s, want %s", i, sig, want)
		}
		if h, want := req.header.Get("X-Amz-Content-Sha256"), hexSHA256(req.body); h != want {
			t.Errorf("request %d X-Amz-Content-Sha256 = %s, want %s", i, h, want)
		}
	}
}

func TestPresignedURLs(t *testing.T) {
	c, err := arkos.New("http://127.0.0.1:9000", testAK, testSK, arkos.Options{Region: testRegion})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// 不带协议头的地址默认按 http 处理
	bare, err := arkos.New("127.0.0.1:9000/", testAK, testSK, arkos.Options{Region: testRegion})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	cases := []struct {
		name    string
		raw     string
		method  string
		path    string
		expires string
	}{
		{"get", c.PresignGet("sdk-bucket", "a+b/中 文.txt", time.Hour), http.MethodGet, "/sdk-bucket/a%2Bb/%E4%B8%AD%20%E6%96%87.txt", "3600"},
		{"put", c.PresignPut("sdk-bucket", "a+b/中 文.txt", 90*time.Minute), http.MethodPut, "/sdk-bucket/a%2Bb/%E4%B8%AD%20%E6%96%87.txt", "5400"},
		{"zero-expires", c.PresignGet("sdk-bucket", "k.txt", 0), http.MethodGet, "/sdk-bucket/k.txt", "3600"},
		{"bare-endpoint", bare.PresignGet("sdk-bucket", "k.txt", time.Minute), http.MethodGet, "/sdk-bucket/k.txt", "60"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.raw)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.raw, err)
			}
			if got, want := u.Scheme+"://"+u.Host, "http://127.0.0.1:9000"; got != want {
				t.Errorf("base = %q, want %q", got, want)
			}
			if got := u.EscapedPath(); got != tc.path {
				t.Errorf("path = %q, want %q", got, tc.path)
			}

			q := u.Query()
			amzDate := q.Get("X-Amz-Date")
			signedAt, err := time.Parse("20060102T150405Z", amzDate)
			if err != nil {
				t.Fatalf("X-Amz-Date = %q: %v", amzDate, err)
			}
			if d := time.Since(signedAt); d < 0 || d > time.Minute {
				t.Errorf("X-Amz-Date %s is %v from now", amzDate, d)
			}
			if got := q.Get("X-Amz-Algorithm"); got != "AWS4-HMAC-SHA256" {
				t.Errorf("X-Amz-Algorithm = %q", got)
			}
			if got, want := q.Get("X-Amz-Credential"), testAK+"/"+amzDate[:8]+"/"+testRegion+"/s3/aws4_request"; got != want {
				t.Errorf("X-Amz-Credential = %q, want %q", got, want)
			}
			if got := q.Get("X-Amz-SignedHeaders"); got != "host" {
				t.Errorf("X-Amz-SignedHeaders = %q", got)
			}
			if got := q.Get("X-Amz-Expires"); got != tc.expires {
				t.Errorf("X-Amz-Expires = %q, want %q", got, tc.expires)
			}
			if len(q) != 6 {
				t.Errorf("query has %d parameters: %v", len(q), q)
			}

			// 除签名以外的参数按线路上的原样排序，重算一遍签名
			var pairs []string
			for _, p := range strings.Split(u.RawQuery, "&") {
				if !strings.HasPrefix(p, "X-Amz-Signature=") {
					pairs = append(pairs, p)
				}
			}
			sort.Strings(pairs)
			canonicalRequest := strings.Join([]string{
				tc.method, u.EscapedPath(), strings.Join(pairs, "&"), "host:" + u.Host + "\n", "host", "UNSIGNED-PAYLOAD",
			}, "\n")
			scope := amzDate[:8] + "/" + testRegion + "/s3/aws4_request"
			stringToSign := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, hexSHA256([]byte(canonicalRequest))}, "\n")
			if got, want := q.Get("X-Amz-Signature"), hex.EncodeToString(hmacSHA256(testSigningKey(testSK, amzDate[:8], testRegion), []byte(stringToSign))); got != want {
				t.Errorf("X-Amz-Signature = %s, want %s", got, want)
			}
		})
	}
}

func TestClientWithoutEndpoint(t *testing.T) {
	c, err := arkos.New("", testAK, testSK)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Put(context.Background(), "sdk-bucket", "k.txt", []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "没有数据口地址") {
		t.Errorf("Put without endpoint = %v, want an error about the missing endpoint", err)
	}
	if _, err := arkos.New("http://[::1", testAK, testSK); err == nil {
		t.Error("New with a malformed endpoint should fail")
	}
}
