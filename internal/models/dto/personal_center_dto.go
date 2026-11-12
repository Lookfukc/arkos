package dto

// PersonalUpdatePasswordDTO 个人中心更新密码请求参数
type PersonalUpdatePasswordDTO struct {
	OldPassword string `json:"oldPassword" binding:"required"`
	NewPassword string `json:"newPassword" binding:"required"`
}
