package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"arkos/internal/global"

	"github.com/gin-gonic/gin"
)

type bodyLogWriter struct {
	gin.ResponseWriter
	body *bytes.Buffer
}

func (w bodyLogWriter) Write(b []byte) (int, error) {
	w.body.Write(b) // 缓存响应
	return w.ResponseWriter.Write(b)
}
func LoggerHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()

		// 读取并还原请求体
		var reqBody []byte
		if c.Request.Body != nil && c.Request.Method != http.MethodGet {
			b, _ := io.ReadAll(c.Request.Body)
			c.Request.Body = io.NopCloser(bytes.NewBuffer(b))
			reqBody = b
		}

		// 包装 ResponseWriter
		blw := &bodyLogWriter{body: bytes.NewBufferString(""), ResponseWriter: c.Writer}
		c.Writer = blw

		// 执行处理
		c.Next()

		// 请求类型和参数格式化
		contentType := c.ContentType()
		var params string
		var reqType string

		if strings.Contains(contentType, "application/json") {
			reqType = "json"
			if json.Valid(reqBody) {
				var prettyJSON bytes.Buffer
				_ = json.Indent(&prettyJSON, reqBody, "", "  ")
				params = prettyJSON.String()
			} else {
				params = string(reqBody)
			}
		} else {
			reqType = "form"
			params = string(reqBody)
			if c.Request.URL.RawQuery != "" {
				if params != "" {
					params += "&"
				}
				params += c.Request.URL.RawQuery
			}
		}

		// 解析响应内容
		respData := blw.body.String()
		respLog := ""
		if json.Valid([]byte(respData)) {
			var respMap map[string]interface{}
			if err := json.Unmarshal([]byte(respData), &respMap); err == nil {
				if code, ok := respMap["code"].(float64); ok && code != 200 {
					// 只在 code != 0 时打印响应
					respLog = "\n响应内容: " + respData
				}
			}
		}

		// 拼接多行日志
		logContent := "\n==================== 请求开始 ====================\n" +
			"时间: " + start.Format("2006-01-02 15:04:05") + "\n" +
			"请求方式: " + c.Request.Method + "\n" +
			"请求路由: " + c.FullPath() + "\n" +
			"请求类型: " + reqType + "\n" +
			"请求参数: " + params + respLog + "\n" +
			"耗时: " + time.Since(start).String()

		// 输出日志
		if len(c.Errors) > 0 {
			for _, e := range c.Errors {
				global.Log.Errorf("%s\n错误信息: %s\n==================== 请求结束 ====================\n",
					logContent, e.Error())
			}
		} else {
			global.Log.Debugf("%s\n==================== 请求结束 ====================\n", logContent)
		}
	}
}
