package handler

import (
	"arkos/internal/services"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

// ConsoleHandler getInfo 初始化信息
type ConsoleHandler struct {
	svc *services.ConsoleService
}

func NewConsoleHandler(svc *services.ConsoleService) *ConsoleHandler {
	return &ConsoleHandler{svc: svc}
}

// GetInfo 当前用户信息
// @Summary getInfo
// @Tags 授权认证
// @Success 200 {object} result.R
// @Router /getInfo [get]
func (h *ConsoleHandler) GetInfo(c *gin.Context) {
	userID, ok := utils.GetUserID(c)
	if !ok {
		return
	}
	data, err := h.svc.GetInfo(c.Request.Context(), userID)
	respond(c, data, err)
}
