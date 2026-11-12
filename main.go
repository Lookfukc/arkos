package main

import (
	"fmt"

	"arkos/internal/config"
	"arkos/internal/core"
	"arkos/internal/listener"
	"arkos/internal/router"
	"arkos/internal/tasks"
)

// @title           arkos API
// @version         1.0
// @description     后台管理模板接口文档
// @BasePath        /api/v1

// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
func main() {
	// 加载配置初始化
	core.Init()

	// 定时任务
	go func() {
		tasks.StartTasks()
	}()

	// 实时 MQ 监听
	go func() {
		listener.StartListeners()
	}()

	// 初始化路由
	r := router.InitRouter()
	address := fmt.Sprintf(":%d", config.Config.System.Port)
	err := r.Run(address)
	if err != nil {
		return
	}
}
