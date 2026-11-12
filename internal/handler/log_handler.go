package handler

import (
	"arkos/internal/models/dto"
	"arkos/internal/services"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

type LogHandler struct {
	svc *services.LogService
}

func NewLogHandler(svc *services.LogService) *LogHandler {
	return &LogHandler{svc: svc}
}

// PageLoginLog 登录日志列表
// @Summary 登录日志分页列表
// @Tags 日志管理
// @Param req query dto.LogPageQueryDTO false "查询参数"
// @Success 200 {object} result.R
// @Router /sys/loginlog/list [get]
func (h *LogHandler) PageLoginLog(c *gin.Context) {
	req, ok := utils.BindQuery[dto.LogPageQueryDTO](c)
	if !ok {
		return
	}
	data, err := h.svc.PageLoginLog(c.Request.Context(), req)
	respond(c, data, err)
}

// DeleteLoginLog 删除登录日志
// @Summary 删除单条登录日志
// @Tags 日志管理
// @Param id path string true "日志ID"
// @Success 200 {object} result.R
// @Router /sys/loginlog/{id} [delete]
func (h *LogHandler) DeleteLoginLog(c *gin.Context) {
	id, ok := utils.ParamUint64(c, "id")
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.DeleteLoginLog(c.Request.Context(), id))
}

// PageOperationLog 操作日志列表
// @Summary 操作日志分页列表
// @Tags 日志管理
// @Param req query dto.LogPageQueryDTO false "查询参数"
// @Success 200 {object} result.R
// @Router /sys/oplog/list [get]
func (h *LogHandler) PageOperationLog(c *gin.Context) {
	req, ok := utils.BindQuery[dto.LogPageQueryDTO](c)
	if !ok {
		return
	}
	data, err := h.svc.PageOperationLog(c.Request.Context(), req)
	respond(c, data, err)
}

// DeleteOperationLog 删除操作日志
// @Summary 删除单条操作日志
// @Tags 日志管理
// @Param id path string true "日志ID"
// @Success 200 {object} result.R
// @Router /sys/oplog/{id} [delete]
func (h *LogHandler) DeleteOperationLog(c *gin.Context) {
	id, ok := utils.ParamUint64(c, "id")
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.DeleteOperationLog(c.Request.Context(), id))
}
