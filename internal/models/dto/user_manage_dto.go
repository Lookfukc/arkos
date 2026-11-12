package dto

import "arkos/pkg/common"

// =========================================================
// 用户管理页 DTO
// 分页参数统一内嵌 common.PageDTO，InitDefaultValue 处理默认值与 Limit/Offset
// 雪花 ID 超出 JS 安全整数，前端一律字符串提交，uint64 字段带 string 标签
// =========================================================

// UserPageQueryDTO 用户分页查询
// Keyword 统一搜索 登录名/姓名/昵称三字段模糊；Status 按启停筛选
type UserPageQueryDTO struct {
	common.PageDTO
	Keyword string `form:"keyword" json:"keyword"`
	Status  *int8  `form:"status" json:"status"`
}

// UserSaveDTO 新增/编辑用户账号，ID=0 新增；新增时 password 必填
// 只管账号域：登录名密码、昵称、备注
// 姓名与档案联系方式归员工档案域 ProfileSaveDTO
type UserSaveDTO struct {
	ID       uint64 `json:"id,string"`
	UserName string `json:"userName" binding:"required"`
	NickName string `json:"nickName"`
	Password string `json:"password"`
	Remark   string `json:"remark"`
}

// UserResetPwdDTO 重置用户密码
type UserResetPwdDTO struct {
	ID       uint64 `json:"id,string" binding:"required"`
	Password string `json:"password" binding:"required,min=6"`
}

// UserStatusDTO 启用/禁用用户
// enabled 0 是合法业务值（启用），required 会把零值误判为未传，用 omitempty
type UserStatusDTO struct {
	ID      uint64 `json:"id,string" binding:"required"`
	Enabled int8   `json:"enabled" binding:"omitempty,oneof=0 1"`
}
