package handler

import (
	"errors"

	"arkos/pkg/result"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// respond handler 统一响应：
// NotFound → 404；业务错误 → BizError(200+业务码)；成功 → OkData
func respond(c *gin.Context, data interface{}, err error) {
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			result.FailNotFound("记录不存在", c)
			return
		}
		result.FailBizError(&result.BizError{Code: result.BAD_REQUEST, Message: err.Error()}, c)
		return
	}
	result.OkData(data, c)
}
