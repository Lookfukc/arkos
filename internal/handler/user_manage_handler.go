package handler

import (
	"strconv"

	"arkos/internal/models/dto"
	"arkos/internal/services"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

type UserManageHandler struct {
	svc *services.UserManageService
}

func NewUserManageHandler(svc *services.UserManageService) *UserManageHandler {
	return &UserManageHandler{svc: svc}
}

// Page 用户分页列表
// @Summary 用户分页列表
// @Tags 用户管理
// @Param req query dto.UserPageQueryDTO false "查询参数"
// @Success 200 {object} result.R
// @Router /sys/user/list [get]
func (h *UserManageHandler) Page(c *gin.Context) {
	req, ok := utils.BindQuery[dto.UserPageQueryDTO](c)
	if !ok {
		return
	}
	operatorID, ok := utils.GetUserID(c)
	if !ok {
		return
	}
	data, err := h.svc.Page(c.Request.Context(), operatorID, req)
	respond(c, data, err)
}

// GetByID 用户详情
// @Summary 用户详情
// @Tags 用户管理
// @Param id path string true "用户ID"
// @Success 200 {object} result.R
// @Router /sys/user/{id} [get]
func (h *UserManageHandler) GetByID(c *gin.Context) {
	id, ok := utils.ParamUint64(c, "id")
	if !ok {
		return
	}
	data, err := h.svc.GetByID(c.Request.Context(), id)
	respond(c, data, err)
}

// Create 新增用户
// @Summary 新增用户
// @Tags 用户管理
// @Param req body dto.UserSaveDTO true "用户参数"
// @Success 200 {object} result.R
// @Router /sys/user [post]
func (h *UserManageHandler) Create(c *gin.Context) {
	req, ok := utils.BindJSON[dto.UserSaveDTO](c)
	if !ok {
		return
	}
	id, err := h.svc.Create(c.Request.Context(), req)
	// 雪花 ID 走字符串返回 防 JSON 大数精度截断
	respond(c, gin.H{"success": true, "id": strconv.FormatUint(id, 10)}, err)
}

// Update 编辑用户
// @Summary 编辑用户
// @Tags 用户管理
// @Param req body dto.UserSaveDTO true "用户参数"
// @Success 200 {object} result.R
// @Router /sys/user [put]
func (h *UserManageHandler) Update(c *gin.Context) {
	req, ok := utils.BindJSON[dto.UserSaveDTO](c)
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.Update(c.Request.Context(), req))
}

// Delete 删除用户
// @Summary 删除用户，内置初始账号与本人不可删
// @Tags 用户管理
// @Param id path string true "用户ID"
// @Success 200 {object} result.R
// @Router /sys/user/{id} [delete]
func (h *UserManageHandler) Delete(c *gin.Context) {
	id, ok := utils.ParamUint64(c, "id")
	if !ok {
		return
	}
	op, ok := utils.GetUserID(c)
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.Delete(c.Request.Context(), op, id))
}

// ResetPwd 重置密码
// @Summary 重置用户密码，重置后该用户全端踢下线
// @Tags 用户管理
// @Param req body dto.UserResetPwdDTO true "重置参数"
// @Success 200 {object} result.R
// @Router /sys/user/resetPwd [put]
func (h *UserManageHandler) ResetPwd(c *gin.Context) {
	req, ok := utils.BindJSON[dto.UserResetPwdDTO](c)
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.ResetPassword(c.Request.Context(), req.ID, req.Password))
}

// GetSensitive 查看敏感信息完整值
// @Summary 解密查看用户敏感信息完整值
// @Tags 用户管理
// @Param id path string true "用户ID"
// @Success 200 {object} result.R
// @Router /sys/user/{id}/sensitive [get]
func (h *UserManageHandler) GetSensitive(c *gin.Context) {
	id, ok := utils.ParamUint64(c, "id")
	if !ok {
		return
	}
	data, err := h.svc.GetSensitive(c.Request.Context(), id)
	respond(c, data, err)
}

// UpdateStatus 启用/禁用
// @Summary 启用/禁用用户，禁用即踢下线
// @Tags 用户管理
// @Param req body dto.UserStatusDTO true "状态参数"
// @Success 200 {object} result.R
// @Router /sys/user/status [put]
func (h *UserManageHandler) UpdateStatus(c *gin.Context) {
	req, ok := utils.BindJSON[dto.UserStatusDTO](c)
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.UpdateStatus(c.Request.Context(), req.ID, req.Enabled))
}
