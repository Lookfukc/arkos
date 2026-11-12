package middleware

import (
	"arkos/pkg/utils"
	"context"

	"github.com/gin-gonic/gin"
)

func BaseURLMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		baseURL := utils.ExtractBaseURL(c)
		// 存到标准 context 里，而不是 gin context
		ctx := context.WithValue(c.Request.Context(), "baseURL", baseURL)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
