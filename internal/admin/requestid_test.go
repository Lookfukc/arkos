package admin

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/Lookfukc/arkos/internal/logging"
	"github.com/Lookfukc/arkos/internal/metrics"
)

var hexRequestID = regexp.MustCompile(`^[0-9a-f]{24}$`)

// 请求号：客户端带了合规的就沿用并写回响应头，没带或不合规的就新生成一个；
// 这个请求的日志带上它；指标按接口记下来，探活和就绪检查不记。
func TestRequestIDIsEchoedAndLogged(t *testing.T) {
	en := newEnv(t)
	var logs bytes.Buffer
	en.srv.log = logging.NewWriter(&logs, "info", "text")
	reg := &metrics.Registry{}
	en.srv.SetMeter(metrics.NewHTTP(reg))

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("X-Request-Id", "trace-0001")
	if got := en.serveRaw(req).Header().Get("X-Request-Id"); got != "trace-0001" {
		t.Fatalf("合规的请求号要沿用，实际 %q", got)
	}
	for _, bad := range []string{"", "short", "too long " + strings.Repeat("x", 70), "has space", "汉字请求号啊"} {
		req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set("X-Request-Id", bad)
		if got := en.serveRaw(req).Header().Get("X-Request-Id"); !hexRequestID.MatchString(got) || got == bad {
			t.Fatalf("不合规的请求号 %q 要换成新的 24 位十六进制，实际 %q", bad, got)
		}
	}

	// 401 的接口请求：日志里带着请求号。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.Header.Set("X-Request-Id", "trace-0002")
	en.serveRaw(req)
	line := logs.String()
	if !strings.Contains(line, "管理接口请求") || !strings.Contains(line, "req=trace-0002") {
		t.Fatalf("接口请求的日志要带上请求号，实际:\n%s", line)
	}

	out := scrapeForTest(reg)
	if !strings.Contains(out, `arkos_http_requests_total{port="admin",op="api",code="401"} 1`) {
		t.Fatalf("指标里要有这次接口请求:\n%s", out)
	}
	for _, gone := range []string{`op="console"`, `code="200"`} {
		if strings.Contains(out, gone) {
			t.Fatalf("探活和就绪检查不该记进指标，却有 %s:\n%s", gone, out)
		}
	}
	if !strings.Contains(out, "arkos_admin_request_duration_seconds_count 1") {
		t.Fatalf("耗时里也只该有这一次:\n%s", out)
	}
}

func scrapeForTest(r *metrics.Registry) string {
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}
