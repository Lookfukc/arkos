package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func scrape(r *Registry) string {
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

func TestTextFormat(t *testing.T) {
	var r Registry
	r.Counter("arkos_test_total", "Test counter.").Add(3)
	g := 1.5
	r.Gauge("arkos_test_gauge", "Test gauge.", func() float64 { return g })
	l := r.LabeledCounter("arkos_test_labeled", "Labeled counter.", "port", "op")
	l.With("s3", "GetObject").Add(2)
	l.With("admin", "api").Add(1)
	h := r.Histogram("arkos_test_seconds", "Test duration.")
	h.Observe(3 * time.Millisecond)
	h.Observe(70 * time.Second)
	r.Add("arkos_test_info", "gauge", "Test info.", func(w io.Writer) {
		writeSample(w, "arkos_test_info", []label{{"version", "1.2.3"}}, 1)
	})
	r.OptionalGauge("arkos_test_optional", "Maybe absent.", func() (float64, bool) { return 0, false })
	want := `# HELP arkos_test_total Test counter.
# TYPE arkos_test_total counter
arkos_test_total 3
# HELP arkos_test_gauge Test gauge.
# TYPE arkos_test_gauge gauge
arkos_test_gauge 1.5
# HELP arkos_test_labeled Labeled counter.
# TYPE arkos_test_labeled counter
arkos_test_labeled{port="admin",op="api"} 1
arkos_test_labeled{port="s3",op="GetObject"} 2
# HELP arkos_test_seconds Test duration.
# TYPE arkos_test_seconds histogram
arkos_test_seconds_bucket{le="0.005"} 1
arkos_test_seconds_bucket{le="0.01"} 1
arkos_test_seconds_bucket{le="0.025"} 1
arkos_test_seconds_bucket{le="0.05"} 1
arkos_test_seconds_bucket{le="0.1"} 1
arkos_test_seconds_bucket{le="0.25"} 1
arkos_test_seconds_bucket{le="0.5"} 1
arkos_test_seconds_bucket{le="1"} 1
arkos_test_seconds_bucket{le="2.5"} 1
arkos_test_seconds_bucket{le="5"} 1
arkos_test_seconds_bucket{le="10"} 1
arkos_test_seconds_bucket{le="30"} 1
arkos_test_seconds_bucket{le="60"} 1
arkos_test_seconds_bucket{le="+Inf"} 2
arkos_test_seconds_sum 70.003
arkos_test_seconds_count 2
`
	got := scrape(&r)
	if !strings.HasPrefix(got, want) {
		t.Fatalf("文本格式不对。\n--- 要的是\n%s--- 实际是\n%s", want, got)
	}
	// 后面还有两项：带标签的 build_info 和这一轮没有值的 optional。
	for _, line := range []string{
		`# HELP arkos_test_info Test info.`,
		`# TYPE arkos_test_info gauge`,
		`arkos_test_info{version="1.2.3"} 1`,
		`# HELP arkos_test_optional Maybe absent.`,
	} {
		if !strings.Contains(got, line) {
			t.Fatalf("缺少这一行: %s\n实际是\n%s", line, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if !strings.HasPrefix(line, "#") && strings.HasPrefix(line, "arkos_test_optional ") {
			t.Fatalf("这一轮没有值的指标不该输出: %q\n%s", line, got)
		}
	}
	// 每一行不是注释就得是「序列 数」。
	for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		_, value, ok := strings.Cut(line, " ")
		if _, err := strconv.ParseFloat(value, 64); !ok || err != nil {
			t.Fatalf("不是合法的序列: %q", line)
		}
	}
}

func TestLabelValuesAreEscaped(t *testing.T) {
	var r Registry
	l := r.LabeledCounter("arkos_test_escape", "Escape.", "op")
	l.With(`a"b\c`).Add(1)
	got := scrape(&r)
	if !strings.Contains(got, `arkos_test_escape{op="a\"b\\c"} 1`) {
		t.Fatalf("标签值里的引号和反斜杠要转义:\n%s", got)
	}
}

func TestHandlerServesOnlyMetrics(t *testing.T) {
	var r Registry
	r.Counter("arkos_test_handler", "Handler.")
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("别的路径要回 404，实际 %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("/metrics 要回 200 和文本类型，实际 %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Body.String(), "arkos_test_handler 0\n") {
		t.Fatalf("内容不对:\n%s", rec.Body.String())
	}
}

func TestObserveCountsEveryPort(t *testing.T) {
	var r Registry
	h := NewHTTP(&r)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				h.Observe("s3", "GetObject", 200, 2*time.Millisecond, 0, 512)
				h.Observe("admin", "api", 500, time.Second, 10, 20)
				h.Observe("other", "x", 200, 0, 0, 0)
			}
		}()
	}
	wg.Wait()
	got := scrape(&r)
	for _, line := range []string{
		`arkos_http_requests_total{port="admin",op="api",code="500"} 800`,
		`arkos_http_requests_total{port="s3",op="GetObject",code="200"} 800`,
		`arkos_s3_request_duration_seconds_count 800`,
		`arkos_admin_request_duration_seconds_sum 800`,
		`arkos_s3_response_bytes_total 409600`,
		`arkos_admin_request_bytes_total 8000`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Fatalf("缺少这一行: %s\n实际是\n%s", line, got)
		}
	}
	if strings.Contains(got, `port="other"`) {
		t.Fatalf("不认识的接口不该记:\n%s", got)
	}
}
