package dto

import "arkos/pkg/common"

// =========================================================
// 员工档案域 DTO
// 账号与档案分域管理：用户管理管账号密码，员工档案管入职信息与联系方式
// 雪花 ID 前端字符串提交，uint64 带 string 标签，ID 切片 []string 入口转换
// =========================================================

// ProfilePageQueryDTO 员工档案分页查询
// Keyword 统一搜索 姓名/登录名/昵称
type ProfilePageQueryDTO struct {
	common.PageDTO
	Keyword string `form:"keyword" json:"keyword"`
	Status  *int8  `form:"status" json:"status"`
}

// ProfileSaveDTO 员工档案保存
// 创建账号归用户管理，档案只编辑已有员工；敏感字段与头像留空表示不修改
type ProfileSaveDTO struct {
	ID uint64 `json:"id,string"`

	// user 表档案属性
	RealName string `json:"realName"`
	NickName string `json:"nickName"`
	Gender   int8   `json:"gender" binding:"omitempty,oneof=0 1 2"`
	Avatar   string `json:"avatar"`
	Bio      string `json:"bio"`

	// 档案表明文区
	JobNo                string `json:"jobNo"`
	HireDate             string `json:"hireDate" binding:"omitempty,datetime=2006-01-02"`
	Birthday             string `json:"birthday" binding:"omitempty,datetime=2006-01-02"`
	Education            string `json:"education"`
	EmergencyContactName string `json:"emergencyContactName"`

	// 凭证表加密区，编辑留空表示不修改
	Phone                 string `json:"phone" binding:"omitempty,len=11"`
	Email                 string `json:"email"`
	IDCard                string `json:"idCard" binding:"omitempty,len=18"`
	Address               string `json:"address"`
	EmergencyContactPhone string `json:"emergencyContactPhone" binding:"omitempty,len=11"`
}
