package s3

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Lookfukc/arkos/internal/logging"
	"github.com/Lookfukc/arkos/internal/metrics"
)

// 请求号写进响应头，同一个请求的日志都带上它，指标也记下来。
func TestRequestIDIsInEveryRequestLog(t *testing.T) {
	h := newTestHandler(t)
	newBucket(t, h, "pub", true)
	if w := do(t, h, http.MethodPut, "/pub/hello.txt", "hello", adminAK, adminSK, nil); w.Code != http.StatusOK {
		t.Fatalf("准备一个对象失败: HTTP %d %s", w.Code, w.Body.String())
	}
	var logs bytes.Buffer
	h.log = logging.NewWriter(&logs, "debug", "text")
	reg := &metrics.Registry{}
	h.SetMeter(metrics.NewHTTP(reg))

	w := do(t, h, http.MethodGet, "/pub/hello.txt", "", "", "", nil)
	id := w.Header().Get("x-amz-request-id")
	if len(id) != 24 {
		t.Fatalf("响应头里要有请求号，实际 %q", id)
	}
	line := logs.String()
	if w.Code != http.StatusOK || !strings.Contains(line, "S3 请求") || !strings.Contains(line, "req="+id) {
		t.Fatalf("请求日志要带上请求号（状态 %d，日志 %q）", w.Code, line)
	}

	out := scrapeMetrics(reg)
	if !strings.Contains(out, `arkos_http_requests_total{port="s3",op="GetObject",code="200"} 1`) ||
		!strings.Contains(out, "arkos_s3_response_bytes_total 5") || !strings.Contains(out, "arkos_s3_request_duration_seconds_count 1") {
		t.Fatalf("指标里要有这次读取和发出的字节:\n%s", out)
	}

	// 签名不对的请求：按操作名和状态码记下。
	w = do(t, h, http.MethodGet, "/pub/missing.txt", "", "no-such-key", "no-such-secret", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("签名不对要回 403，实际 %d", w.Code)
	}
	out = scrapeMetrics(reg)
	if !strings.Contains(out, `arkos_http_requests_total{port="s3",op="GetObject",code="403"} 1`) ||
		!strings.Contains(out, "arkos_s3_request_duration_seconds_count 2") {
		t.Fatalf("指标里要有这次请求:\n%s", out)
	}
}

func scrapeMetrics(r *metrics.Registry) string {
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}
