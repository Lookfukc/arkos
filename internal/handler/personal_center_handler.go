package handler

import (
	"arkos/internal/models/dto"
	"arkos/internal/services"
	"arkos/pkg/common"
	"arkos/pkg/result"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

// PersonalCenterHandler 个人中心，我的资料与我的登录记录，只查自己
type PersonalCenterHandler struct {
	svc *services.PersonalCenterService
}

func NewPersonalCenterHandler(svc *services.PersonalCenterService) *PersonalCenterHandler {
	return &PersonalCenterHandler{svc: svc}
}

// MyProfile 我的资料
// @Summary 我的资料，联系方式为脱敏值
// @Tags 个人中心
// @Success 200 {object} result.R
// @Router /auth/profile [get]
func (h *PersonalCenterHandler) MyProfile(c *gin.Context) {
	userID, ok := utils.GetUserID(c)
	if !ok {
		return
	}
	data, err := h.svc.MyProfile(c.Request.Context(), userID)
	respond(c, data, err)
}

// MyLoginLogs 我的登录日志
// @Summary 我的登录日志，只查自己，分页
// @Tags 个人中心
// @Param req query common.PageDTO false "分页参数"
// @Success 200 {object} result.R
// @Router /auth/logins [get]
func (h *PersonalCenterHandler) MyLoginLogs(c *gin.Context) {
	userID, ok := utils.GetUserID(c)
	if !ok {
		return
	}
	q, ok := utils.BindQuery[common.PageDTO](c)
	if !ok {
		return
	}
	data, err := h.svc.MyLoginLogs(c.Request.Context(), userID, q)
	respond(c, data, err)
}

// MySensitive 查看自己的敏感信息
// @Summary 本人敏感信息完整值，仅限自己，登录即可
// @Tags 个人中心
// @Success 200 {object} result.R
// @Router /auth/sensitive [get]
func (h *PersonalCenterHandler) MySensitive(c *gin.Context) {
	id, ok := utils.GetUserID(c)
	if !ok {
		return
	}
	data, err := h.svc.MySensitive(c.Request.Context(), id)
	respond(c, data, err)
}

// ChangePassword 修改密码
// @Summary 修改我的密码，成功后全端踢下线需重新登录
// @Tags 个人中心
// @Param req body dto.ChangePwdDTO true "改密参数"
// @Success 200 {object} result.R
// @Router /auth/password [put]
func (h *PersonalCenterHandler) ChangePassword(c *gin.Context) {
	req, ok := utils.BindJSON[dto.ChangePwdDTO](c)
	if !ok {
		return
	}
	userID, ok := utils.GetUserID(c)
	if !ok {
		return
	}
	if err := h.svc.ChangePassword(c.Request.Context(), userID, req); err != nil {
		result.FailBizError(&result.BizError{Code: result.BAD_REQUEST, Message: err.Error()}, c)
		return
	}
	result.OkMessage(c, "密码修改成功，请重新登录")
}
