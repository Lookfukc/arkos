package router

import (
	"arkos/internal/handler"

	"github.com/gin-gonic/gin"
)

// RegisterPublicRouter 公开路由，无需登录
func RegisterPublicRouter(api *gin.RouterGroup, deps *svcDeps) {
	authHandler := handler.NewAuthHandler(deps.AuthSvc)

	pub := api.Group("/auth")
	{
		pub.POST("/login", authHandler.Login)
		pub.POST("/refresh", authHandler.Refresh)
	}
}
