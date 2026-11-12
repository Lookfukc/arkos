package services

import (
	"context"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"time"

	"arkos/internal/config"
	"arkos/internal/core/initializer"
	"arkos/internal/global"
	"arkos/internal/models/dto"
	"arkos/internal/models/entity"
	"arkos/internal/models/vo"
	"arkos/internal/repositories"
	"arkos/pkg/common"
	"arkos/pkg/utils"

	"github.com/google/uuid"
)

type FileService struct {
	attachmentRepo repositories.AttachmentRepository
}

func NewFileService(attachmentRepo *repositories.AttachmentRepository) *FileService {
	return &FileService{*attachmentRepo}
}

// objectKey 生成对象路径：端前缀 + 业务类型 + 归属段 + 文件名
func objectKey(ownerID uint64, bizType, fileName string) string {
	return utils.BuildObjectKey(utils.ObjPrefixSys, bizType, utils.ObjOwner(ownerID), fileName)
}

// UploadImage 上传图片并登记附件，用于头像等小图场景
func (fs *FileService) UploadImage(ctx context.Context, ownerID uint64, file io.Reader, fileSize int64, fileName, contentType string) (*entity.Attachment, string, error) {
	bucket := config.Config.Minio.Bucket
	objectName := objectKey(ownerID, entity.BizTypeAvatar, fileName)

	_, err := utils.UploadFileReader(ctx, initializer.MinioClient, bucket, objectName, file, fileSize, contentType)
	if err != nil {
		global.Log.Errorf("上传图片失败: fileName=%s, error=%v", fileName, err)
		return nil, "", fmt.Errorf("上传图片失败: %w", err)
	}

	att := &entity.Attachment{
		UserID: ownerID, BizType: entity.BizTypeAvatar, Type: entity.AttachmentTypeImage,
		OssKey: objectName, Filename: fileName, Mime: contentType, Size: fileSize,
	}
	if err := fs.attachmentRepo.Create(ctx, att); err != nil {
		// 登记失败回滚 MinIO 对象，不留孤儿文件
		global.Log.Errorf("[FileService.UploadImage] 附件登记失败，回滚 MinIO: objectName=%s err=%v", objectName, err)
		if delErr := utils.DeleteMinioFile(ctx, initializer.MinioClient, bucket, objectName); delErr != nil {
			global.Log.Errorf("[FileService.UploadImage] 回滚 MinIO 失败: objectName=%s err=%v", objectName, delErr)
		}
		return nil, "", fmt.Errorf("附件登记失败: %w", err)
	}

	presignedURL, err := utils.GeneratePresignedURL(ctx, initializer.MinioPresignClient, bucket, objectName, time.Hour)
	if err != nil {
		global.Log.Errorf("生成预签名 URL 失败: objectName=%s, error=%v", objectName, err)
		return nil, "", fmt.Errorf("生成预签名 URL 失败: %w", err)
	}

	global.Log.Infof("上传图片成功: fileName=%s, objectName=%s attachmentId=%d", fileName, objectName, att.ID)
	return att, presignedURL, nil
}

// UploadFile 上传媒体文件并登记附件，通用链路
// bizType 业务类型取 entity.BizTypeXxx 常量；bizID 业务单ID，直传先传后关联场景传 0 由业务保存时回填
func (fs *FileService) UploadFile(ctx context.Context, ownerID uint64, bizID uint64, bizType string, attachmentType entity.AttachmentType, file io.Reader, fileSize int64, fileName, contentType string) (*entity.Attachment, string, error) {
	bucket := config.Config.Minio.Bucket
	objectName := objectKey(ownerID, bizType, fileName)
	_, err := utils.UploadFileReader(ctx, initializer.MinioClient, bucket, objectName, file, fileSize, contentType)
	if err != nil {
		global.Log.Errorf("[FileService.UploadFile] MinIO 上传失败: ownerID=%d bizType=%s file=%s err=%v", ownerID, bizType, fileName, err)
		return nil, "", fmt.Errorf("上传文件失败: %w", err)
	}
	att := &entity.Attachment{
		UserID: ownerID, BizType: bizType, BizID: bizID, Type: attachmentType,
		OssKey: objectName, Filename: fileName, Mime: contentType, Size: fileSize,
	}
	if err := fs.attachmentRepo.Create(ctx, att); err != nil {
		global.Log.Errorf("[FileService.UploadFile] 附件登记失败，回滚 MinIO: objectName=%s err=%v", objectName, err)
		if delErr := utils.DeleteMinioFile(ctx, initializer.MinioClient, bucket, objectName); delErr != nil {
			global.Log.Errorf("[FileService.UploadFile] 回滚 MinIO 失败: objectName=%s err=%v", objectName, delErr)
		}
		return nil, "", fmt.Errorf("附件登记失败: %w", err)
	}

	presignedURL, err := utils.GeneratePresignedURL(ctx, initializer.MinioPresignClient, bucket, objectName, time.Hour*2)
	if err != nil {
		global.Log.Errorf("[FileService.UploadFile] 生成预签名 URL 失败: objectName=%s, error=%v", objectName, err)
		return nil, "", fmt.Errorf("生成预签名 URL 失败: %w", err)
	}

	global.Log.Infof("[FileService.UploadFile] 上传成功: ownerID=%d bizType=%s attachmentID=%d objectName=%s", ownerID, bizType, att.ID, objectName)
	return att, presignedURL, nil
}

// MyFiles 我的文件分页列表，只查自己，可按业务与媒体类型过滤
func (fs *FileService) MyFiles(ctx context.Context, ownerID uint64, q *dto.AttachmentPageDTO) (*common.PageVO, error) {
	q.InitDefaultValue()
	total, list, err := fs.attachmentRepo.FindByOwner(ctx, ownerID, q)
	if err != nil {
		return nil, err
	}
	// 一对一同名字段映射，用 PageConverter 行内转换
	return common.NewPageConverter[entity.Attachment, vo.AttachmentItemVO]().
		WithData(list).
		WithTotal(total).
		WithPage(q.Page).
		WithPageSize(q.PageSize).
		Build(), nil
}

// chunkUploadMaxSize 分片上传单文件上限，不够再进配置
const chunkUploadMaxSize = 500 * 1024 * 1024

// InitChunkUpload 初始化分片上传任务
// bizType 合并时决定对象路径与附件登记；直传先传后关联场景 bizID 由业务保存时回填
// 同文件同分片参数同归属重复 init 会复用已有任务，客户端断线重连后凭 uploadId 续传
func (fs *FileService) InitChunkUpload(ctx context.Context, ownerID uint64, bizType string, fileName string, fileSize, chunkSize int64, totalChunks int) (*vo.ChunkUploadTask, error) {
	if fileSize > chunkUploadMaxSize {
		return nil, fmt.Errorf("文件大小超过限制，最大 500MB")
	}
	// 分片参数必须恰好覆盖文件，总量盖得住，去掉最后一片盖不住
	if fileSize > int64(totalChunks)*chunkSize || fileSize <= int64(totalChunks-1)*chunkSize {
		return nil, fmt.Errorf("分片参数与文件大小不匹配")
	}
	switch bizType {
	case entity.BizTypeAvatar, entity.BizTypeFile:
	default:
		return nil, fmt.Errorf("bizType 必须是 avatar 或 file")
	}
	// 媒体类型由扩展名识别，init 即校验，防止借分片通道传白名单外的类型
	detected, ok := common.DetectMediaType(fileName)
	if !ok {
		return nil, fmt.Errorf("上传的文件类型暂不支持")
	}

	task, err := utils.InitChunkUpload(fileName, fileSize, totalChunks, chunkSize, ownerID, bizType, detected)
	if err != nil {
		return nil, fmt.Errorf("初始化上传任务失败: %w", err)
	}

	uploaded, _, _, _ := utils.GetUploadProgress(task.UploadID)
	return &vo.ChunkUploadTask{
		UploadID: task.UploadID, FileName: task.FileName, FileSize: task.FileSize,
		ChunkSize: task.ChunkSize, TotalChunks: task.TotalChunks,
		BizType: task.BizType, MediaType: task.MediaType, Uploaded: uploaded,
	}, nil
}

// UploadChunk 上传单个分片，校验任务归属，防止拿到 uploadId 越权写分片
func (fs *FileService) UploadChunk(ctx context.Context, ownerID uint64, uploadID string, chunkIndex int, chunk io.Reader) error {
	if err := fs.checkChunkTaskOwner(uploadID, ownerID); err != nil {
		return err
	}
	if err := utils.SaveChunk(uploadID, chunkIndex, chunk); err != nil {
		return fmt.Errorf("保存分片失败: %w", err)
	}
	return nil
}

// MergeChunks 合并分片上传 MinIO 并登记附件
// 链路：本地合并 temp → BuildObjectKey 分层 → 传 MinIO → 登记 attachment → 清理 temp 与 Redis
// 登记失败回滚 MinIO 不留孤儿对象
// 分片落本地盘合并在本机完成，单实例部署成立，多实例需粘性路由或改 MinIO 原生分片
func (fs *FileService) MergeChunks(ctx context.Context, ownerID uint64, uploadID string, bizID uint64) (*entity.Attachment, string, error) {
	if err := fs.checkChunkTaskOwner(uploadID, ownerID); err != nil {
		return nil, "", err
	}
	complete, err := utils.IsUploadComplete(uploadID)
	if err != nil {
		return nil, "", fmt.Errorf("检查上传状态失败: %w", err)
	}
	if !complete {
		uploaded, total, _, _ := utils.GetUploadProgress(uploadID)
		return nil, "", fmt.Errorf("分片未全部上传（%d/%d）", uploaded, total)
	}

	task, err := utils.GetChunkUploadTask(uploadID)
	if err != nil {
		return nil, "", err
	}

	// 本地合并到临时文件，上传完即删
	mergedPath := filepath.Join(task.TempDir, "merged_"+uuid.New().String())
	if err := utils.MergeChunks(uploadID, mergedPath); err != nil {
		return nil, "", fmt.Errorf("分片合并失败: %w", err)
	}
	defer os.Remove(mergedPath)

	// mime 由扩展名推导，不信任客户端声明
	mimeType := mime.TypeByExtension(filepath.Ext(task.FileName))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	bucket := config.Config.Minio.Bucket
	objectName := objectKey(ownerID, task.BizType, task.FileName)
	f, err := os.Open(mergedPath)
	if err != nil {
		return nil, "", fmt.Errorf("打开合并文件失败: %w", err)
	}
	_, err = utils.UploadFileReader(ctx, initializer.MinioClient, bucket, objectName, f, task.FileSize, mimeType)
	f.Close()
	if err != nil {
		return nil, "", fmt.Errorf("上传 MinIO 失败: %w", err)
	}

	// 登记附件，失败回滚 MinIO 对象，不留孤儿文件
	att := &entity.Attachment{
		UserID: ownerID, BizType: task.BizType, BizID: bizID,
		Type: entity.AttachmentType(task.MediaType), OssKey: objectName,
		Filename: task.FileName, Mime: mimeType, Size: task.FileSize,
	}
	if err := fs.attachmentRepo.Create(ctx, att); err != nil {
		global.Log.Errorf("[FileService.MergeChunks] 附件登记失败，回滚 MinIO: objectName=%s err=%v", objectName, err)
		if delErr := utils.DeleteMinioFile(ctx, initializer.MinioClient, bucket, objectName); delErr != nil {
			global.Log.Errorf("[FileService.MergeChunks] 回滚 MinIO 失败: objectName=%s err=%v", objectName, delErr)
		}
		return nil, "", fmt.Errorf("附件登记失败: %w", err)
	}

	// 清理分片任务，本地 temp 与 Redis 一并清，失败不影响结果
	if err := utils.CleanupChunkUpload(uploadID); err != nil {
		global.Log.Warnf("[FileService.MergeChunks] 清理分片任务失败: uploadID=%s err=%v", uploadID, err)
	}

	presignedURL, err := utils.GeneratePresignedURL(ctx, initializer.MinioPresignClient, bucket, objectName, time.Hour*2)
	if err != nil {
		return nil, "", fmt.Errorf("生成预签名 URL 失败: %w", err)
	}

	global.Log.Infof("[FileService.MergeChunks] 分片上传完成: ownerID=%d bizType=%s attachmentID=%d objectName=%s",
		ownerID, task.BizType, att.ID, objectName)
	return att, presignedURL, nil
}

// CancelChunkUpload 取消分片上传，清理本地分片与 Redis 任务，校验归属
func (fs *FileService) CancelChunkUpload(ctx context.Context, ownerID uint64, uploadID string) error {
	if err := fs.checkChunkTaskOwner(uploadID, ownerID); err != nil {
		return err
	}
	if err := utils.CleanupChunkUpload(uploadID); err != nil {
		return fmt.Errorf("取消上传失败: %w", err)
	}
	return nil
}

// ChunkProgress 分片上传进度，缺失分片列表供断点续传补传
func (fs *FileService) ChunkProgress(ctx context.Context, ownerID uint64, uploadID string) (*vo.UploadProgress, error) {
	if err := fs.checkChunkTaskOwner(uploadID, ownerID); err != nil {
		return nil, err
	}
	uploaded, total, percentage, err := utils.GetUploadProgress(uploadID)
	if err != nil {
		return nil, fmt.Errorf("获取上传进度失败: %w", err)
	}
	missing, err := utils.GetMissingChunks(uploadID)
	if err != nil {
		return nil, fmt.Errorf("获取缺失分片失败: %w", err)
	}
	return &vo.UploadProgress{
		UploadID: uploadID, Uploaded: uploaded, Total: total,
		Percentage: percentage, Completed: uploaded == total, MissingChunks: missing,
	}, nil
}

// checkChunkTaskOwner 校验分片任务归属，归属者一致才放行
func (fs *FileService) checkChunkTaskOwner(uploadID string, ownerID uint64) error {
	task, err := utils.GetChunkUploadTask(uploadID)
	if err != nil {
		return err
	}
	if task.OwnerID != ownerID {
		return fmt.Errorf("无权操作该上传任务")
	}
	return nil
}

// GetPresignedURL 获取文件临时访问链接
func (fs *FileService) GetPresignedURL(ctx context.Context, objectName string, expires time.Duration) (string, error) {
	bucket := config.Config.Minio.Bucket
	url, err := utils.GeneratePresignedURL(ctx, initializer.MinioPresignClient, bucket, objectName, expires)
	if err != nil {
		global.Log.Errorf("生成预签名 URL 失败: objectName=%s, error=%v", objectName, err)
		return "", err
	}
	return url, nil
}

// DeleteBizFiles 删除业务单挂载的全部附件，MinIO 对象与登记行一并清理
// 供业务功能在删除业务单时调用
func (fs *FileService) DeleteBizFiles(ctx context.Context, bizType string, bizID uint64) error {
	atts, err := fs.attachmentRepo.ListByBiz(ctx, bizType, bizID)
	if err != nil {
		return err
	}
	bucket := config.Config.Minio.Bucket
	for _, a := range atts {
		// 对象删除失败仅告警，登记行照删，避免残留半清理状态
		if delErr := utils.DeleteMinioFile(ctx, initializer.MinioClient, bucket, a.OssKey); delErr != nil {
			global.Log.Errorf("[FileService.DeleteBizFiles] MinIO 对象删除失败: ossKey=%s err=%v", a.OssKey, delErr)
		}
	}
	_, err = fs.attachmentRepo.DeleteByBiz(ctx, bizType, bizID)
	return err
}
