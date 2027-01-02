package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/store"
)

const (
	testRegion         = "us-east-1"
	adminAK, adminSK   = "admin", "admin-secret"
	rwAK, rwSK         = "rw", "rw-secret"
	roAK, roSK         = "ro", "ro-secret"
	offAK, offSK       = "off", "off-secret"
	goneAK, goneSK     = "gone", "gone-secret"
	emptyAK, emptySK   = "empty", "empty-secret"
	singleAK, singleSK = "single", "single-secret"
)

func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	e, err := store.Open(t.TempDir(), store.Options{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	expired := time.Now().Add(-time.Hour).UTC()
	keys := []*store.AccessKey{
		{AccessKey: adminAK, SecretKey: adminSK, Name: "admin", Enabled: true, Grants: []store.Grant{{Bucket: "*", Perm: "admin"}}},
		{AccessKey: rwAK, SecretKey: rwSK, Name: "rw", Enabled: true, Grants: []store.Grant{{Bucket: "*", Perm: "readwrite"}}},
		{AccessKey: roAK, SecretKey: roSK, Name: "ro", Enabled: true, Grants: []store.Grant{{Bucket: "pub", Perm: "readonly"}}},
		{AccessKey: singleAK, SecretKey: singleSK, Name: "single", Enabled: true, Grants: []store.Grant{{Bucket: "priv", Prefix: "imgs/", Perm: "readwrite"}}},
		{AccessKey: offAK, SecretKey: offSK, Name: "off", Grants: []store.Grant{{Bucket: "*", Perm: "admin"}}, Enabled: false},
		{AccessKey: goneAK, SecretKey: goneSK, Name: "gone", Enabled: true, ExpiresAt: &expired},
		{AccessKey: emptyAK, SecretKey: emptySK, Name: "empty", Enabled: true},
	}
	for _, k := range keys {
		if err := e.Meta.InsertKey(context.Background(), k); err != nil {
			t.Fatal(err)
		}
	}
	return New(e, testRegion, []string{"http://localhost:5173"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// keyURL 把对象名拼成请求路径，按客户端的做法转义。
func keyURL(bucket, key string) string {
	return (&url.URL{Path: "/" + bucket + "/" + key}).EscapedPath()
}

func signRequest(r *http.Request, ak, sk, body string) {
	payload := emptySHA256
	if body != "" {
		sum := sha256.Sum256([]byte(body))
		payload = hex.EncodeToString(sum[:])
	}
	Sign(r, ak, sk, testRegion, payload, time.Now())
}

// do 发一个签好名的请求。ak 为空表示匿名请求。
func do(t *testing.T, h *Handler, method, target, body, ak, sk string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reqBody io.Reader
	if body != "" {
		reqBody = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, "http://s3.test"+target, reqBody)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	if ak != "" {
		signRequest(r, ak, sk, body)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func mustDo(t *testing.T, h *Handler, method, target, body, ak, sk string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	w := do(t, h, method, target, body, ak, sk, hdr)
	if w.Code >= 400 {
		t.Fatalf("%s %s 意外失败：%d %s", method, target, w.Code, w.Body.String())
	}
	return w
}

func codeOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Code string `xml:"Code"`
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &e); err != nil || e.Code == "" {
		t.Fatalf("拿不到错误码：%d %q", w.Code, w.Body.String())
	}
	return e.Code
}

func wantError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || codeOf(t, w) != code {
		t.Errorf("想要 %d %s，得到 %d %s", status, code, w.Code, w.Body.String())
	}
}

func putBytes(t *testing.T, h *Handler, target string, data []byte, ak, sk string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPut, "http://s3.test"+target, bytes.NewReader(data))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	sum := sha256.Sum256(data)
	Sign(r, ak, sk, testRegion, hex.EncodeToString(sum[:]), time.Now())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func parseList(t *testing.T, w *httptest.ResponseRecorder) ListBucketResult {
	t.Helper()
	var out ListBucketResult
	if err := xml.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("列举结果解析失败：%v %s", err, w.Body.String())
	}
	return out
}

func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

// newBucket 建桶，public 为真时设成公开读。
func newBucket(t *testing.T, h *Handler, name string, public bool) {
	t.Helper()
	if w := do(t, h, http.MethodPut, "/"+name, "", adminAK, adminSK, nil); w.Code != http.StatusOK {
		t.Fatalf("建桶 %s 失败：%d %s", name, w.Code, w.Body.String())
	}
	if public {
		if err := h.e.Meta.SetBucketPublic(context.Background(), name, true); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	awsExampleSecret = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLESECRET"
	awsExampleTime   = "2013-05-24T00:00:00Z"
)

func TestCanonicalRequestShape(t *testing.T) {
	// 规范请求的拼法：方法、路径、查询串、各签名的头（值两端空白去掉、连续空白压成一个）、
	// 校验规范请求（空行、签名头列表、载荷哈希）；与第三方 S3 客户端的兼容对拍见集成测试。
	now, _ := time.Parse(time.RFC3339, awsExampleTime)
	r := httptest.NewRequest(http.MethodGet, "http://example.amazonaws.com/test.txt", nil)
	r.Header.Set("Range", "bytes=0-9")
	r.Header.Set("x-amz-date", now.Format(amzTimeFormat))
	cr := canonicalRequest(r, "/test.txt", "", []string{"host", "range", "x-amz-date"}, emptySHA256)
	if want := "GET\n/test.txt\n\nhost:example.amazonaws.com\nrange:bytes=0-9\nx-amz-date:20130524T000000Z\n\nhost;range;x-amz-date\n" + emptySHA256; cr != want {
		t.Fatalf("规范请求拼得不对\n got %q\nwant %q", cr, want)
	}

	// 我们自己签出来的请求，服务端得认。
	r = httptest.NewRequest(http.MethodGet, "http://example.amazonaws.com/test.txt", nil)
	r.Header.Set("Range", "bytes=0-9")
	Sign(r, "AKIDEXAMPLE", awsExampleSecret, "us-east-1", emptySHA256, now)
	h := newTestHandler(t)
	if err := h.e.Meta.InsertKey(context.Background(), &store.AccessKey{AccessKey: "AKIDEXAMPLE", SecretKey: awsExampleSecret, Enabled: true, Grants: []store.Grant{{Bucket: "*", Perm: "admin"}}}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.now = func() time.Time { return now }
	h.ServeHTTP(w, r)
	if w.Code == http.StatusForbidden {
		t.Fatalf("服务端不认自己签的签名：%s", w.Body.String())
	}
}

func TestAuthentication(t *testing.T) {
	h := newTestHandler(t)
	cases := []struct {
		name, ak, sk string
		status       int
		code         string
	}{
		{"匿名请求", "", "", 403, "AccessDenied"},
		{"密钥不对", adminAK, "wrong-secret", 403, "SignatureDoesNotMatch"},
		{"不存在的密钥", "nobody", "x", 403, "InvalidAccessKeyId"},
		{"已停用的密钥", offAK, offSK, 403, "AccessDenied"},
		{"已过期的密钥", goneAK, goneSK, 403, "AccessDenied"},
	}
	for _, c := range cases {
		w := do(t, h, http.MethodGet, "/", "", c.ak, c.sk, nil)
		wantError(t, w, c.status, c.code)
	}

	// 时钟偏差太大。
	r := httptest.NewRequest(http.MethodGet, "http://s3.test/", nil)
	Sign(r, adminAK, adminSK, testRegion, emptySHA256, time.Now().Add(-20*time.Minute))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 403, "RequestTimeTooSkewed")

	// 不支持的认证方式。
	r = httptest.NewRequest(http.MethodGet, "http://s3.test/", nil)
	r.Header.Set("Authorization", "AWS admin:abc")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 400, "InvalidRequest")

	// 签名之后改了查询串。
	r = httptest.NewRequest(http.MethodGet, "http://s3.test/?prefix=a", nil)
	Sign(r, adminAK, adminSK, testRegion, emptySHA256, time.Now())
	r.URL.RawQuery = "prefix=b"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 403, "SignatureDoesNotMatch")

	// 没有这种操作。
	if w := do(t, h, http.MethodPatch, "/", "", adminAK, adminSK, nil); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("PATCH 应当 405，得到 %d", w.Code)
	}
	if w := do(t, h, http.MethodGet, "/", "", adminAK, adminSK, nil); w.Code != 200 || !strings.HasPrefix(w.Body.String(), xml.Header) {
		t.Errorf("列桶应当 200：%d %s", w.Code, w.Body.String())
	}
}

func TestBucketLifecycle(t *testing.T) {
	h := newTestHandler(t)
	if w := do(t, h, http.MethodPut, "/photos", "", adminAK, adminSK, nil); w.Code != 200 || w.Header().Get("Location") != "/photos" {
		t.Errorf("建桶应当 200：%d %s", w.Code, w.Body.String())
	}
	wantError(t, do(t, h, http.MethodPut, "/photos", "", adminAK, adminSK, nil), 409, "BucketAlreadyOwnedByYou")
	wantError(t, do(t, h, http.MethodPut, "/UP", "", adminAK, adminSK, nil), 400, "InvalidBucketName")

	w := do(t, h, http.MethodHead, "/photos", "", adminAK, adminSK, nil)
	if w.Code != 200 || w.Header().Get("x-amz-bucket-region") != testRegion || w.Body.Len() != 0 {
		t.Errorf("HEAD 桶不对：%d %v", w.Code, w.Header())
	}
	if w := do(t, h, http.MethodHead, "/nope", "", adminAK, adminSK, nil); w.Code != 404 || w.Body.Len() != 0 {
		t.Errorf("HEAD 不存在的桶应当 404 且没有响应体：%d %q", w.Code, w.Body.String())
	}

	if w := do(t, h, http.MethodGet, "/photos?location", "", adminAK, adminSK, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "<LocationConstraint xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"></LocationConstraint>") {
		t.Errorf("位置请求不对：%d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodGet, "/photos?versioning", "", adminAK, adminSK, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "<VersioningConfiguration") {
		t.Errorf("版本状态请求不对：%d %s", w.Code, w.Body.String())
	}
	for sub, code := range map[string]string{"cors": "NoSuchCORSConfiguration", "tagging": "NoSuchTagSet", "policy": "PolicyNotFound", "lifecycle": "NoSuchLifecycleConfiguration"} {
		wantError(t, do(t, h, http.MethodGet, "/photos?"+sub, "", adminAK, adminSK, nil), 404, code)
	}
	wantError(t, do(t, h, http.MethodGet, "/photos?object-lock", "", adminAK, adminSK, nil), 501, "NotImplemented")

	mustDo(t, h, http.MethodPut, "/photos/a.txt", "x", adminAK, adminSK, nil)
	wantError(t, do(t, h, http.MethodDelete, "/photos", "", adminAK, adminSK, nil), 409, "BucketNotEmpty")
	if w := do(t, h, http.MethodDelete, "/photos/a.txt", "", adminAK, adminSK, nil); w.Code != 204 {
		t.Errorf("删对象应当 204：%d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodDelete, "/photos", "", adminAK, adminSK, nil); w.Code != 204 {
		t.Errorf("删桶应当 204：%d %s", w.Code, w.Body.String())
	}
	// HEAD 的错误响应没有响应体，只能看状态码。
	if w := do(t, h, http.MethodHead, "/photos", "", adminAK, adminSK, nil); w.Code != 404 || w.Body.Len() != 0 {
		t.Errorf("删掉以后 HEAD 桶应当 404 且没有响应体：%d %q", w.Code, w.Body.String())
	}
	wantError(t, do(t, h, http.MethodDelete, "/photos", "", adminAK, adminSK, nil), 404, "NoSuchBucket")
}

func TestObjectRoundTrip(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "bkt", false)
	content := "hello arkos"
	sum := md5.Sum([]byte(content))
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	hdr := map[string]string{
		"Content-Type":     "text/plain",
		"Content-MD5":      base64.StdEncoding.EncodeToString(sum[:]),
		"X-Amz-Meta-Owner": "张三",
		"Cache-Control":    "max-age=60",
	}
	w := mustDo(t, h, http.MethodPut, "/bkt/hello.txt", content, rwAK, rwSK, hdr)
	if w.Header().Get("ETag") != etag {
		t.Errorf("PUT 应回 ETag %s，得到 %q", etag, w.Header().Get("ETag"))
	}
	w = mustDo(t, h, http.MethodGet, "/bkt/hello.txt", "", rwAK, rwSK, nil)
	if w.Body.String() != content {
		t.Fatalf("读回的内容不对：%q", w.Body.String())
	}
	for name, want := range map[string]string{"Content-Type": "text/plain", "X-Amz-Meta-Owner": "张三", "Cache-Control": "max-age=60", "ETag": etag, "Accept-Ranges": "bytes"} {
		if got := w.Header().Get(name); got != want {
			t.Errorf("响应头 %s 想要 %q，得到 %q", name, want, got)
		}
	}
	if _, err := http.ParseTime(w.Header().Get("Last-Modified")); err != nil {
		t.Errorf("Last-Modified 不是合法的时间：%q", w.Header().Get("Last-Modified"))
	}

	w = mustDo(t, h, http.MethodHead, "/bkt/hello.txt", "", rwAK, rwSK, nil)
	if w.Body.Len() != 0 || w.Header().Get("Content-Length") != strconv.Itoa(len(content)) {
		t.Errorf("HEAD 不对：%q %v", w.Body.String(), w.Header())
	}

	w = mustDo(t, h, http.MethodGet, "/bkt/hello.txt", "", rwAK, rwSK, map[string]string{"Range": "bytes=0-4"})
	if w.Code != 206 || w.Body.String() != "hello" || w.Header().Get("Content-Range") != "bytes 0-4/11" {
		t.Errorf("Range 请求不对：%d %q %v", w.Code, w.Body.String(), w.Header())
	}

	// 条件请求命中时没有响应体。
	w = mustDo(t, h, http.MethodGet, "/bkt/hello.txt", "", rwAK, rwSK, map[string]string{"If-None-Match": etag})
	if w.Code != 304 || w.Body.Len() != 0 {
		t.Errorf("If-None-Match 命中应当 304：%d %q", w.Code, w.Body.String())
	}

	wantError(t, do(t, h, http.MethodGet, "/bkt/missing", "", adminAK, adminSK, nil), 404, "NoSuchKey")
	wantError(t, do(t, h, http.MethodGet, "/nope/x", "", adminAK, adminSK, nil), 404, "NoSuchBucket")

	// Content-MD5 对不上：拒绝，且这份内容不留。
	bad := map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, md5.Size))}
	wantError(t, do(t, h, http.MethodPut, "/bkt/bad.txt", content, rwAK, rwSK, bad), 400, "BadDigest")
	wantError(t, do(t, h, http.MethodGet, "/bkt/bad.txt", "", adminAK, adminSK, nil), 404, "NoSuchKey")

	// x-amz-content-sha256 对不上。
	r := httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/bad.txt", strings.NewReader(content))
	Sign(r, rwAK, rwSK, testRegion, sha256Hex("something else"), time.Now())
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 400, "XAmzContentSHA256Mismatch")

	// 中文、空格的对象名。
	target := keyURL("bkt", "文件夹/a b.txt")
	mustDo(t, h, http.MethodPut, target, "中文", rwAK, rwSK, nil)
	if w := mustDo(t, h, http.MethodGet, target, "", rwAK, rwSK, nil); w.Body.String() != "中文" {
		t.Errorf("中文对象名读回不对：%q", w.Body.String())
	}

	wantError(t, do(t, h, http.MethodPut, "/bkt/"+strings.Repeat("k", 1100), "x", rwAK, rwSK, nil), 400, "KeyTooLongError")
	wantError(t, do(t, h, http.MethodPut, "/bkt/x", "x", rwAK, rwSK, map[string]string{"X-Amz-Tagging": "a=b"}), 501, "NotImplemented")

	for i := 0; i < 2; i++ {
		if w := do(t, h, http.MethodDelete, "/bkt/hello.txt", "", rwAK, rwSK, nil); w.Code != 204 {
			t.Errorf("第 %d 次删对象应当 204：%d %s", i+1, w.Code, w.Body.String())
		}
	}
}

func TestCopyObject(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "bkt", false)
	mustDo(t, h, http.MethodPut, "/bkt/src", "source data", rwAK, rwSK, map[string]string{"Content-Type": "text/x-src", "X-Amz-Meta-A": "1"})
	mustDo(t, h, http.MethodPut, "/bkt/src%20x", "spaced", rwAK, rwSK, nil) // 对象名是 "src x"

	w := mustDo(t, h, http.MethodPut, "/bkt/dst", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/bkt/src"})
	if !strings.Contains(w.Body.String(), "<CopyObjectResult") || !strings.Contains(w.Body.String(), md5Hex([]byte("source data"))) {
		t.Errorf("复制响应不对：%s", w.Body.String())
	}
	w = mustDo(t, h, http.MethodGet, "/bkt/dst", "", rwAK, rwSK, nil)
	if w.Body.String() != "source data" || w.Header().Get("Content-Type") != "text/x-src" || w.Header().Get("X-Amz-Meta-A") != "1" {
		t.Errorf("复制过去的对象不对：%q %v", w.Body.String(), w.Header())
	}

	// 源对象名在头里是转义过的。
	mustDo(t, h, http.MethodPut, "/bkt/dst2", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/bkt/src%20x"})
	if w := mustDo(t, h, http.MethodGet, "/bkt/dst2", "", rwAK, rwSK, nil); w.Body.String() != "spaced" {
		t.Errorf("转义对象名的复制不对：%q", w.Body.String())
	}

	// REPLACE：换元数据。
	w = mustDo(t, h, http.MethodPut, "/bkt/dst3", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/bkt/src", "X-Amz-Metadata-Directive": "REPLACE", "Content-Type": "application/json", "X-Amz-Meta-B": "2"})
	if !strings.Contains(w.Body.String(), "<CopyObjectResult") {
		t.Errorf("REPLACE 复制响应不对：%s", w.Body.String())
	}
	w = mustDo(t, h, http.MethodGet, "/bkt/dst3", "", rwAK, rwSK, nil)
	if w.Header().Get("Content-Type") != "application/json" || w.Header().Get("X-Amz-Meta-B") != "2" || w.Header().Get("X-Amz-Meta-A") != "" {
		t.Errorf("REPLACE 后的元数据不对：%v", w.Header())
	}

	wantError(t, do(t, h, http.MethodPut, "/bkt/src", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/bkt/src"}), 400, "InvalidRequest")
	wantError(t, do(t, h, http.MethodPut, "/bkt/x", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/bkt/nothere"}), 404, "NoSuchKey")
	wantError(t, do(t, h, http.MethodPut, "/bkt/x", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/nothere/y"}), 404, "NoSuchBucket")
	wantError(t, do(t, h, http.MethodPut, "/bkt/x", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "nonsense"}), 400, "InvalidArgument")
	wantError(t, do(t, h, http.MethodPut, "/bkt/x", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/bkt/src", "X-Amz-Metadata-Directive": "WHATEVER"}), 400, "InvalidArgument")

	src := mustDo(t, h, http.MethodHead, "/bkt/src", "", rwAK, rwSK, nil).Header().Get("ETag")
	wantError(t, do(t, h, http.MethodPut, "/bkt/x", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/bkt/src", "X-Amz-Copy-Source-If-None-Match": src}), 412, "PreconditionFailed")
	mustDo(t, h, http.MethodPut, "/bkt/ok", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/bkt/src", "X-Amz-Copy-Source-If-Match": src})

	// 只读密钥只能从自己有授权的桶里复制。
	newBucket(t, h, "pub", false)
	mustDo(t, h, http.MethodPut, "/pub/p", "p", rwAK, rwSK, nil)
	wantError(t, do(t, h, http.MethodPut, "/pub/ro-copy", "", roAK, roSK, map[string]string{"X-Amz-Copy-Source": "/bkt/src"}), 403, "AccessDenied")
	wantError(t, do(t, h, http.MethodPut, "/pub/ro-copy", "", roAK, roSK, map[string]string{"X-Amz-Copy-Source": "/pub/p"}), 403, "AccessDenied")
}

func TestListObjects(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "bkt", false)
	for _, k := range []string{"a", "b/1", "b/2", "c", "d/e/f", "x y"} {
		mustDo(t, h, http.MethodPut, keyURL("bkt", k), k, adminAK, adminSK, nil)
	}
	keys := func(out ListBucketResult) []string {
		got := make([]string, 0, len(out.Contents))
		for _, o := range out.Contents {
			got = append(got, o.Key)
		}
		return got
	}
	prefixes := func(out ListBucketResult) []string {
		got := make([]string, 0, len(out.CommonPrefixes))
		for _, p := range out.CommonPrefixes {
			got = append(got, p.Prefix)
		}
		return got
	}
	equal := func(got []string, want ...string) bool {
		return strings.Join(got, "|") == strings.Join(want, "|")
	}

	out := parseList(t, mustDo(t, h, http.MethodGet, "/bkt", "", rwAK, rwSK, nil))
	if !equal(keys(out), "a", "b/1", "b/2", "c", "d/e/f", "x y") || out.IsTruncated || out.MaxKeys != 1000 || len(out.CommonPrefixes) != 0 {
		t.Errorf("全量列举不对：%+v", out)
	}
	// V1 的列举总是带 Owner；V2 不带，除非 fetch-owner=true。
	if out.Contents[0].ETag != `"`+md5Hex([]byte("a"))+`"` || out.Contents[0].Size != 1 || out.Contents[0].Owner == nil {
		t.Errorf("对象条目不对：%+v", out.Contents[0])
	}

	out = parseList(t, mustDo(t, h, http.MethodGet, "/bkt?delimiter=/", "", rwAK, rwSK, nil))
	if !equal(keys(out), "a", "c", "x y") || !equal(prefixes(out), "b/", "d/") || out.Delimiter != "/" {
		t.Errorf("带分隔符的列举不对：%+v", out)
	}
	out = parseList(t, mustDo(t, h, http.MethodGet, "/bkt?prefix=b/", "", rwAK, rwSK, nil))
	if !equal(keys(out), "b/1", "b/2") || out.Prefix != "b/" {
		t.Errorf("带前缀的列举不对：%+v", out)
	}
	out = parseList(t, mustDo(t, h, http.MethodGet, "/bkt?prefix=b/&delimiter=/", "", rwAK, rwSK, nil))
	if !equal(keys(out), "b/1", "b/2") || len(out.CommonPrefixes) != 0 {
		t.Errorf("前缀加分隔符的列举不对：%+v", out)
	}
	out = parseList(t, mustDo(t, h, http.MethodGet, "/bkt?encoding-type=url", "", rwAK, rwSK, nil))
	if !equal(keys(out), "a", "b/1", "b/2", "c", "d/e/f", "x%20y") || out.EncodingType != "url" {
		t.Errorf("url 编码的列举不对：%+v", out)
	}
	wantError(t, do(t, h, http.MethodGet, "/bkt?encoding-type=base64", "", rwAK, rwSK, nil), 400, "InvalidArgument")
	wantError(t, do(t, h, http.MethodGet, "/bkt?max-keys=abc", "", rwAK, rwSK, nil), 400, "InvalidArgument")
	wantError(t, do(t, h, http.MethodGet, "/bkt?list-type=2&continuation-token=garbage", "", rwAK, rwSK, nil), 400, "InvalidArgument")

	// V1：marker 翻页。
	out = parseList(t, mustDo(t, h, http.MethodGet, "/bkt?marker=b/1", "", rwAK, rwSK, nil))
	if !equal(keys(out), "b/2", "c", "d/e/f", "x y") || out.Marker != "b/1" || out.IsTruncated {
		t.Errorf("V1 marker 翻页不对：%+v", out)
	}
	// V1 带分隔符截断时给 NextMarker，从它接着列。
	out = parseList(t, mustDo(t, h, http.MethodGet, "/bkt?delimiter=/&max-keys=2", "", rwAK, rwSK, nil))
	if !equal(keys(out), "a") || !equal(prefixes(out), "b/") || !out.IsTruncated || out.NextMarker != "b/" {
		t.Errorf("V1 截断页不对：%+v", out)
	}
	out = parseList(t, mustDo(t, h, http.MethodGet, "/bkt?delimiter=/&marker="+out.NextMarker, "", rwAK, rwSK, nil))
	if !equal(keys(out), "c", "x y") || !equal(prefixes(out), "d/") || out.IsTruncated {
		t.Errorf("V1 NextMarker 接着列不对：%+v", out)
	}

	// V2：continuation-token 翻页。
	page1 := parseList(t, mustDo(t, h, http.MethodGet, "/bkt?list-type=2&max-keys=2", "", rwAK, rwSK, nil))
	if !equal(keys(page1), "a", "b/1") || !page1.IsTruncated || page1.NextContinuationToken == "" || page1.KeyCount == nil || *page1.KeyCount != 2 {
		t.Errorf("V2 第一页不对：%+v", page1)
	}
	page2 := parseList(t, mustDo(t, h, http.MethodGet, "/bkt?list-type=2&max-keys=2&continuation-token="+url.QueryEscape(page1.NextContinuationToken), "", rwAK, rwSK, nil))
	if !equal(keys(page2), "b/2", "c") || !page2.IsTruncated || page2.ContinuationToken != page1.NextContinuationToken {
		t.Errorf("V2 第二页不对：%+v", page2)
	}
	page3 := parseList(t, mustDo(t, h, http.MethodGet, "/bkt?list-type=2&max-keys=2&continuation-token="+url.QueryEscape(page2.NextContinuationToken), "", rwAK, rwSK, nil))
	if !equal(keys(page3), "d/e/f", "x y") || page3.IsTruncated || page3.NextContinuationToken != "" {
		t.Errorf("V2 第三页不对：%+v", page3)
	}
	out = parseList(t, mustDo(t, h, http.MethodGet, "/bkt?list-type=2&start-after=c", "", rwAK, rwSK, nil))
	if !equal(keys(out), "d/e/f", "x y") || out.StartAfter != "c" || out.IsTruncated {
		t.Errorf("V2 start-after 不对：%+v", out)
	}
	out = parseList(t, mustDo(t, h, http.MethodGet, "/bkt?list-type=2&fetch-owner=true", "", rwAK, rwSK, nil))
	if len(out.Contents) != 6 || out.Contents[0].Owner == nil || out.Contents[0].Owner.ID != "arkos" {
		t.Errorf("V2 fetch-owner 不对：%+v", out.Contents)
	}
	if out := parseList(t, mustDo(t, h, http.MethodGet, "/bkt?max-keys=0", "", rwAK, rwSK, nil)); len(out.Contents) != 0 || out.IsTruncated {
		t.Errorf("max-keys=0 不对：%+v", out)
	}
	wantError(t, do(t, h, http.MethodGet, "/nope", "", adminAK, adminSK, nil), 404, "NoSuchBucket")
}

func TestAccessPolicy(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "pub", true)
	newBucket(t, h, "priv", false)
	mustDo(t, h, http.MethodPut, "/pub/o.txt", "public", rwAK, rwSK, nil)
	mustDo(t, h, http.MethodPut, "/priv/o.txt", "private", rwAK, rwSK, nil)

	// 只读密钥。
	mustDo(t, h, http.MethodGet, "/pub/o.txt", "", roAK, roSK, nil)
	mustDo(t, h, http.MethodGet, "/pub", "", roAK, roSK, nil)
	mustDo(t, h, http.MethodHead, "/pub", "", roAK, roSK, nil)
	wantError(t, do(t, h, http.MethodPut, "/pub/x", "x", roAK, roSK, nil), 403, "AccessDenied")
	wantError(t, do(t, h, http.MethodDelete, "/pub/o.txt", "", roAK, roSK, nil), 403, "AccessDenied")
	wantError(t, do(t, h, http.MethodGet, "/priv/o.txt", "", roAK, roSK, nil), 403, "AccessDenied")
	if w := do(t, h, http.MethodHead, "/priv", "", roAK, roSK, nil); w.Code != 403 {
		t.Errorf("只读密钥 HEAD 没有授权的桶应当 403：%d", w.Code)
	}

	// 任何有效密钥都能列桶，但只看得到自己有授权的。
	var listed ListAllMyBucketsResult
	body := mustDo(t, h, http.MethodGet, "/", "", roAK, roSK, nil).Body.Bytes()
	if err := xml.Unmarshal(body, &listed); err != nil || len(listed.Buckets.Bucket) != 1 || listed.Buckets.Bucket[0].Name != "pub" {
		t.Fatalf("只读密钥列桶不对：%s %v", body, err)
	}
	if w := do(t, h, http.MethodGet, "/", "", emptyAK, emptySK, nil); w.Code != 200 || strings.Contains(w.Body.String(), "<Bucket>") {
		t.Errorf("没有授权的密钥应当列出一个空的桶列表：%d %s", w.Code, w.Body.String())
	}

	// 建桶、删桶只有管理密钥能做。
	wantError(t, do(t, h, http.MethodPut, "/newbucket", "", rwAK, rwSK, nil), 403, "AccessDenied")
	wantError(t, do(t, h, http.MethodDelete, "/priv", "", rwAK, rwSK, nil), 403, "AccessDenied")

	// 只在某个前缀下有写权限的密钥。
	mustDo(t, h, http.MethodPut, "/priv/imgs/a.png", "png", singleAK, singleSK, nil)
	wantError(t, do(t, h, http.MethodPut, "/priv/other.png", "png", singleAK, singleSK, nil), 403, "AccessDenied")
	// readwrite 既包含写也包含读，但只在前缀之内。
	if w := do(t, h, http.MethodGet, "/priv/imgs/a.png", "", singleAK, singleSK, nil); w.Code != 200 || w.Body.String() != "png" {
		t.Errorf("readwrite 的前缀内应当能读：%d %q", w.Code, w.Body.String())
	}
	wantError(t, do(t, h, http.MethodGet, "/priv/o.txt", "", singleAK, singleSK, nil), 403, "AccessDenied")
	out := parseList(t, mustDo(t, h, http.MethodGet, "/priv?prefix=imgs/", "", singleAK, singleSK, nil))
	if len(out.Contents) != 1 || out.Contents[0].Key != "imgs/a.png" {
		t.Errorf("按前缀列举不对：%+v", out.Contents)
	}
	wantError(t, do(t, h, http.MethodGet, "/priv?prefix=other/", "", singleAK, singleSK, nil), 403, "AccessDenied")

	// 公开读的桶：匿名能读，别的都不行。
	if w := do(t, h, http.MethodGet, "/pub/o.txt", "", "", "", nil); w.Code != 200 || w.Body.String() != "public" {
		t.Errorf("匿名读公开桶应当 200：%d %q", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodHead, "/pub/o.txt", "", "", "", nil); w.Code != 200 {
		t.Errorf("匿名 HEAD 公开对象应当 200：%d", w.Code)
	}
	wantError(t, do(t, h, http.MethodGet, "/priv/o.txt", "", "", "", nil), 403, "AccessDenied")
	wantError(t, do(t, h, http.MethodGet, "/pub", "", "", "", nil), 403, "AccessDenied")
	wantError(t, do(t, h, http.MethodPut, "/pub/x", "x", "", "", nil), 403, "AccessDenied")
	wantError(t, do(t, h, http.MethodGet, "/", "", "", "", nil), 403, "AccessDenied")
}

func TestCORS(t *testing.T) {
	h := newTestHandler(t)
	// 预检不走签名。
	w := do(t, h, http.MethodOptions, "/bkt", "", "", "", map[string]string{"Origin": "http://localhost:5173", "Access-Control-Request-Method": "PUT", "Access-Control-Request-Headers": "content-type,x-amz-content-sha256"})
	if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" ||
		w.Header().Get("Access-Control-Allow-Methods") != "PUT" || w.Header().Get("Access-Control-Allow-Headers") != "content-type,x-amz-content-sha256" {
		t.Errorf("预检响应不对：%d %v", w.Code, w.Header())
	}
	w = do(t, h, http.MethodOptions, "/bkt", "", "", "", map[string]string{"Origin": "http://evil.test", "Access-Control-Request-Method": "PUT"})
	if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("不在名单里的来源不该拿到许可：%d %v", w.Code, w.Header())
	}
	// 真正的请求上也要带许可头。
	newBucket(t, h, "bkt", false)
	w = mustDo(t, h, http.MethodGet, "/bkt", "", rwAK, rwSK, map[string]string{"Origin": "http://localhost:5173"})
	if w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" || !strings.Contains(w.Header().Get("Access-Control-Expose-Headers"), "ETag") {
		t.Errorf("跨域响应头不对：%v", w.Header())
	}
}

func TestPresignedURL(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "bkt", false)
	mustDo(t, h, http.MethodPut, "/bkt/hello.txt", "hello", rwAK, rwSK, nil)

	raw, err := Presign(http.MethodGet, "http://s3.test/bkt/hello.txt", rwAK, rwSK, testRegion, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w := do(t, h, http.MethodGet, strings.TrimPrefix(raw, "http://s3.test"), "", "", "", nil)
	if w.Code != 200 || w.Body.String() != "hello" {
		t.Errorf("预签名 URL 应当能读：%d %q", w.Code, w.Body.String())
	}

	// 改了签名就不认。
	i := strings.LastIndexByte(raw, '=') + 1
	tampered := raw[:i] + flipHex(raw[i:])
	w = do(t, h, http.MethodGet, strings.TrimPrefix(tampered, "http://s3.test"), "", "", "", nil)
	wantError(t, w, 403, "SignatureDoesNotMatch")

	// 换个方法用同一张 URL 也不认。
	w = do(t, h, http.MethodDelete, strings.TrimPrefix(raw, "http://s3.test"), "", "", "", nil)
	wantError(t, w, 403, "SignatureDoesNotMatch")

	// 过期了。
	old, err := Presign(http.MethodGet, "http://s3.test/bkt/hello.txt", rwAK, rwSK, testRegion, time.Minute, time.Now().Add(-2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	w = do(t, h, http.MethodGet, strings.TrimPrefix(old, "http://s3.test"), "", "", "", nil)
	wantError(t, w, 403, "AccessDenied")
	if !strings.Contains(w.Body.String(), "Request has expired") {
		t.Errorf("过期错误信息不对：%s", w.Body.String())
	}

	// 给对象名里带空格的对象签名。
	mustDo(t, h, http.MethodPut, "/bkt/a%20b.txt", "spaced", rwAK, rwSK, nil)
	raw, err = Presign(http.MethodGet, "http://s3.test/bkt/a%20b.txt", rwAK, rwSK, testRegion, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w = do(t, h, http.MethodGet, strings.TrimPrefix(raw, "http://s3.test"), "", "", "", nil)
	if w.Code != 200 || w.Body.String() != "spaced" {
		t.Errorf("带空格的对象名的预签名 URL 不对：%s %d %s", raw, w.Code, w.Body.String())
	}

	// 只读密钥签出来的 PUT 不能用。
	raw, err = Presign(http.MethodPut, "http://s3.test/pub/x.txt", roAK, roSK, testRegion, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, do(t, h, http.MethodPut, strings.TrimPrefix(raw, "http://s3.test"), "x", "", "", nil), 403, "AccessDenied")
}

func flipHex(s string) string {
	b := []byte(s)
	if b[len(b)-1] == '0' {
		b[len(b)-1] = '1'
	} else {
		b[len(b)-1] = '0'
	}
	return string(b)
}

// parseUpload 从创建分片上传的响应里取出 UploadId。
func parseUpload(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var out InitiateMultipartUploadResult
	if err := xml.Unmarshal(w.Body.Bytes(), &out); err != nil || out.UploadID == "" || out.Bucket == "" || out.Key == "" {
		t.Fatalf("创建分片上传的响应不对：%s %v", w.Body.String(), err)
	}
	return out.UploadID
}

// completeOnce 建一个分片上传、传一片、完成，返回响应里的 Location。
func completeOnce(t *testing.T, h *Handler, key string, hdr map[string]string) string {
	t.Helper()
	target := keyURL("big", key)
	id := parseUpload(t, mustDo(t, h, http.MethodPost, target+"?uploads", "", rwAK, rwSK, nil))
	w := putBytes(t, h, fmt.Sprintf("%s?uploadId=%s&partNumber=1", target, id), []byte("part"), rwAK, rwSK, nil)
	etag := w.Header().Get("ETag")
	if w.Code != 200 || etag == "" {
		t.Fatalf("上传分片不对：%d %s", w.Code, w.Body.String())
	}
	w = mustDo(t, h, http.MethodPost, target+"?uploadId="+id,
		`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>`+etag+`</ETag></Part></CompleteMultipartUpload>`, rwAK, rwSK, hdr)
	var cr CompleteMultipartUploadResult
	if err := xml.Unmarshal(w.Body.Bytes(), &cr); err != nil {
		t.Fatalf("完成上传的响应不对：%s %v", w.Body.String(), err)
	}
	return cr.Location
}

func TestCompleteMultipartUploadLocation(t *testing.T) {
	const (
		key  = "dir/a b.bin"
		path = "/big/dir/a%20b.bin"
	)
	forward := map[string]string{"X-Forwarded-Proto": "https, http"}
	cases := []struct {
		name      string
		publicURL string
		trust     bool
		hdr       map[string]string
		want      string
	}{
		{name: "没配对外地址", want: "http://s3.test" + path},
		{name: "配了对外地址", publicURL: "https://files.example.com/", want: "https://files.example.com" + path},
		{name: "信任代理时按转发的协议头判断", trust: true, hdr: forward, want: "https://s3.test" + path},
		{name: "不信任代理时不认转发的协议头", hdr: forward, want: "http://s3.test" + path},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHandler(t)
			newBucket(t, h, "big", false)
			h.SetPublicURL(tc.publicURL, tc.trust)
			if got := completeOnce(t, h, key, tc.hdr); got != tc.want {
				t.Fatalf("Location = %q，want %q", got, tc.want)
			}
		})
	}
}

func TestRequestScheme(t *testing.T) {
	cases := []struct {
		name  string
		tls   bool
		trust bool
		proto string
		want  string
	}{
		{name: "明文直连", want: "http"},
		{name: "自己终结 TLS", tls: true, want: "https"},
		{name: "信任代理且代理说是 https", trust: true, proto: "https", want: "https"},
		{name: "大小写和首尾空白不敏感", trust: true, proto: " HTTPS ", want: "https"},
		{name: "多层代理取第一段", trust: true, proto: "https, http", want: "https"},
		{name: "信任代理但代理说是 http", trust: true, proto: "http", want: "http"},
		{name: "不信任代理", proto: "https", want: "http"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://s3.test/", nil)
			if tc.tls {
				r.TLS = &tls.ConnectionState{}
			}
			if tc.proto != "" {
				r.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			if got := RequestScheme(r, tc.trust); got != tc.want {
				t.Fatalf("RequestScheme = %q，want %q", got, tc.want)
			}
		})
	}
}

func TestMultipartUpload(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "big", false)
	w := mustDo(t, h, http.MethodPost, "/big/data.bin?uploads", "", rwAK, rwSK, map[string]string{"Content-Type": "application/octet-stream"})
	id := parseUpload(t, w)
	var body []byte

	part1 := bytes.Repeat([]byte("a"), store.MinPartSize)
	part2 := []byte("tail")
	part := func(n int, data []byte) *httptest.ResponseRecorder {
		return putBytes(t, h, fmt.Sprintf("/big/data.bin?uploadId=%s&partNumber=%d", id, n), data, rwAK, rwSK, nil)
	}
	w = part(1, part1)
	if w.Code != 200 || w.Header().Get("ETag") != `"`+md5Hex(part1)+`"` {
		t.Fatalf("上传第 1 片不对：%d %v %s", w.Code, w.Header(), w.Body.String())
	}
	w = part(2, part2)
	if w.Code != 200 || w.Header().Get("ETag") != `"`+md5Hex(part2)+`"` {
		t.Fatalf("上传第 2 片不对：%d %v %s", w.Code, w.Header(), w.Body.String())
	}

	// 分片号不合法、上传不存在。
	wantError(t, do(t, h, http.MethodPut, "/big/data.bin?uploadId="+id+"&partNumber=0", "x", rwAK, rwSK, nil), 400, "InvalidArgument")
	wantError(t, do(t, h, http.MethodPut, "/big/data.bin?uploadId="+id+"&partNumber=10001", "x", rwAK, rwSK, nil), 400, "InvalidArgument")
	wantError(t, do(t, h, http.MethodPut, "/big/data.bin?uploadId="+id+"&partNumber=x", "x", rwAK, rwSK, nil), 400, "InvalidArgument")
	wantError(t, do(t, h, http.MethodPut, "/big/data.bin?uploadId=nope&partNumber=1", "x", rwAK, rwSK, nil), 404, "NoSuchUpload")
	wantError(t, do(t, h, http.MethodPut, "/big/other.bin?uploadId="+id+"&partNumber=1", "x", rwAK, rwSK, nil), 404, "NoSuchUpload")

	// 列分片。
	var lp ListPartsResult
	body = mustDo(t, h, http.MethodGet, "/big/data.bin?uploadId="+id, "", rwAK, rwSK, nil).Body.Bytes()
	if err := xml.Unmarshal(body, &lp); err != nil || len(lp.Part) != 2 || lp.Part[0].PartNumber != 1 || lp.Part[1].PartNumber != 2 || lp.Part[1].Size != 4 || lp.Bucket != "big" || lp.Key != "data.bin" || lp.UploadID != id {
		t.Fatalf("列分片不对：%s %v", body, err)
	}
	lp = ListPartsResult{}
	body = mustDo(t, h, http.MethodGet, "/big/data.bin?uploadId="+id+"&part-number-marker=1", "", rwAK, rwSK, nil).Body.Bytes()
	if err := xml.Unmarshal(body, &lp); err != nil || len(lp.Part) != 1 || lp.Part[0].PartNumber != 2 || lp.IsTruncated {
		t.Fatalf("按标记列分片不对：%s %v", body, err)
	}
	lp = ListPartsResult{}
	body = mustDo(t, h, http.MethodGet, "/big/data.bin?uploadId="+id+"&max-parts=1", "", rwAK, rwSK, nil).Body.Bytes()
	if err := xml.Unmarshal(body, &lp); err != nil || len(lp.Part) != 1 || !lp.IsTruncated || lp.NextPartNumberMarker != 1 {
		t.Fatalf("max-parts 列分片不对：%s %v", body, err)
	}

	// 列进行中的上传。
	var lu ListMultipartUploadsResult
	body = mustDo(t, h, http.MethodGet, "/big?uploads", "", rwAK, rwSK, nil).Body.Bytes()
	if err := xml.Unmarshal(body, &lu); err != nil || len(lu.Uploads) != 1 || lu.Uploads[0].Key != "data.bin" || lu.Uploads[0].UploadID != id || lu.Uploads[0].Owner.ID != "arkos" {
		t.Fatalf("列上传不对：%s %v", body, err)
	}
	wantError(t, do(t, h, http.MethodGet, "/big?uploads&upload-id-marker=x", "", rwAK, rwSK, nil), 400, "InvalidArgument")

	// 完成：清单不对的几种情况。
	complete := func(parts string, hdr map[string]string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, "/big/data.bin?uploadId="+id, parts, rwAK, rwSK, hdr)
	}
	e1, e2 := `"`+md5Hex(part1)+`"`, `"`+md5Hex(part2)+`"`
	wantError(t, complete("", nil), 400, "MalformedXML")
	wantError(t, complete("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>\"deadbeef\"</ETag></Part></CompleteMultipartUpload>", nil), 400, "InvalidPart")
	wantError(t, complete(fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>2</PartNumber><ETag>%s</ETag></Part><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", e2, e1), nil), 400, "InvalidPartOrder")
	wantError(t, complete(fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", e1, e1), nil), 400, "InvalidPartOrder")
	wantError(t, complete("not xml", nil), 400, "MalformedXML")
	wantError(t, complete(fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part><Part><PartNumber>3</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", e1, e2), nil), 400, "InvalidPart")

	var cr CompleteMultipartUploadResult
	body = mustDo(t, h, http.MethodPost, "/big/data.bin?uploadId="+id, fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part><Part><PartNumber>2</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", e1, e2), rwAK, rwSK, nil).Body.Bytes()
	if err := xml.Unmarshal(body, &cr); err != nil || cr.Bucket != "big" || cr.Key != "data.bin" || !strings.Contains(cr.Location, "/big/data.bin") {
		t.Fatalf("完成上传的响应不对：%s %v", body, err)
	}
	var concat bytes.Buffer
	for _, p := range [][]byte{part1, part2} {
		sum := md5.Sum(p)
		concat.Write(sum[:])
	}
	wantETag := `"` + md5Hex(concat.Bytes()) + `-2"`
	if cr.ETag != wantETag {
		t.Errorf("分片对象的 ETag 想要 %s，得到 %s", wantETag, cr.ETag)
	}
	w = mustDo(t, h, http.MethodGet, "/big/data.bin", "", rwAK, rwSK, nil)
	if w.Body.Len() != len(part1)+len(part2) || !bytes.Equal(w.Body.Bytes()[:store.MinPartSize], part1) || string(w.Body.Bytes()[store.MinPartSize:]) != "tail" {
		t.Errorf("拼装出来的对象不对：长度 %d", w.Body.Len())
	}
	if w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("分片对象的 Content-Type 应当沿用创建时的：%q", w.Header().Get("Content-Type"))
	}
	wantError(t, do(t, h, http.MethodGet, "/big/data.bin?uploadId="+id, "", rwAK, rwSK, nil), 404, "NoSuchUpload")

	// 放弃上传。
	id2 := parseUpload(t, mustDo(t, h, http.MethodPost, "/big/abort.bin?uploads", "", rwAK, rwSK, nil))
	mustDo(t, h, http.MethodPut, "/big/abort.bin?uploadId="+id2+"&partNumber=1", "abc", rwAK, rwSK, nil)
	if w := do(t, h, http.MethodDelete, "/big/abort.bin?uploadId="+id2, "", rwAK, rwSK, nil); w.Code != 204 {
		t.Errorf("放弃上传应当 204：%d %s", w.Code, w.Body.String())
	}
	wantError(t, do(t, h, http.MethodGet, "/big/abort.bin?uploadId="+id2, "", rwAK, rwSK, nil), 404, "NoSuchUpload")
	if out := parseList(t, mustDo(t, h, http.MethodGet, "/big", "", rwAK, rwSK, nil)); len(out.Contents) != 1 {
		t.Errorf("放弃后不该留下对象：%+v", out.Contents)
	}

	// 除了最后一片，每片至少 5 MiB。
	id3 := parseUpload(t, mustDo(t, h, http.MethodPost, "/big/small.bin?uploads", "", rwAK, rwSK, nil))
	putBytes(t, h, fmt.Sprintf("/big/small.bin?uploadId=%s&partNumber=1", id3), []byte("abc"), rwAK, rwSK, nil)
	putBytes(t, h, fmt.Sprintf("/big/small.bin?uploadId=%s&partNumber=2", id3), []byte("def"), rwAK, rwSK, nil)
	se1, se2 := `"`+md5Hex([]byte("abc"))+`"`, `"`+md5Hex([]byte("def"))+`"`
	wantError(t, do(t, h, http.MethodPost, "/big/small.bin?uploadId="+id3, fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part><Part><PartNumber>2</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", se1, se2), rwAK, rwSK, nil), 400, "EntityTooSmall")
}

func TestDeleteObjects(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "bkt", false)
	for _, k := range []string{"a", "b", "c"} {
		mustDo(t, h, http.MethodPut, "/bkt/"+k, k, rwAK, rwSK, nil)
	}
	doc, md5Header := deleteDoc, md5HeaderOf

	// 批量删除必须带 Content-MD5。
	body := doc(false, "a", "b", "zzz")
	wantError(t, do(t, h, http.MethodPost, "/bkt?delete", body, rwAK, rwSK, nil), 400, "InvalidArgument")
	wantError(t, do(t, h, http.MethodPost, "/bkt?delete", body, rwAK, rwSK, map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, md5.Size))}), 400, "BadDigest")
	wantError(t, do(t, h, http.MethodPost, "/bkt?delete", "<Delete>", rwAK, rwSK, nil), 400, "InvalidArgument")
	wantError(t, do(t, h, http.MethodPost, "/bkt?delete", "<Delete></Delete>", rwAK, rwSK, md5Header("<Delete></Delete>")), 400, "MalformedXML")
	wantError(t, do(t, h, http.MethodPost, "/bkt?delete", doc(false, "a"), adminAK, adminSK, map[string]string{"Content-MD5": "!!!!"}), 400, "InvalidDigest")

	w := mustDo(t, h, http.MethodPost, "/bkt?delete", body, rwAK, rwSK, md5Header(body))
	var out DeleteResult
	if err := xml.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Deleted) != 3 || out.Deleted[2].Key != "zzz" || len(out.Error) != 0 {
		t.Fatalf("批量删除的响应不对：%s %v", w.Body.String(), err)
	}
	wantError(t, do(t, h, http.MethodGet, "/bkt/a", "", rwAK, rwSK, nil), 404, "NoSuchKey")
	wantError(t, do(t, h, http.MethodGet, "/bkt/b", "", rwAK, rwSK, nil), 404, "NoSuchKey")

	// Quiet 模式不回已删除的清单。
	quiet := doc(true, "c")
	w = mustDo(t, h, http.MethodPost, "/bkt?delete", quiet, rwAK, rwSK, md5Header(quiet))
	var quietOut DeleteResult
	if err := xml.Unmarshal(w.Body.Bytes(), &quietOut); err != nil || len(quietOut.Deleted) != 0 || len(quietOut.Error) != 0 {
		t.Fatalf("Quiet 模式的响应不对：%s %v", w.Body.String(), err)
	}
	wantError(t, do(t, h, http.MethodGet, "/bkt/c", "", rwAK, rwSK, nil), 404, "NoSuchKey")
	wantError(t, do(t, h, http.MethodPost, "/nope?delete", doc(false, "a"), rwAK, rwSK, md5Header(doc(false, "a"))), 404, "NoSuchBucket")
}

// deleteDoc 拼一个批量删除的请求体；quiet 为 true 时服务端不回已删除的清单。
func deleteDoc(quiet bool, keys ...string) string {
	var b strings.Builder
	b.WriteString("<Delete>")
	if quiet {
		b.WriteString("<Quiet>true</Quiet>")
	}
	for _, k := range keys {
		fmt.Fprintf(&b, "<Object><Key>%s</Key></Object>", k)
	}
	b.WriteString("</Delete>")
	return b.String()
}

// md5HeaderOf 算出 body 对应的 Content-MD5 头，批量删除必须带。
func md5HeaderOf(body string) map[string]string {
	sum := md5.Sum([]byte(body))
	return map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])}
}

// 批量删除的清单里同一个对象名写了两遍：只删一次，结果里也只列一次。
func TestDeleteObjectsListsADuplicatedKeyOnce(t *testing.T) {
	h := newTestHandler(t)
	mustDo(t, h, http.MethodPut, "/bkt", "", adminAK, adminSK, nil)
	mustDo(t, h, http.MethodPut, "/bkt/dup", "x", rwAK, rwSK, nil)
	body := "<Delete><Object><Key>dup</Key></Object><Object><Key>gone</Key></Object><Object><Key>dup</Key></Object><Object><Key>gone</Key></Object></Delete>"
	w := mustDo(t, h, http.MethodPost, "/bkt?delete", body, rwAK, rwSK, md5HeaderOf(body))
	if n := strings.Count(w.Body.String(), "<Key>dup</Key>"); n != 1 {
		t.Errorf("dup 在结果里应当只列一次，实际 %d 次：%s", n, w.Body.String())
	}
	if n := strings.Count(w.Body.String(), "<Key>gone</Key>"); n != 1 {
		t.Errorf("本来就不在的 gone 在结果里应当只列一次，实际 %d 次：%s", n, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "<Error>") {
		t.Errorf("不该有出错的对象：%s", w.Body.String())
	}
	wantError(t, do(t, h, http.MethodGet, "/bkt/dup", "", rwAK, rwSK, nil), 404, "NoSuchKey")
}

// 只被授权某个前缀的密钥走批量删除时，前缀外的对象要逐个被拒，前缀内的照常删。
func TestDeleteObjectsRespectsPrefix(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "priv", false)
	for _, k := range []string{"imgs/a.png", "imgs/sub/b.png", "secret.txt", "imgs-backup/c.png"} {
		mustDo(t, h, http.MethodPut, "/priv/"+k, k, rwAK, rwSK, nil)
	}
	// 删单个对象本来就受前缀限制。
	wantError(t, do(t, h, http.MethodDelete, "/priv/secret.txt", "", singleAK, singleSK, nil), 403, "AccessDenied")

	// "imgs/" 罩不住 "imgs-backup/…"：结尾的斜杠是有意义的。
	body := deleteDoc(false, "imgs/a.png", "secret.txt", "imgs-backup/c.png")
	w := mustDo(t, h, http.MethodPost, "/priv?delete", body, singleAK, singleSK, md5HeaderOf(body))
	var out DeleteResult
	if err := xml.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("批量删除的响应不是 XML：%s", w.Body.String())
	}
	if len(out.Deleted) != 1 || out.Deleted[0].Key != "imgs/a.png" {
		t.Errorf("前缀内的对象应当被删掉：%+v", out.Deleted)
	}
	var denied []string
	for _, e := range out.Error {
		if e.Code != "AccessDenied" {
			t.Errorf("越界的对象应当报 AccessDenied，得到 %+v", e)
		}
		denied = append(denied, e.Key)
	}
	if strings.Join(denied, ",") != "secret.txt,imgs-backup/c.png" {
		t.Errorf("被拒的对象不对：%v", denied)
	}
	// 被拒的对象原样还在，没被这次请求动过。
	for _, k := range []string{"secret.txt", "imgs-backup/c.png", "imgs/sub/b.png"} {
		mustDo(t, h, http.MethodGet, "/priv/"+k, "", rwAK, rwSK, nil)
	}
	wantError(t, do(t, h, http.MethodGet, "/priv/imgs/a.png", "", rwAK, rwSK, nil), 404, "NoSuchKey")

	// 在这个桶上没有写权限的密钥：整批请求就进不来，不会走到逐个判定。
	body = deleteDoc(false, "secret.txt")
	wantError(t, do(t, h, http.MethodPost, "/priv?delete", body, roAK, roSK, md5HeaderOf(body)), 403, "AccessDenied")
}

// awsChunked 把 data 编成带逐片签名的 aws-chunked 请求体，并把相关的头配好。
func awsChunked(t *testing.T, r *http.Request, ak, sk string, data []byte, chunkSize int) []byte {
	t.Helper()
	Sign(r, ak, sk, testRegion, streamSigned, time.Now())
	sig, err := extractSignature(r, r.URL.Query())
	if err != nil {
		t.Fatal(err)
	}
	key := deriveKey(sk, sig.cred)
	amz, scope := sig.amzDate.Format(amzTimeFormat), sig.cred.scope()
	prev := strings.ToLower(sig.sig)
	var b bytes.Buffer
	sign := func(chunkHash string) string {
		sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + amz + "\n" + scope + "\n" + prev + "\n" + emptySHA256 + "\n" + chunkHash
		s := hex.EncodeToString(hmacSHA256(key, []byte(sts)))
		prev = s
		return s
	}
	for off := 0; off < len(data); off += chunkSize {
		end := min(off+chunkSize, len(data))
		chunk := data[off:end]
		fmt.Fprintf(&b, "%x;chunk-signature=%s\r\n", len(chunk), sign(sha256Hex(string(chunk))))
		b.Write(chunk)
		b.WriteString("\r\n")
	}
	fmt.Fprintf(&b, "0;chunk-signature=%s\r\n\r\n", sign(emptySHA256))
	setChunkedHeaders(r, &b, len(data))
	return b.Bytes()
}

func setChunkedHeaders(r *http.Request, body *bytes.Buffer, decodedLen int) {
	r.Header.Set("Content-Encoding", "aws-chunked")
	r.Header.Set("x-amz-decoded-content-length", strconv.Itoa(decodedLen))
	r.Body = io.NopCloser(bytes.NewReader(body.Bytes()))
	r.ContentLength = int64(body.Len())
}

// awsChunkedTrailer 编出不带逐片签名、校验和放在尾部头里的请求体，返回编好的字节。
// signed 为真时尾部头再带一个总签名。
func awsChunkedTrailer(t *testing.T, r *http.Request, ak, sk string, data []byte, payload string, trailer map[string]string, signed bool) []byte {
	t.Helper()
	Sign(r, ak, sk, testRegion, payload, time.Now())
	var b bytes.Buffer
	fmt.Fprintf(&b, "%x\r\n", len(data))
	b.Write(data)
	b.WriteString("\r\n0\r\n")
	// 尾部头按名字排序写出；总签名永远排在最后。
	names := make([]string, 0, len(trailer))
	for name := range trailer {
		names = append(names, name)
	}
	sort.Strings(names)
	var canonical strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%s:%s\r\n", name, trailer[name])
		fmt.Fprintf(&canonical, "%s:%s\n", name, trailer[name])
	}
	if signed {
		sig, err := extractSignature(r, r.URL.Query())
		if err != nil {
			t.Fatal(err)
		}
		sts := "AWS4-HMAC-SHA256-TRAILER\n" + sig.amzDate.Format(amzTimeFormat) + "\n" + sig.cred.scope() + "\n" + strings.ToLower(sig.sig) + "\n" + sha256Hex(canonical.String())
		fmt.Fprintf(&b, "x-amz-trailer-signature:%s\r\n", hex.EncodeToString(hmacSHA256(deriveKey(sk, sig.cred), []byte(sts))))
	}
	b.WriteString("\r\n")
	setChunkedHeaders(r, &b, len(data))
	return b.Bytes()
}

// awsChunkedHybrid 编出带逐片签名、尾部又带总签名的请求体：规范里不这么发，
// 但万一有客户端这么做了，两个签名都得验过才算数。
func awsChunkedHybrid(t *testing.T, r *http.Request, ak, sk string, data []byte, chunkSize int, trailer map[string]string) {
	t.Helper()
	Sign(r, ak, sk, testRegion, streamSignedTrailer, time.Now())
	sig, err := extractSignature(r, r.URL.Query())
	if err != nil {
		t.Fatal(err)
	}
	key := deriveKey(sk, sig.cred)
	amz, scope := sig.amzDate.Format(amzTimeFormat), sig.cred.scope()
	prev := strings.ToLower(sig.sig)
	var b bytes.Buffer
	for off := 0; off < len(data); off += chunkSize {
		chunk := data[off:min(off+chunkSize, len(data))]
		sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + amz + "\n" + scope + "\n" + prev + "\n" + emptySHA256 + "\n" + sha256Hex(string(chunk))
		prev = hex.EncodeToString(hmacSHA256(key, []byte(sts)))
		fmt.Fprintf(&b, "%x;chunk-signature=%s\r\n", len(chunk), prev)
		b.Write(chunk)
		b.WriteString("\r\n")
	}
	sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + amz + "\n" + scope + "\n" + prev + "\n" + emptySHA256 + "\n" + emptySHA256
	prev = hex.EncodeToString(hmacSHA256(key, []byte(sts)))
	fmt.Fprintf(&b, "0;chunk-signature=%s\r\n", prev)
	names := make([]string, 0, len(trailer))
	for name := range trailer {
		names = append(names, name)
	}
	sort.Strings(names)
	var canonical strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%s:%s\r\n", name, trailer[name])
		fmt.Fprintf(&canonical, "%s:%s\n", name, trailer[name])
	}
	sts = "AWS4-HMAC-SHA256-TRAILER\n" + amz + "\n" + scope + "\n" + prev + "\n" + sha256Hex(canonical.String())
	fmt.Fprintf(&b, "x-amz-trailer-signature:%s\r\n\r\n", hex.EncodeToString(hmacSHA256(key, []byte(sts))))
	setChunkedHeaders(r, &b, len(data))
}

func TestChunkedUpload(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "bkt", false)
	data := bytes.Repeat([]byte("0123456789abcdef"), 8192) // 128 KiB，跨好几个读缓冲

	// 带逐片签名的上传。
	r := httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/chunked", nil)
	awsChunked(t, r, rwAK, rwSK, data, 70000)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || w.Header().Get("ETag") != `"`+md5Hex(data)+`"` {
		t.Fatalf("aws-chunked 上传失败：%d %s", w.Code, w.Body.String())
	}
	w = mustDo(t, h, http.MethodGet, "/bkt/chunked", "", rwAK, rwSK, nil)
	if !bytes.Equal(w.Body.Bytes(), data) {
		t.Errorf("aws-chunked 上传的内容读回不对：长度 %d", w.Body.Len())
	}
	if w.Header().Get("Content-Encoding") != "" {
		t.Errorf("aws-chunked 只是传输编码，不该存成 Content-Encoding：%q", w.Header().Get("Content-Encoding"))
	}

	// 有一片签名不对。
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/tampered", nil)
	encoded := awsChunked(t, r, rwAK, rwSK, data, 70000)
	encoded[len(encoded)-12] ^= 1 // 末尾那一片的签名
	r.Body = io.NopCloser(bytes.NewReader(encoded))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 403, "SignatureDoesNotMatch")
	wantError(t, do(t, h, http.MethodGet, "/bkt/tampered", "", adminAK, adminSK, nil), 404, "NoSuchKey")

	// 尾部头里放校验和（新 SDK 的默认做法）。
	crc := base64.StdEncoding.EncodeToString(crc32sum(data))
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/trailer", nil)
	r.Header.Set("x-amz-trailer", "x-amz-checksum-crc32")
	awsChunkedTrailer(t, r, rwAK, rwSK, data, streamUnsignedTrailer, map[string]string{"x-amz-checksum-crc32": crc}, false)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("带尾部校验和的上传失败：%d %s", w.Code, w.Body.String())
	}
	// 约定了校验和却没带。
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/notrailer", nil)
	r.Header.Set("x-amz-trailer", "x-amz-checksum-crc32")
	awsChunkedTrailer(t, r, rwAK, rwSK, data, streamUnsignedTrailer, nil, false)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 400, "InvalidRequest")
	wantError(t, do(t, h, http.MethodGet, "/bkt/notrailer", "", adminAK, adminSK, nil), 404, "NoSuchKey")
	// 校验和不对。
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/badcrc", nil)
	r.Header.Set("x-amz-trailer", "x-amz-checksum-crc32")
	awsChunkedTrailer(t, r, rwAK, rwSK, data, streamUnsignedTrailer, map[string]string{"x-amz-checksum-crc32": base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})}, false)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 400, "BadDigest")

	// 尾部头带总签名。
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/signedtrailer", nil)
	r.Header.Set("x-amz-trailer", "x-amz-checksum-crc32")
	awsChunkedTrailer(t, r, rwAK, rwSK, data, streamSignedTrailer, map[string]string{"x-amz-checksum-crc32": crc}, true)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("带尾部签名的上传失败：%d %s", w.Code, w.Body.String())
	}
	w = mustDo(t, h, http.MethodGet, "/bkt/signedtrailer", "", rwAK, rwSK, nil)
	if !bytes.Equal(w.Body.Bytes(), data) {
		t.Errorf("带尾部签名的上传内容读回不对：长度 %d", w.Body.Len())
	}
	// 总签名不对：内容都收完了才发现，这时对象不能留下来。
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/badtrailer", nil)
	r.Header.Set("x-amz-trailer", "x-amz-checksum-crc32")
	encoded = awsChunkedTrailer(t, r, rwAK, rwSK, data, streamSignedTrailer, map[string]string{"x-amz-checksum-crc32": crc}, true)
	encoded[len(encoded)-5] ^= 1
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 403, "SignatureDoesNotMatch")
	wantError(t, do(t, h, http.MethodGet, "/bkt/badtrailer", "", adminAK, adminSK, nil), 404, "NoSuchKey")
	// 约定了总签名却没带。
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/notrailer", nil)
	r.Header.Set("x-amz-trailer", "x-amz-checksum-crc32")
	awsChunkedTrailer(t, r, rwAK, rwSK, data, streamSignedTrailer, map[string]string{"x-amz-checksum-crc32": crc}, false)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 403, "SignatureDoesNotMatch")
	// 逐片签名和总签名都带。
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/hybrid", nil)
	r.Header.Set("x-amz-trailer", "x-amz-checksum-crc32")
	awsChunkedHybrid(t, r, rwAK, rwSK, data, 70000, map[string]string{"x-amz-checksum-crc32": crc})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("逐片签名加总签名的上传失败：%d %s", w.Code, w.Body.String())
	}

	// 请求头里的校验和。
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/crc", bytes.NewReader(data))
	r.Header.Set("x-amz-checksum-crc32", crc)
	sum := sha256.Sum256(data)
	Sign(r, rwAK, rwSK, testRegion, hex.EncodeToString(sum[:]), time.Now())
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Errorf("带 CRC32 的上传失败：%d %s", w.Code, w.Body.String())
	}
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/badcrc2", bytes.NewReader(data))
	r.Header.Set("x-amz-checksum-crc32", base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4}))
	Sign(r, rwAK, rwSK, testRegion, hex.EncodeToString(sum[:]), time.Now())
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 400, "BadDigest")
	// 校验和不对的那一份不登记：新对象读不到。
	if w = do(t, h, http.MethodGet, "/bkt/badcrc2", "", rwAK, rwSK, nil); w.Code != 404 {
		t.Errorf("校验和不对的那一份不该留下：GET 回 %d", w.Code)
	}
	// 覆盖上传时校验和不对：旧的那一份原样留着。
	over := []byte("overwritten with a wrong checksum")
	osum := sha256.Sum256(over)
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/crc", bytes.NewReader(over))
	r.Header.Set("x-amz-checksum-crc32", base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4}))
	Sign(r, rwAK, rwSK, testRegion, hex.EncodeToString(osum[:]), time.Now())
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 400, "BadDigest")
	w = do(t, h, http.MethodGet, "/bkt/crc", "", rwAK, rwSK, nil)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data) {
		t.Errorf("覆盖上传的校验和不对时旧的那一份要原样留着：GET 回 %d、%d 字节，原来是 %d 字节", w.Code, w.Body.Len(), len(data))
	}
	r = httptest.NewRequest(http.MethodPut, "http://s3.test/bkt/badcrc3", bytes.NewReader(data))
	r.Header.Set("x-amz-checksum-crc32", "not base64!")
	Sign(r, rwAK, rwSK, testRegion, hex.EncodeToString(sum[:]), time.Now())
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 400, "InvalidArgument")

	// 分片上传同理：校验和不对的那一片不存。
	w = mustDo(t, h, http.MethodPost, "/bkt/part?uploads", "", rwAK, rwSK, nil)
	started := w.Body.String()
	a, z := strings.Index(started, "<UploadId>"), strings.Index(started, "</UploadId>")
	if a < 0 || z < a {
		t.Fatalf("拿不到上传号：%s", started)
	}
	upload := started[a+len("<UploadId>") : z]
	w = do(t, h, http.MethodPut, "/bkt/part?uploadId="+upload+"&partNumber=1", "a part whose checksum is wrong", rwAK, rwSK,
		map[string]string{"x-amz-checksum-crc32": base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})})
	wantError(t, w, 400, "BadDigest")
	w = do(t, h, http.MethodGet, "/bkt/part?uploadId="+upload, "", rwAK, rwSK, nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "<PartNumber>") {
		t.Errorf("校验和不对的那一片不该存下来：列分片回 %d %s", w.Code, w.Body.String())
	}
}

// 写入上的条件请求头。条件不成立时什么都不写、回 S3 规定的状态码，同名的旧对象原样留着；
// 条件在提交的那一步判断，所以带着条件的 PUT 不会悄悄盖掉别人刚写的东西。
func TestWritesHonorIfMatchAndIfNoneMatch(t *testing.T) {
	h := newTestHandler(t)
	mustDo(t, h, http.MethodPut, "/bkt", "", adminAK, adminSK, nil)
	const one, two, three = "version one", "version two", "version three"
	at := func(key string) (string, string) {
		t.Helper()
		w := mustDo(t, h, http.MethodGet, "/bkt/"+key, "", rwAK, rwSK, nil)
		return w.Body.String(), w.Header().Get("ETag")
	}
	w := mustDo(t, h, http.MethodPut, "/bkt/doc", one, rwAK, rwSK, nil)
	e1 := w.Header().Get("ETag")

	// 位置上没有对象时，要求「有对象」的条件不成立。
	wantError(t, do(t, h, http.MethodPut, "/bkt/fresh", two, rwAK, rwSK, map[string]string{"If-Match": "*"}), 412, "PreconditionFailed")
	wantError(t, do(t, h, http.MethodGet, "/bkt/fresh", "", rwAK, rwSK, nil), 404, "NoSuchKey")
	mustDo(t, h, http.MethodPut, "/bkt/fresh", two, rwAK, rwSK, map[string]string{"If-None-Match": "*"})

	// 位置上有对象时，要求「没有对象」、或者 ETag 对不上的条件不成立；旧的那一份原样留着。
	wantError(t, do(t, h, http.MethodPut, "/bkt/doc", two, rwAK, rwSK, map[string]string{"If-None-Match": "*"}), 409, "ConditionalRequestConflict")
	wantError(t, do(t, h, http.MethodPut, "/bkt/doc", two, rwAK, rwSK, map[string]string{"If-None-Match": e1}), 412, "PreconditionFailed")
	wantError(t, do(t, h, http.MethodPut, "/bkt/doc", two, rwAK, rwSK, map[string]string{"If-Match": `"00000000000000000000000000000000"`}), 412, "PreconditionFailed")
	if body, etag := at("doc"); body != one || etag != e1 {
		t.Fatalf("条件不成立的写入之后旧的那一份要原样留着：%q %s", body, etag)
	}

	// 条件成立才写。
	w = mustDo(t, h, http.MethodPut, "/bkt/doc", two, rwAK, rwSK, map[string]string{"If-Match": e1, "If-None-Match": `"ffffffffffffffffffffffffffffffff"`})
	e2 := w.Header().Get("ETag")
	if body, _ := at("doc"); body != two || e2 == e1 {
		t.Fatalf("条件成立时要写进去：%q，ETag %s → %s", body, e1, e2)
	}
	w = mustDo(t, h, http.MethodPut, "/bkt/doc", three, rwAK, rwSK, map[string]string{"If-None-Match": e1})
	if body, _ := at("doc"); body != three {
		t.Fatalf("If-None-Match 是旧的 ETag 时新的一份不算命中，应当写进去：%q", body)
	}

	// 复制到目标位置上的条件：不成立一律 412，目标位置上什么都没有。
	wantError(t, do(t, h, http.MethodPut, "/bkt/copy", "", rwAK, rwSK,
		map[string]string{"X-Amz-Copy-Source": "/bkt/doc", "If-Match": `"00000000000000000000000000000000"`}), 412, "PreconditionFailed")
	wantError(t, do(t, h, http.MethodGet, "/bkt/copy", "", rwAK, rwSK, nil), 404, "NoSuchKey")
	mustDo(t, h, http.MethodPut, "/bkt/copy", "", rwAK, rwSK, map[string]string{"X-Amz-Copy-Source": "/bkt/doc", "If-None-Match": "*"})
	if body, _ := at("copy"); body != three {
		t.Fatalf("目标位置上没有对象时条件成立，复制要做成：%q", body)
	}
	// 目标位置上已经有对象：If-None-Match: * 不成立，原来那一份原样留着。
	wantError(t, do(t, h, http.MethodPut, "/bkt/copy", "", rwAK, rwSK,
		map[string]string{"X-Amz-Copy-Source": "/bkt/fresh", "If-None-Match": "*"}), 412, "PreconditionFailed")
	if body, _ := at("copy"); body != three {
		t.Fatalf("条件不成立的复制之后目标位置上原来那一份要原样留着：%q", body)
	}

	// 按时间的两个条件头在写入上不支持：明说，不悄悄照常写。
	wantError(t, do(t, h, http.MethodPut, "/bkt/doc", one, rwAK, rwSK,
		map[string]string{"If-Unmodified-Since": time.Now().UTC().Format(http.TimeFormat)}), 501, "NotImplemented")
	wantError(t, do(t, h, http.MethodPut, "/bkt/doc", one, rwAK, rwSK, map[string]string{"If-Modified-Since": "Wed, 21 Oct 2015 07:28:00 GMT"}), 501, "NotImplemented")
	if body, _ := at("doc"); body != three {
		t.Fatalf("说了不支持的条件头时不该写：%q", body)
	}
}

func crc32sum(b []byte) []byte {
	v := crc32.ChecksumIEEE(b)
	return []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
}
