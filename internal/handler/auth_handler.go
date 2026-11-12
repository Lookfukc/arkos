package handler

import (
	"arkos/internal/models/dto"
	"arkos/internal/services"
	"arkos/pkg/result"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

type AuthHandler struct {
	authSvc *services.AuthService
}

func NewAuthHandler(authSvc *services.AuthService) *AuthHandler {
	return &AuthHandler{authSvc: authSvc}
}

// Login 登录
// @Summary 登录，用户名+密码
// @Tags 授权认证
// @Param req body dto.LoginDTO true "登录参数"
// @Success 200 {object} result.R
// @Router /auth/login [post]
func (h *AuthHandler) Login(c *gin.Context) {
	req, ok := utils.BindJSON[dto.LoginDTO](c)
	if !ok {
		return
	}

	data, err := h.authSvc.Login(c, req)
	if err != nil {
		result.FailBizError(&result.BizError{Code: result.BAD_REQUEST, Message: err.Error()}, c)
		return
	}
	result.OkData(data, c)
}

// Logout 登出
// @Summary 登出
// @Tags 授权认证
// @Param req body dto.LogoutDTO false "登出参数，refresh_token 可选"
// @Success 200 {object} result.R
// @Router /auth/logout [post]
func (h *AuthHandler) Logout(c *gin.Context) {
	var req dto.LogoutDTO
	// body 可选：没带 JSON 也能登出，access 从 Header 取
	_ = c.ShouldBindJSON(&req)
	userID, ok := utils.GetUserID(c)
	if !ok {
		return
	}

	data, err := h.authSvc.Logout(c, userID, &req)
	if err != nil {
		result.FailCodeMessage(err.Error(), c)
		return
	}
	result.OkData(data, c)
}

// Refresh 刷新 token
// @Summary 刷新 token
// @Tags 授权认证
// @Param req body dto.RefreshDTO true "刷新参数"
// @Success 200 {object} result.R
// @Router /auth/refresh [post]
func (h *AuthHandler) Refresh(c *gin.Context) {
	req, ok := utils.BindJSON[dto.RefreshDTO](c)
	if !ok {
		return
	}

	data, err := h.authSvc.Refresh(c, req)
	if err != nil {
		result.FailBizError(&result.BizError{Code: result.NOTTOKEN, Message: err.Error()}, c)
		return
	}
	result.OkData(data, c)
}
