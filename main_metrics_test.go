package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 指标接口只应答 /metrics，输出的是节点和集群的概况。
func TestMetricsEndpoint(t *testing.T) {
	a, _ := newTestApp(t)
	rec := httptest.NewRecorder()
	a.metrics.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("别的路径要回 404，实际 %d", rec.Code)
	}
	var out string
	for range 100 {
		rec = httptest.NewRecorder()
		a.metrics.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		out = rec.Body.String()
		if strings.Contains(out, "arkos_cluster_ready 1") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("/metrics 要回 200 和文本类型，实际 %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, line := range []string{
		`arkos_build_info{version="test"} 1`,
		`arkos_cluster_ready 1`,
		`arkos_cluster_nodes 1`,
		`arkos_cluster_nodes_online 1`,
		`arkos_cluster_shards `,
		`arkos_node_disk_low 0`,
		`go_goroutines `,
	} {
		if !strings.Contains(out, line) {
			t.Fatalf("指标里缺少 %q:\n%s", line, out)
		}
	}
}
