package handler

import (
	"arkos/internal/models/dto"
	"arkos/internal/services"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

type DictManageHandler struct {
	svc *services.DictManageService
}

func NewDictManageHandler(svc *services.DictManageService) *DictManageHandler {
	return &DictManageHandler{svc: svc}
}

// TypeList 字典类型列表
// @Summary 字典类型列表，全部
// @Tags 字典管理
// @Success 200 {object} result.R
// @Router /sys/dict/type/list [get]
func (h *DictManageHandler) TypeList(c *gin.Context) {
	data, err := h.svc.TypeList(c.Request.Context())
	respond(c, data, err)
}

// TypeCreate 新增字典类型
// @Summary 新增字典类型
// @Tags 字典管理
// @Param req body dto.DictTypeSaveDTO true "类型参数"
// @Success 200 {object} result.R
// @Router /sys/dict/type [post]
func (h *DictManageHandler) TypeCreate(c *gin.Context) {
	req, ok := utils.BindJSON[dto.DictTypeSaveDTO](c)
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.TypeCreate(c.Request.Context(), req))
}

// TypeUpdate 编辑字典类型
// @Summary 编辑字典类型，内置类型标识不可改
// @Tags 字典管理
// @Param req body dto.DictTypeSaveDTO true "类型参数"
// @Success 200 {object} result.R
// @Router /sys/dict/type [put]
func (h *DictManageHandler) TypeUpdate(c *gin.Context) {
	req, ok := utils.BindJSON[dto.DictTypeSaveDTO](c)
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.TypeUpdate(c.Request.Context(), req))
}

// TypeDelete 删除字典类型
// @Summary 删除字典类型，级联删除数据项，内置不可删
// @Tags 字典管理
// @Param id path string true "类型ID"
// @Success 200 {object} result.R
// @Router /sys/dict/type/{id} [delete]
func (h *DictManageHandler) TypeDelete(c *gin.Context) {
	id, ok := utils.ParamUint64(c, "id")
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.TypeDelete(c.Request.Context(), id))
}

// DataList 字典数据项列表
// @Summary 某类型下的全部数据项
// @Tags 字典管理
// @Param dictType query string true "类型标识"
// @Success 200 {object} result.R
// @Router /sys/dict/data/list [get]
func (h *DictManageHandler) DataList(c *gin.Context) {
	dictType, ok := utils.QueryString(c, "dictType")
	if !ok {
		return
	}
	data, err := h.svc.DataList(c.Request.Context(), dictType)
	respond(c, data, err)
}

// DataCreate 新增数据项
// @Summary 新增字典数据项
// @Tags 字典管理
// @Param req body dto.DictDataSaveDTO true "数据项参数"
// @Success 200 {object} result.R
// @Router /sys/dict/data [post]
func (h *DictManageHandler) DataCreate(c *gin.Context) {
	req, ok := utils.BindJSON[dto.DictDataSaveDTO](c)
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.DataCreate(c.Request.Context(), req))
}

// DataUpdate 编辑数据项
// @Summary 编辑字典数据项
// @Tags 字典管理
// @Param req body dto.DictDataSaveDTO true "数据项参数"
// @Success 200 {object} result.R
// @Router /sys/dict/data [put]
func (h *DictManageHandler) DataUpdate(c *gin.Context) {
	req, ok := utils.BindJSON[dto.DictDataSaveDTO](c)
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.DataUpdate(c.Request.Context(), req))
}

// DataDelete 删除数据项
// @Summary 删除字典数据项
// @Tags 字典管理
// @Param id path string true "数据项ID"
// @Success 200 {object} result.R
// @Router /sys/dict/data/{id} [delete]
func (h *DictManageHandler) DataDelete(c *gin.Context) {
	id, ok := utils.ParamUint64(c, "id")
	if !ok {
		return
	}
	respond(c, gin.H{"success": true}, h.svc.DataDelete(c.Request.Context(), id))
}

// ValuesByType 按类型取字典项，缓存
// @Summary 按 dictType 取字典项，登录即可，Redis 缓存，前端下拉/标签用
// @Tags 字典管理
// @Param dictType path string true "类型标识"
// @Success 200 {object} result.R
// @Router /sys/dict/data/type/{dictType} [get]
func (h *DictManageHandler) ValuesByType(c *gin.Context) {
	dictType, ok := utils.ParamString(c, "dictType")
	if !ok {
		return
	}
	data, err := h.svc.ValuesByType(dictType)
	respond(c, data, err)
}
