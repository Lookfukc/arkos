package arkos

import (
	"crypto/hmac"
	"crypto/sha256"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAwsEncode(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"AZaz09-_.~", "AZaz09-_.~"},
		{"a b+c/d", "a%20b%2Bc%2Fd"},
		{":,&$=@;", "%3A%2C%26%24%3D%40%3B"},
		{"中", "%E4%B8%AD"},
	}
	for _, c := range cases {
		if got := awsEncode(c.in); got != c.want {
			t.Errorf("awsEncode(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCanonicalQuery(t *testing.T) {
	q := url.Values{"prefix": {"a b"}, "max-keys": {"1000"}, "marker": {""}}
	if got, want := canonicalQuery(q), "marker=&max-keys=1000&prefix=a%20b"; got != want {
		t.Errorf("canonicalQuery = %q, want %q", got, want)
	}
	if got := canonicalQuery(nil); got != "" {
		t.Errorf("canonicalQuery(nil) = %q, want empty", got)
	}

	// 同一个参数有多个值时按值排序，并且不改动调用方传入的切片
	multi := url.Values{"k": {"2", "1"}}
	if got, want := canonicalQuery(multi), "k=1&k=2"; got != want {
		t.Errorf("canonicalQuery(multi) = %q, want %q", got, want)
	}
	if multi["k"][0] != "2" {
		t.Errorf("canonicalQuery reordered the caller's values: %v", multi["k"])
	}
}

func TestObjectPath(t *testing.T) {
	cases := []struct{ bucket, key, want string }{
		{"b", "a.txt", "/b/a.txt"},
		{"b", "dir/a b+c.txt", "/b/dir/a%20b%2Bc.txt"},
		{"b", "中文/a+b.txt", "/b/%E4%B8%AD%E6%96%87/a%2Bb.txt"},
		{"b", "/leading/slash", "/b/leading/slash"},
		{"b", "a/../b.txt", "/b/b.txt"},
		{"b", "", "/b/"},
	}
	for _, c := range cases {
		if got := objectPath(c.bucket, c.key); got != c.want {
			t.Errorf("objectPath(%q, %q) = %q, want %q", c.bucket, c.key, got, c.want)
		}
	}
}

func TestSha256Hex(t *testing.T) {
	if got, want := sha256Hex(nil), "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"; got != want {
		t.Errorf("sha256Hex(nil) = %q, want %q", got, want)
	}
	if got, want := sha256Hex([]byte("abc")), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"; got != want {
		t.Errorf("sha256Hex(abc) = %q, want %q", got, want)
	}
}

func TestSigningKey(t *testing.T) {
	got := signingKey("secret", "20260102", "us-east-1")
	if len(got) != sha256.Size {
		t.Fatalf("signingKey length = %d, want %d", len(got), sha256.Size)
	}
	// 按 SigV4 的规定逐级推导：日期、区域、服务名（固定为 s3）、结尾的 aws4_request
	k := hmacSHA256([]byte("AWS4secret"), []byte("20260102"))
	k = hmacSHA256(k, []byte("us-east-1"))
	k = hmacSHA256(k, []byte("s3"))
	k = hmacSHA256(k, []byte("aws4_request"))
	if !hmac.Equal(got, k) {
		t.Errorf("signingKey = %x, want %x", got, k)
	}
	// 区域参与推导：换一个区域得到不同的密钥
	if hmac.Equal(got, signingKey("secret", "20260102", "cn-north-1")) {
		t.Error("signingKey does not depend on the region")
	}
}

func TestParseObjectHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
	h.Set("Content-Type", "image/png")
	h.Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
	info := parseObjectHeaders("a.png", h, 12345)
	if info.Key != "a.png" || info.Size != 12345 || info.ETag != "d41d8cd98f00b204e9800998ecf8427e" || info.ContentType != "image/png" {
		t.Errorf("parseObjectHeaders = %+v", info)
	}
	if want := time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC); !info.LastModified.Equal(want) {
		t.Errorf("LastModified = %v, want %v", info.LastModified, want)
	}

	// 缺少可选的头时不出错
	empty := parseObjectHeaders("b", http.Header{}, -1)
	if empty.ETag != "" || empty.ContentType != "" || !empty.LastModified.IsZero() || empty.Size != -1 {
		t.Errorf("parseObjectHeaders(empty) = %+v", empty)
	}
}

func TestCheckResp(t *testing.T) {
	for _, code := range []int{200, 201, 204, 299} {
		if err := checkResp(&http.Response{StatusCode: code, Body: http.NoBody}); err != nil {
			t.Errorf("checkResp(%d) = %v, want nil", code, err)
		}
	}
	err := checkResp(&http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("<Error><Message>denied</Message></Error>\n"))})
	if err == nil || err.Error() != "arkos: HTTP 403: <Error><Message>denied</Message></Error>" {
		t.Errorf("checkResp(403) = %v", err)
	}

	// 响应体只读前 4096 字节
	long := strings.Repeat("x", 5000)
	err = checkResp(&http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(long))})
	if err == nil || len(err.Error()) > len("arkos: HTTP 500: ")+4096 {
		t.Errorf("checkResp(500, long body) length = %d", len(err.Error()))
	}
}
