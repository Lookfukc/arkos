package dto

import (
	"arkos/internal/models/entity"
	"arkos/pkg/common"
)

// AttachmentPageDTO 我的文件分页查询
type AttachmentPageDTO struct {
	common.PageDTO
	BizType string                 `form:"bizType" json:"bizType"` // 可选，按业务过滤 avatar/file
	Type    *entity.AttachmentType `form:"type" json:"type"`       // 可选，按媒体类型过滤 image/video/file
}

// PresignUploadDTO 预签名直传请求，直传链路预留
type PresignUploadDTO struct {
	BizType  string                `json:"bizType" binding:"required"`
	Type     entity.AttachmentType `json:"type" binding:"required,oneof=image video file"`
	Filename string                `json:"fileName" binding:"required"`
	Mime     string                `json:"mime" binding:"required"`
	Size     int64                 `json:"size"`
}

// AttachmentSaveDTO 直传完成后回调登记，直传链路预留
type AttachmentSaveDTO struct {
	BizType  string                `json:"bizType" binding:"required"`
	BizID    uint64                `json:"bizId,string"`
	Type     entity.AttachmentType `json:"type" binding:"required,oneof=image video file"`
	OSSKey   string                `json:"ossKey" binding:"required"`
	Filename string                `json:"fileName" binding:"required"`
	Mime     string                `json:"mime" binding:"required"`
	Size     int64                 `json:"size"`
}
