package s3

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestPresignOnlyIdentity 管理口登记的内部身份只能用来签预签名链接：
// 链接本身好用（私有桶也读得到、也传得上去），但拿同一对密钥直接签普通请求，什么操作都不认。
func TestPresignOnlyIdentity(t *testing.T) {
	h := newTestHandler(t)
	const cAK, cSK = "console-internal", "console-secret"
	h.SetPresignKey(cAK, cSK)
	newBucket(t, h, "priv", false)
	mustDo(t, h, http.MethodPut, "/priv/a.txt", "private", adminAK, adminSK, nil)

	target := func(method, path string) string {
		t.Helper()
		raw, err := Presign(method, "http://s3.test"+path, cAK, cSK, testRegion, time.Hour, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimPrefix(raw, "http://s3.test")
	}

	// 签出来的链接能用。
	w := do(t, h, http.MethodGet, target(http.MethodGet, "/priv/a.txt"), "", "", "", nil)
	if w.Code != 200 || w.Body.String() != "private" {
		t.Fatalf("内部身份签出的下载链接应当能读：%d %q", w.Code, w.Body.String())
	}
	w = do(t, h, http.MethodPut, target(http.MethodPut, "/priv/b.txt"), "uploaded by link", "", "", nil)
	if w.Code != 200 {
		t.Fatalf("内部身份签出的上传链接应当能用：%d %s", w.Code, w.Body.String())
	}
	w = do(t, h, http.MethodGet, "/priv/b.txt", "", adminAK, adminSK, nil)
	if w.Code != 200 || w.Body.String() != "uploaded by link" {
		t.Fatalf("经链接传上去的内容不对：%d %q", w.Code, w.Body.String())
	}

	// 同一对密钥拿来签普通请求：读、写、列桶都不行，而且回的是「身份不认识」，不是「权限不够」——
	// 它压根不是一把可以使用的密钥。
	for _, r := range []struct{ method, path, body string }{
		{http.MethodGet, "/priv/a.txt", ""},
		{http.MethodPut, "/priv/c.txt", "x"},
		{http.MethodDelete, "/priv/a.txt", ""},
		{http.MethodGet, "/", ""},
		{http.MethodPut, "/priv", ""},
	} {
		wantError(t, do(t, h, r.method, r.path, r.body, cAK, cSK, nil), http.StatusForbidden, "InvalidAccessKeyId")
	}

	// 不登记内部身份时，这对密钥什么也不是：和随便编的一把密钥一样。
	fresh := newTestHandler(t)
	wantError(t, do(t, fresh, http.MethodGet, "/", "", cAK, cSK, nil), http.StatusForbidden, "InvalidAccessKeyId")
}
