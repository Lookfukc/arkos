package admin

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Lookfukc/arkos/internal/logging"
	"github.com/Lookfukc/arkos/internal/metrics"
)

// SetMeter 登记请求指标的记录器（/metrics）。要在开始提供服务前调用。
func (s *Server) SetMeter(m *metrics.HTTP) { s.meter = m }

// requestID 给每个请求一个请求号：客户端在 X-Request-Id 里带了合规的就沿用，否则新生成一个。
// 请求号写回响应头，并记进请求的 ctx：这个请求里用 ctx 记的日志都带上它。
// 记了指标的，请求结束时顺手记下个数、耗时和收发的字节数（探活和就绪检查不算）。
func (s *Server) requestID(c *gin.Context) {
	id := strings.TrimSpace(c.GetHeader("X-Request-Id"))
	if !validRequestID(id) {
		id = newRequestID()
	}
	c.Header("X-Request-Id", id)
	c.Request = c.Request.WithContext(logging.WithRequestID(c.Request.Context(), id))
	start := time.Now()
	c.Next()
	if s.meter == nil || c.Request.URL.Path == "/healthz" || c.Request.URL.Path == "/readyz" {
		return
	}
	op := "console"
	if strings.HasPrefix(c.Request.URL.Path, apiPrefix+"/") {
		op = "api"
	}
	var in int64
	if n := c.Request.ContentLength; n > 0 {
		in = n
	}
	var out int64
	if n := c.Writer.Size(); n > 0 {
		out = int64(n)
	}
	s.meter.Observe("admin", op, c.Writer.Status(), time.Since(start), in, out)
}

// validRequestID 判断客户端带来的请求号能不能沿用：8 到 64 个字符，只用字母、数字、点、下划线和连字符。
func validRequestID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '.' || ch == '_' || ch == '-') {
			return false
		}
	}
	return true
}

// newRequestID 生成一个 24 位十六进制的请求号。
func newRequestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
