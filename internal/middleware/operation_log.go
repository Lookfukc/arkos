package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"

	"arkos/internal/global"
	"arkos/internal/models/entity"

	"github.com/gin-gonic/gin"
)

// maxLogParams 参数日志最大长度，超出截断
const maxLogParams = 2000

// OperationLog 操作日志中间件，记录 /api/v1/sys 下的写操作
// 异步落库不阻塞请求；参数中的密码类字段打码后存储
func OperationLog() gin.HandlerFunc {
	return func(c *gin.Context) {
		method := c.Request.Method
		// 写操作全记，GET 只审计敏感查看类路径，谁在什么时间看了谁的敏感信息要留痕
		isWrite := method == "POST" || method == "PUT" || method == "DELETE"
		isAuditGet := method == "GET" && strings.Contains(c.Request.URL.Path, "sensitive")
		if !isWrite && !isAuditGet {
			c.Next()
			return
		}

		// 预读请求体并复位，供后续 BindJSON 正常读取
		var bodyBytes []byte
		if c.Request.Body != nil {
			bodyBytes, _ = io.ReadAll(c.Request.Body)
			c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
		}

		start := time.Now()
		c.Next()

		raw, _ := c.Get("userID")
		userID, _ := raw.(uint64)

		log := &entity.OperationLog{
			UserID:   userID,
			Method:   method,
			Path:     c.Request.URL.Path,
			Params:   scrubPassword(string(bodyBytes)),
			IP:       c.ClientIP(),
			Status:   c.Writer.Status(),
			CostMs:   int(time.Since(start).Milliseconds()),
			ErrorMsg: c.Errors.String(),
		}
		go func() {
			// 登录名异步回填，中间件链路不做同步 DB 查询
			if log.UserID != 0 {
				var name string
				global.Db.Table("user").Select("user_name").
					Where("id = ? AND is_deleted = 0", log.UserID).
					Scan(&name)
				log.UserName = name
			}
			if err := global.Db.WithContext(global.Ctx).Create(log).Error; err != nil {
				global.Log.WithError(err).Warn("[oplog] 操作日志写入失败")
			}
		}()
	}
}

// scrubPassword 把参数 JSON 里密码类字段的值替换为 ***，避免明文密码进日志
func scrubPassword(body string) string {
	if body == "" {
		return ""
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		return truncate(body)
	}
	scrubMap(m)
	out, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return truncate(string(out))
}

func scrubMap(m map[string]interface{}) {
	for k, v := range m {
		if strings.Contains(strings.ToLower(k), "password") {
			m[k] = "***"
			continue
		}
		if child, ok := v.(map[string]interface{}); ok {
			scrubMap(child)
		}
	}
}

func truncate(s string) string {
	if len(s) > maxLogParams {
		return s[:maxLogParams]
	}
	return s
}
