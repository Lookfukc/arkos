package utils

import (
	"arkos/pkg/result"

	"github.com/gin-gonic/gin"
)

const (
	CtxUserID   = "userID"
	CtxPlatform = "platform"
)

// GetUserID 从 gin.Context 取登录中间件写入的 userID。
// 失败时已写入 401 响应，调用方直接 return
func GetUserID(c *gin.Context) (uint64, bool) {
	uidVal, exists := c.Get(CtxUserID)
	if !exists {
		result.FailNOTOKENMessage("未登录", c)
		return 0, false
	}
	userID, ok := uidVal.(uint64)
	if !ok {
		result.FailNOTOKENMessage("用户信息异常", c)
		return 0, false
	}
	return userID, true
}
