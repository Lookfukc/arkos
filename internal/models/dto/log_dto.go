package dto

import "arkos/pkg/common"

// LogPageQueryDTO 登录日志与操作日志通用分页查询
type LogPageQueryDTO struct {
	common.PageDTO
	UserName  string `form:"userName" json:"userName"`
	Status    *int8  `form:"status" json:"status"`
	Operation string `form:"operation" json:"operation"` // 动作 登录或登出，登录日志专用
	Path      string `form:"path" json:"path"`           // 请求路径，操作日志专用
	IP        string `form:"ip" json:"ip"`               // IP 模糊匹配
	Start     string `form:"start" json:"start"`         // 开始日期 YYYY-MM-DD
	End       string `form:"end" json:"end"`             // 结束日期 YYYY-MM-DD
}
