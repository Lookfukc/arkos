package dto

// DownloadResult 下载文件结果
type DownloadResult struct {
	FileName    string `json:"fileName" binding:"required" example:"xxx.pn"`
	OwnerId     uint64 `json:"ownerId" binding:"required" example:"1"` // 文件所属用户ID
	ExpiresHour int    `json:"expiresHour"`                            // 不传默认15分钟，最长168小时
}

// GetPresignedURLReq 获取文件临时访问链接请求参数
type GetPresignedURLReq struct {
	ObjectName string `json:"objectName" binding:"required"`
	// 有效期（小时），不传默认 2 小时，最长 168（7天）
	ExpiresHour int `json:"expiresHour"`
}

// ChunkInitDTO 初始化分片上传请求参数
type ChunkInitDTO struct {
	FileName    string `json:"fileName" binding:"required" example:"video.mp4"`
	FileSize    int64  `json:"fileSize" binding:"required,gt=0" example:"52428800"`
	ChunkSize   int64  `json:"chunkSize" binding:"required,gt=0" example:"2097152"`
	TotalChunks int    `json:"totalChunks" binding:"required,gt=0" example:"25"`
	BizType     string `json:"bizType" binding:"required" example:"post"`
	BizID       uint64 `json:"bizId"` // 直传先传后关联场景不传，业务保存时回填
}

// ChunkMergeDTO 合并分片请求参数
type ChunkMergeDTO struct {
	UploadID string `json:"uploadId" binding:"required"`
	BizID    uint64 `json:"bizId"` // 合并时已知业务单ID可直接带上，晚于上传的留 0 回填
}

// ChunkCancelDTO 取消分片上传请求参数
type ChunkCancelDTO struct {
	UploadID string `json:"uploadId" binding:"required"`
}
