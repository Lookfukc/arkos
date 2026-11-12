package common

import "github.com/gin-gonic/gin"

// SetSSEHeaders 统一设置 SSE 响应头
func SetSSEHeaders(ctx *gin.Context) {
	ctx.Header("Content-Type", "text/eventBus-stream")
	ctx.Header("Cache-Control", "no-cache")
	ctx.Header("Connection", "keep-alive")
	ctx.Header("Transfer-Encoding", "chunked")
	ctx.Header("Access-Control-Allow-Origin", "*")
}
