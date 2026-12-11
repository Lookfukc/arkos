package console

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// built 模拟一份前端构建产物：首页、带哈希名的脚本、图标。
var built = fstest.MapFS{
	"index.html":           &fstest.MapFile{Data: []byte("<!doctype html><title>arkos</title>")},
	"assets/app-abc123.js": &fstest.MapFile{Data: []byte("console.log(1)")},
	"favicon.svg":          &fstest.MapFile{Data: []byte("<svg/>")},
}

func get(h http.Handler, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	return w
}

func TestNotBuilt(t *testing.T) {
	h := handler(fstest.MapFS{".gitkeep": &fstest.MapFile{}}, false)
	w := get(h, "/")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "npm run build") {
		t.Fatalf("没构建时应当给 503 和一句说明，实际 %d：%q", w.Code, w.Body.String())
	}
}

func TestStaticAndSPAFallback(t *testing.T) {
	h := handler(built, true)

	// 静态文件原样返回；带哈希名的脚本可以长缓存，其余文件不特殊处理。
	if w := get(h, "/assets/app-abc123.js"); w.Code != 200 || w.Body.String() != "console.log(1)" ||
		w.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("脚本文件不对：%d %q %q", w.Code, w.Body.String(), w.Header().Get("Cache-Control"))
	}
	if w := get(h, "/favicon.svg"); w.Code != 200 || w.Header().Get("Cache-Control") != "" {
		t.Fatalf("图标不对：%d %q", w.Code, w.Header().Get("Cache-Control"))
	}

	// 首页和前端路由都回 index.html，并且不缓存。
	for _, p := range []string{"/", "/buckets", "/buckets/photos/objects", "/login?next=%2Fbuckets"} {
		w := get(h, p)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "<title>arkos</title>") || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s 应当回首页且不缓存，实际 %d %q %q", p, w.Code, w.Body.String(), w.Header().Get("Cache-Control"))
		}
	}

	// 目录不给列表：带斜杠的目录地址 404，不带斜杠的交给前端路由。
	if w := get(h, "/assets/"); w.Code != http.StatusNotFound {
		t.Fatalf("目录地址应当 404，实际 %d：%q", w.Code, w.Body.String())
	}
	if w := get(h, "/assets"); w.Code != 200 || !strings.Contains(w.Body.String(), "arkos") {
		t.Fatalf("不带斜杠的应当回首页，实际 %d", w.Code)
	}

	// 找不到的、也不像前端路由的资源文件，回的是文件服务器自己的 404，而不是首页——
	// 否则浏览器会把一段 HTML 当脚本或样式去解析，报出莫名其妙的错。
	if w := get(h, "/assets/missing.js"); w.Code != http.StatusNotFound {
		t.Fatalf("不存在的资源应当 404，实际 %d", w.Code)
	}
}

func TestEmbeddedDist(t *testing.T) {
	// 仓库里的 dist 至少要有占位文件，embed 才编得过；没构建时 Ready 为假。
	if _, err := distFS.Open(".gitkeep"); err != nil {
		t.Fatalf("dist/.gitkeep 应当嵌在二进制里：%v", err)
	}
	if Ready() && !strings.HasPrefix(get(Handler(), "/").Body.String(), "<") {
		t.Fatal("Ready 为真时首页应当是 HTML")
	}
}
