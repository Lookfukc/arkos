package router

import (
	"arkos/internal/handler"
	"arkos/internal/middleware"

	"github.com/gin-gonic/gin"
)

// registerProtected 鉴权区路由：个人中心 / 控制台 / WS / 文件 / 系统管理
func registerProtected(api *gin.RouterGroup, deps *svcDeps) {
	authHandler := handler.NewAuthHandler(deps.AuthSvc)
	userHandler := handler.NewUserManageHandler(deps.UserMngSvc)
	consoleHandler := handler.NewConsoleHandler(deps.ConsoleSvc)
	personalCenterHandler := handler.NewPersonalCenterHandler(deps.PersonalCenterSvc)

	protected := api.Group("", middleware.AuthVerifyToken())
	{
		protected.POST("/auth/logout", authHandler.Logout)
		protected.GET("/auth/profile", personalCenterHandler.MyProfile)
		protected.GET("/auth/logins", personalCenterHandler.MyLoginLogs)
		protected.GET("/auth/sensitive", middleware.OperationLog(), personalCenterHandler.MySensitive)
		protected.GET("/getInfo", consoleHandler.GetInfo)
		protected.PUT("/auth/password", personalCenterHandler.ChangePassword)
	}

	// WS 接入，access token 鉴权，连接即记在线
	wsHandler := handler.NewWSHandler()
	protected.GET("/ws", wsHandler.Handle)

	// 文件上传，登录即可
	fileHandler := handler.NewFileHandler(deps.FileSvc)
	file := protected.Group("/file")
	{
		file.POST("/upload/image", fileHandler.UploadImage)
		file.POST("/upload", fileHandler.UploadFile)
		file.GET("/my/list", fileHandler.MyFiles)
		file.POST("/presigned/url", fileHandler.GetPresignedURL)
		file.POST("/delete/picture", fileHandler.DeletePictureFile)
		file.POST("/download", fileHandler.Download)

		// 大文件分片上传，断点续传凭 uploadId
		chunk := file.Group("/chunk")
		{
			chunk.POST("/init", fileHandler.InitChunkUpload)
			chunk.POST("/upload", fileHandler.UploadChunk)
			chunk.POST("/merge", fileHandler.MergeChunks)
			chunk.GET("/progress", fileHandler.ChunkProgress)
			chunk.POST("/cancel", fileHandler.CancelChunkUpload)
		}
	}

	// ===== 系统管理 =====
	sys := protected.Group("/sys", middleware.OperationLog())
	{
		// 用户管理
		userMng := sys.Group("/user")
		{
			userMng.GET("/list", userHandler.Page)
			userMng.GET("/:id", userHandler.GetByID)
			userMng.POST("", userHandler.Create)
			userMng.PUT("", userHandler.Update)
			userMng.PUT("/resetPwd", userHandler.ResetPwd)
			userMng.PUT("/status", userHandler.UpdateStatus)
			userMng.DELETE("/:id", userHandler.Delete)
			userMng.GET("/:id/sensitive", userHandler.GetSensitive)
		}

		// 员工档案
		profileHandler := handler.NewProfileManageHandler(deps.ProfileMngSvc)
		profileMng := sys.Group("/profile")
		{
			profileMng.GET("/list", profileHandler.Page)
			profileMng.GET("/:id", profileHandler.GetByID)
			profileMng.PUT("", profileHandler.Update)
			profileMng.GET("/:id/sensitive", profileHandler.GetSensitive)
		}

		// 字典管理
		dictHandler := handler.NewDictManageHandler(deps.DictMngSvc)
		dictType := sys.Group("/dict/type")
		{
			dictType.GET("/list", dictHandler.TypeList)
			dictType.POST("", dictHandler.TypeCreate)
			dictType.PUT("", dictHandler.TypeUpdate)
			dictType.DELETE("/:id", dictHandler.TypeDelete)
		}
		dictData := sys.Group("/dict/data")
		{
			dictData.GET("/type/:dictType", dictHandler.ValuesByType)
			dictData.GET("/list", dictHandler.DataList)
			dictData.POST("", dictHandler.DataCreate)
			dictData.PUT("", dictHandler.DataUpdate)
			dictData.DELETE("/:id", dictHandler.DataDelete)
		}

		// 日志管理
		logHandler := handler.NewLogHandler(deps.LogSvc)
		loginLog := sys.Group("/loginlog")
		{
			loginLog.GET("/list", logHandler.PageLoginLog)
			loginLog.DELETE("/:id", logHandler.DeleteLoginLog)
		}
		opLog := sys.Group("/oplog")
		{
			opLog.GET("/list", logHandler.PageOperationLog)
			opLog.DELETE("/:id", logHandler.DeleteOperationLog)
		}
	}
}
