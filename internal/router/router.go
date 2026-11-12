package router

import (
	"fmt"

	"arkos/docs"
	"arkos/internal/config"
	"arkos/internal/global"
	"arkos/internal/middleware"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
)

func InitRouter() *gin.Engine {
	env := config.Config.System.Env
	switch env {
	case "local", "dev":
		env = "debug"
	case "prod":
		env = "release"
	}

	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(middleware.CorsHandler())
	r.Use(middleware.LoggerHandler())
	r.Use(middleware.BaseURLMiddleware())
	r.MaxMultipartMemory = 32 << 20

	// 集中装配依赖（repository → service）
	deps := newDependencies()

	// 设置swagger地址
	docs.SwaggerInfo.Host = fmt.Sprintf("%s:%d", utils.GetLocalIP(), config.Config.System.Port)
	r.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler,
		ginSwagger.PersistAuthorization(true),
	))

	apiPrefix := "/api/v1"

	apiGroup := r.Group(apiPrefix)
	registerProtected(apiGroup, deps)
	RegisterPublicRouter(apiGroup, deps)

	global.Log.Debugf("init router success")
	return r
}
