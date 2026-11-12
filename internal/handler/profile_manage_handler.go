package handler

import (
	"arkos/internal/models/dto"
	"arkos/internal/services"
	"arkos/pkg/result"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

// ProfileManageHandler 员工档案管理接口
type ProfileManageHandler struct {
	svc *services.ProfileManageService
}

func NewProfileManageHandler(svc *services.ProfileManageService) *ProfileManageHandler {
	return &ProfileManageHandler{svc: svc}
}

// Page 员工档案分页列表
// @Summary 员工档案分页列表，含档案信息与脱敏联系方式
// @Tags 员工档案
// @Param req query dto.ProfilePageQueryDTO false "查询参数"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /sys/profile/list [get]
func (h *ProfileManageHandler) Page(c *gin.Context) {
	operatorID, ok := utils.GetUserID(c)
	if !ok {
		return
	}
	q, ok := utils.BindQuery[dto.ProfilePageQueryDTO](c)
	if !ok {
		return
	}
	data, err := h.svc.Page(c.Request.Context(), operatorID, q)
	respond(c, data, err)
}

// GetByID 员工档案详情
// @Summary 员工档案详情
// @Tags 员工档案
// @Param id path string true "员工ID"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /sys/profile/{id} [get]
func (h *ProfileManageHandler) GetByID(c *gin.Context) {
	id, ok := utils.ParamUint64(c, "id")
	if !ok {
		return
	}
	data, err := h.svc.GetByID(c.Request.Context(), id)
	respond(c, data, err)
}

// Update 编辑员工档案
// @Summary 编辑员工档案域，联系方式留空不修改
// @Tags 员工档案
// @Accept json
// @Param req body dto.ProfileSaveDTO true "档案参数"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /sys/profile [put]
func (h *ProfileManageHandler) Update(c *gin.Context) {
	req, ok := utils.BindJSON[dto.ProfileSaveDTO](c)
	if !ok {
		return
	}
	if err := h.svc.Update(c.Request.Context(), req); err != nil {
		respond(c, nil, err)
		return
	}
	result.OkMessage(c, "档案已保存")
}

// GetSensitive 解密查看员工完整联系方式
// @Summary 解密查看员工完整联系方式
// @Tags 员工档案
// @Param id path string true "员工ID"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /sys/profile/{id}/sensitive [get]
func (h *ProfileManageHandler) GetSensitive(c *gin.Context) {
	id, ok := utils.ParamUint64(c, "id")
	if !ok {
		return
	}
	data, err := h.svc.GetSensitive(c.Request.Context(), id)
	respond(c, data, err)
}
