package handler

import (
	"net/http"
	"strconv"
	"time"

	"arkos/internal/config"
	"arkos/internal/core/initializer"
	"arkos/internal/models/dto"
	"arkos/internal/models/entity"
	"arkos/internal/services"
	"arkos/pkg/common"
	"arkos/pkg/result"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

type FileHandler struct {
	fileService *services.FileService
}

func NewFileHandler(fileService *services.FileService) *FileHandler {
	return &FileHandler{fileService: fileService}
}

// caller 取当前登录者，失败时已写入 401 响应，调用方直接 return
func (fc *FileHandler) caller(c *gin.Context) (uint64, bool) {
	return utils.GetUserID(c)
}

// UploadImage 上传图片
// @Summary 上传图片
// @Tags 文件
// @Accept multipart/form-data
// @Param file formData file true "图片文件"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/upload/image [post]
func (fc *FileHandler) UploadImage(ctx *gin.Context) {
	file, err := ctx.FormFile("file")
	if err != nil {
		result.FailWithMessage("上传失败！", ctx)
		return
	}
	open, err := file.Open()
	if err != nil {
		result.FailWithMessage("文件打开失败！", ctx)
		return
	}

	// 关闭文件
	defer open.Close()

	// 判断文件类型仅支持图片
	if !common.IsValidImageExtension(file.Filename) {
		result.FailWithMessage("上传的文件类型暂不支持！", ctx)
		return
	}

	// 调用 Service 上传
	ownerID, ok := fc.caller(ctx)
	if !ok {
		return
	}
	att, presignedURL, err := fc.fileService.UploadImage(ctx.Request.Context(), ownerID, open, file.Size, file.Filename, ctx.Request.Header.Get("Content-Type"))
	if err != nil {
		result.FailWithMessage(err.Error(), ctx)
		return
	}
	result.OkData(gin.H{
		"attachmentId": att.ID,
		"fileName":     file.Filename,
		"objectName":   att.OssKey,   // 存数据库用这个
		"url":          presignedURL, // 前端展示用这个，1小时有效
		"expiresIn":    3600,         // 1小时有效（秒）
	}, ctx)
}

// UploadFile 上传媒体文件并登记附件
// @Summary 上传文件，按业务类型归档登记
// @Tags 文件
// @Accept multipart/form-data
// @Param bizType formData string true "业务类型" Enums(avatar, file)
// @Param bizId formData string false "业务单ID，直传先传后关联可不传"
// @Param file formData file true "附件文件，媒体类型由扩展名自动识别"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/upload [post]
func (fc *FileHandler) UploadFile(c *gin.Context) {
	ownerID, ok := fc.caller(c)
	if !ok {
		return
	}
	bizType := c.PostForm("bizType")
	switch bizType {
	case entity.BizTypeAvatar, entity.BizTypeFile:
	default:
		result.FailWithMessage("bizType 必须是 avatar 或 file", c)
		return
	}
	var bizID uint64
	if v := c.PostForm("bizId"); v != "" {
		id, err := strconv.ParseUint(v, 10, 64)
		if err != nil || id == 0 {
			result.FailWithMessage("bizId 必须是正整数", c)
			return
		}
		bizID = id
	}

	file, err := c.FormFile("file")
	if err != nil {
		result.FailWithMessage("上传失败："+err.Error(), c)
		return
	}
	// 媒体类型由扩展名识别，不信任客户端声明
	detected, ok := common.DetectMediaType(file.Filename)
	if !ok {
		result.FailWithMessage("上传的文件类型暂不支持！", c)
		return
	}
	attType := entity.AttachmentType(detected)
	open, err := file.Open()
	if err != nil {
		result.FailWithMessage("文件打开失败！", c)
		return
	}
	defer open.Close()
	att, presignedURL, err := fc.fileService.UploadFile(
		c.Request.Context(), ownerID, bizID, bizType, attType,
		open, file.Size, file.Filename, file.Header.Get("Content-Type"),
	)
	if err != nil {
		result.FailWithMessage(err.Error(), c)
		return
	}

	result.OkData(gin.H{
		"attachmentId": att.ID,
		"ownerId":      ownerID,
		"bizType":      att.BizType,
		"bizId":        att.BizID,
		"type":         att.Type,
		"fileName":     file.Filename,
		"fileSize":     file.Size,
		"objectName":   att.OssKey,   // 存数据库用这个
		"url":          presignedURL, // 前端展示用这个，2小时有效
		"expiresIn":    7200,         // 2小时有效（秒）
	}, c)
}

type DeleteFileReq struct {
	FileName string `json:"fileName" binding:"required" example:"xxxx.png"`
}

// DeletePictureFile 删除图片文件
// @Summary 删除图片文件
// @Tags 文件
// @Param req body DeleteFileReq true "删除文件请求参数"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/delete/picture [post]
func (fc *FileHandler) DeletePictureFile(c *gin.Context) {
	req, ok := utils.BindJSON[DeleteFileReq](c)
	if !ok {
		return
	}
	ownerID, ok := fc.caller(c)
	if !ok {
		return
	}

	// 获取objectName，按归属拼路径
	objectName := utils.BuildObjectKey(utils.ObjPrefixSys, entity.BizTypeAvatar, utils.ObjOwner(ownerID), req.FileName)
	bucketName := config.Config.Minio.Bucket
	err := utils.DeleteMinioFile(c, initializer.MinioClient, bucketName, objectName)
	if err != nil {
		result.FailWithMessage(err.Error(), c)
		return
	}
	result.OkMessage(c, "删除成功")
}

// Download 下载文件
// @Summary 下载文件
// @Tags 文件
// @Param req body dto.DownloadResult true "下载文件请求参数"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/download [post]
func (fc *FileHandler) Download(c *gin.Context) {
	req, ok := utils.BindJSON[dto.DownloadResult](c)
	if !ok {
		return
	}

	expires := time.Minute * 15 // 默认15分钟
	if req.ExpiresHour > 0 && req.ExpiresHour <= 168 {
		expires = time.Duration(req.ExpiresHour) * time.Hour
	}

	objectName := utils.BuildObjectKey(utils.ObjOwner(req.OwnerId), req.FileName)
	presignedURL, err := fc.fileService.GetPresignedURL(c.Request.Context(), objectName, expires)
	if err != nil {
		result.FailWithMessage(err.Error(), c)
		return
	}
	c.Redirect(http.StatusTemporaryRedirect, presignedURL)
}

// GetPresignedURL 获取文件临时访问链接
// @Summary 获取文件临时访问链接
// @Tags 文件
// @Param req body dto.GetPresignedURLReq true "获取文件临时访问链接请求参数"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/presigned/url [post]
func (fc *FileHandler) GetPresignedURL(c *gin.Context) {
	req, ok := utils.BindJSON[dto.GetPresignedURLReq](c)
	if !ok {
		return
	}

	expires := time.Hour * 2 // 默认 2 小时
	if req.ExpiresHour > 0 && req.ExpiresHour <= 168 {
		expires = time.Duration(req.ExpiresHour) * time.Hour
	}

	url, err := fc.fileService.GetPresignedURL(c.Request.Context(), req.ObjectName, expires)
	if err != nil {
		result.FailWithMessage(err.Error(), c)
		return
	}

	result.OkData(gin.H{
		"url":       url,
		"expiresIn": expires.Seconds(),
	}, c)
}

// MyFiles 我的文件列表
// @Summary 我的上传文件分页列表，只查自己，可按 bizType 与 type 过滤
// @Tags 文件
// @Param req query dto.AttachmentPageDTO false "查询参数"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/my/list [get]
func (fc *FileHandler) MyFiles(c *gin.Context) {
	ownerID, ok := fc.caller(c)
	if !ok {
		return
	}
	q, ok := utils.BindQuery[dto.AttachmentPageDTO](c)
	if !ok {
		return
	}
	data, err := fc.fileService.MyFiles(c.Request.Context(), ownerID, q)
	if err != nil {
		result.FailCodeMessage(err.Error(), c)
		return
	}
	result.OkData(data, c)
}

// InitChunkUpload 初始化分片上传
// @Summary 初始化分片上传任务，返回 uploadId 供分片上传与断点续传
// @Tags 文件
// @Accept json
// @Param req body dto.ChunkInitDTO true "初始化分片上传参数"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/chunk/init [post]
func (fc *FileHandler) InitChunkUpload(c *gin.Context) {
	req, ok := utils.BindJSON[dto.ChunkInitDTO](c)
	if !ok {
		return
	}
	ownerID, ok := fc.caller(c)
	if !ok {
		return
	}
	task, err := fc.fileService.InitChunkUpload(c.Request.Context(), ownerID, req.BizType, req.FileName, req.FileSize, req.ChunkSize, req.TotalChunks)
	if err != nil {
		result.FailWithMessage(err.Error(), c)
		return
	}
	result.OkData(task, c)
}

// UploadChunk 上传单个分片
// @Summary 上传单个分片，multipart 表单带 uploadId、chunkIndex 与 file
// @Tags 文件
// @Accept multipart/form-data
// @Param uploadId formData string true "上传任务ID"
// @Param chunkIndex formData int true "分片序号从0开始"
// @Param file formData file true "分片数据"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/chunk/upload [post]
func (fc *FileHandler) UploadChunk(c *gin.Context) {
	ownerID, ok := fc.caller(c)
	if !ok {
		return
	}
	uploadID := c.PostForm("uploadId")
	if uploadID == "" {
		result.FailWithMessage("uploadId 不能为空", c)
		return
	}
	chunkIndex, err := strconv.Atoi(c.PostForm("chunkIndex"))
	if err != nil || chunkIndex < 0 {
		result.FailWithMessage("chunkIndex 必须是非负整数", c)
		return
	}
	file, err := c.FormFile("file")
	if err != nil {
		result.FailWithMessage("上传失败："+err.Error(), c)
		return
	}
	open, err := file.Open()
	if err != nil {
		result.FailWithMessage("文件打开失败！", c)
		return
	}
	defer open.Close()

	if err := fc.fileService.UploadChunk(c.Request.Context(), ownerID, uploadID, chunkIndex, open); err != nil {
		result.FailWithMessage(err.Error(), c)
		return
	}
	result.OkMessage(c, "分片上传成功")
}

// MergeChunks 合并分片
// @Summary 合并分片上传 MinIO 并登记附件，返回 objectName 与预签名 url
// @Tags 文件
// @Accept json
// @Param req body dto.ChunkMergeDTO true "合并分片参数"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/chunk/merge [post]
func (fc *FileHandler) MergeChunks(c *gin.Context) {
	req, ok := utils.BindJSON[dto.ChunkMergeDTO](c)
	if !ok {
		return
	}
	ownerID, ok := fc.caller(c)
	if !ok {
		return
	}
	att, presignedURL, err := fc.fileService.MergeChunks(c.Request.Context(), ownerID, req.UploadID, req.BizID)
	if err != nil {
		result.FailWithMessage(err.Error(), c)
		return
	}
	result.OkData(gin.H{
		"attachmentId": att.ID,
		"ownerId":      att.UserID,
		"bizType":      att.BizType,
		"bizId":        att.BizID,
		"type":         att.Type,
		"fileName":     att.Filename,
		"fileSize":     att.Size,
		"objectName":   att.OssKey,   // 存数据库用这个
		"url":          presignedURL, // 前端展示用这个，2小时有效
		"expiresIn":    7200,         // 2小时有效，秒
	}, c)
}

// ChunkProgress 分片上传进度
// @Summary 查询分片上传进度与缺失分片列表，断点续传用
// @Tags 文件
// @Param uploadId query string true "上传任务ID"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/chunk/progress [get]
func (fc *FileHandler) ChunkProgress(c *gin.Context) {
	ownerID, ok := fc.caller(c)
	if !ok {
		return
	}
	uploadID := c.Query("uploadId")
	if uploadID == "" {
		result.FailWithMessage("uploadId 不能为空", c)
		return
	}
	progress, err := fc.fileService.ChunkProgress(c.Request.Context(), ownerID, uploadID)
	if err != nil {
		result.FailWithMessage(err.Error(), c)
		return
	}
	result.OkData(progress, c)
}

// CancelChunkUpload 取消分片上传
// @Summary 取消分片上传，清理已传分片与任务
// @Tags 文件
// @Accept json
// @Param req body dto.ChunkCancelDTO true "取消分片上传参数"
// @Success 200 {object} result.R
// @Security BearerAuth
// @Router /file/chunk/cancel [post]
func (fc *FileHandler) CancelChunkUpload(c *gin.Context) {
	req, ok := utils.BindJSON[dto.ChunkCancelDTO](c)
	if !ok {
		return
	}
	ownerID, ok := fc.caller(c)
	if !ok {
		return
	}
	if err := fc.fileService.CancelChunkUpload(c.Request.Context(), ownerID, req.UploadID); err != nil {
		result.FailWithMessage(err.Error(), c)
		return
	}
	result.OkMessage(c, "已取消上传")
}
