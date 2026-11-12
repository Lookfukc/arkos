package dto

// LoginDTO 登录请求，用户名 + 密码
type LoginDTO struct {
	UserName string `json:"userName" binding:"required"`
	Password string `json:"password" binding:"required"`
}

// RefreshDTO 刷新 token
type RefreshDTO struct {
	RefreshToken string `json:"refresh_token" binding:"required"`
}

// LogoutDTO 登出，refresh_token 可选，access 从 Header 取
type LogoutDTO struct {
	RefreshToken string `json:"refresh_token,omitempty"`
}

// ChangePwdDTO 自助修改密码，首次登录引导改密 / 主动改密
type ChangePwdDTO struct {
	OldPassword string `json:"oldPassword" binding:"required"`
	NewPassword string `json:"newPassword" binding:"required,min=6"`
}
