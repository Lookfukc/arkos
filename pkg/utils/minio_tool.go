package utils

import (
	"arkos/internal/config"
	"context"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/minio/minio-go/v7"
)

// 对象路径前缀常量
const (
	ObjPrefixApp   = "app"   // APP 端文件，双端项目用
	ObjPrefixAdmin = "admin" // 管理端文件，双端项目用
	ObjPrefixSys   = "sys"   // 本项目单端前缀
)

// UploadFile 上传
func UploadFile(c *gin.Context, minioClient *minio.Client, bucketName, objectName string, file multipart.File, fileSize int64, contentType string) (string, error) {
	_, err := minioClient.PutObject(
		c,
		bucketName,
		objectName,
		file,
		fileSize,
		minio.PutObjectOptions{ContentType: contentType},
	)
	if err != nil {
		log.Printf("文件上传到 MinIO 失败: %v", err)
		return "", err
	}
	// 拼接文件访问 URL
	scheme := "https"
	//if config.Config.Minio.Secure {
	//	scheme = "https"
	//}
	return fmt.Sprintf("%s://%s/%s/%s", scheme, config.Config.Minio.Endpoint, bucketName, objectName), nil
}

// DownloadFileToResponse 从 MinIO 下载文件并写入响应流
func DownloadFileToResponse(c *gin.Context, client *minio.Client, bucketName, objectName string) error {
	// 获取文件元信息
	stat, err := client.StatObject(c, bucketName, objectName, minio.StatObjectOptions{})
	if err != nil {
		return fmt.Errorf("获取文件信息失败: %w", err)
	}

	// 获取文件对象流
	obj, err := client.GetObject(c, bucketName, objectName, minio.GetObjectOptions{})
	if err != nil {
		return fmt.Errorf("下载文件失败: %w", err)
	}
	defer obj.Close()

	// 确定 Content-Type
	contentType := stat.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// 设置响应头（浏览器下载）
	c.Header("Content-Type", contentType)
	c.Header("Content-Length", strconv.FormatInt(stat.Size, 10))
	encodedName := url.PathEscape(objectName)
	c.Header("Content-Disposition", fmt.Sprintf(
		"attachment; filename=\"%s\"; filename*=UTF-8''%s",
		objectName,
		encodedName,
	))

	// 写出文件数据到响应体
	if _, err := io.Copy(c.Writer, obj); err != nil {
		return fmt.Errorf("文件传输中断: %w", err)
	}
	return nil
}

// UploadFileReader 上传文件（使用 io.Reader）
func UploadFileReader(ctx context.Context, minioClient *minio.Client, bucketName, objectName string, reader io.Reader, fileSize int64, contentType string) (string, error) {
	_, err := minioClient.PutObject(
		ctx,
		bucketName,
		objectName,
		reader,
		fileSize,
		minio.PutObjectOptions{ContentType: contentType},
	)
	if err != nil {
		log.Printf("文件上传到 MinIO 失败: %v", err)
		return "", err
	}

	// 拼接文件访问 URL
	scheme := "https"
	if !config.Config.Minio.Secure {
		scheme = "http"
	}

	return fmt.Sprintf("%s://%s/%s/%s", scheme, config.Config.Minio.Endpoint, bucketName, objectName), nil
}

// DeleteMinioFile 删除Minio文件
func DeleteMinioFile(c context.Context, client *minio.Client, bucketName, objectName string) error {
	err := client.RemoveObject(c, bucketName, objectName, minio.RemoveObjectOptions{})
	if err != nil {
		fmt.Printf("删除 MinIO 文件失败: %v\n", err)
		return err
	}
	fmt.Printf("已删除 MinIO 文件: %s/%s\n", bucketName, objectName)
	return nil
}

// RenameMinioFile 重命名 MinIO 文件
func RenameMinioFile(c context.Context, client *minio.Client, bucketName, oldObjectName, newObjectName string) error {
	// 复制文件到新名称
	src := minio.CopySrcOptions{
		Bucket: bucketName,
		Object: oldObjectName,
	}
	dst := minio.CopyDestOptions{
		Bucket: bucketName,
		Object: newObjectName,
	}

	_, err := client.CopyObject(c, dst, src)
	if err != nil {
		log.Printf("复制文件失败: %v", err)
		return fmt.Errorf("复制文件失败: %w", err)
	}

	// 删除旧文件
	err = client.RemoveObject(c, bucketName, oldObjectName, minio.RemoveObjectOptions{})
	if err != nil {
		log.Printf("删除旧文件失败: %v", err)
		return fmt.Errorf("删除旧文件失败: %w", err)
	}
	log.Printf("文件重命名成功: %s → %s", oldObjectName, newObjectName)
	return nil
}

// BuildObjectPath 生成 MinIO 对象路径
// userId: 用户 ID
// fileName: 原始文件名
func BuildObjectPath(userId uint64, fileName string) string {
	if userId == 0 {
		return fileName // 根目录
	}
	return fmt.Sprintf("user_%d/%s", userId, fileName)
}

func BuildObjectNoPath(userId uint64, fileName string) string {
	return fmt.Sprintf("avatar/user_%d/%s", userId, fileName)
}

// BuildFileObjectPath 生成 MinIO 对象路径
// userId: 用户 ID
// fileName: 原始文件名
func BuildFileObjectPath(path string, userId uint64, fileName string) string {
	if userId == 0 {
		return fileName // 根目录
	}
	return fmt.Sprintf("%s/user_%d/%s", path, userId, fileName)
}

// BuildObjectKey 按传入顺序拼接非空段生成 MinIO 对象路径
func BuildObjectKey(parts ...string) string {
	segs := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			segs = append(segs, part)
		}
	}
	return strings.Join(segs, "/")
}

// ObjOwnerUser App 用户归属段
func ObjOwnerUser(id uint64) string {
	return fmt.Sprintf("user_%d", id)
}

// ObjOwnerAdmin 管理员归属段
func ObjOwnerAdmin(id uint64) string {
	return fmt.Sprintf("admin_%d", id)
}

// ObjOwner 归属者段，按用户ID隔离对象目录
func ObjOwner(id uint64) string {
	return fmt.Sprintf("user_%d", id)
}

// BuildMinioFileURL 拼接文件访问 URL
func BuildMinioFileURL(objectName string) string {
	scheme := "http"
	if config.Config.Minio.Secure {
		scheme = "https"
	}
	endpoint := strings.TrimSuffix(config.Config.Minio.Endpoint, "/")
	return fmt.Sprintf("%s://%s/%s/%s", scheme, endpoint, config.Config.Minio.Bucket, objectName)
}

// GetMinioObject 获取 MinIO 对象流
func GetMinioObject(ctx context.Context, client *minio.Client, bucketName, objectName string) (io.ReadCloser, error) {
	object, err := client.GetObject(ctx, bucketName, objectName, minio.GetObjectOptions{})
	if err != nil {
		log.Printf("从 MinIO 获取对象失败: %v", err)
		return nil, err
	}

	_, err = object.Stat()
	if err != nil {
		object.Close()
		log.Printf("检查 MinIO 对象元信息失败: %v", err)
		return nil, err
	}
	return object, nil
}

// ExtractObjectNameFromURL 从MinIO URL中提取objectName
func ExtractObjectNameFromURL(fileURL string, userID uint64) string {
	// 示例URL: http://minio.example.com/bucket/user_123/video_xxx.mp4
	// 需要提取: user_123/video_xxx.mp4
	parts := strings.Split(fileURL, "/")
	if len(parts) < 2 {
		return ""
	}

	// 找到 user_{userID} 的位置
	userPrefix := fmt.Sprintf("user_%d", userID)
	for i, part := range parts {
		if part == userPrefix && i+1 < len(parts) {
			// 返回从 user_xxx 开始到结尾的路径
			return strings.Join(parts[i:], "/")
		}
	}

	return ""
}

// GeneratePresignedURL 生成预签名临时访问 URL
// expires: 有效期，例如 time.Hour * 24 表示 24 小时，最长 7 天
func GeneratePresignedURL(ctx context.Context, client *minio.Client, bucketName, objectName string, expires time.Duration) (string, error) {
	reqParams := make(url.Values)
	presignedURL, err := client.PresignedGetObject(
		ctx,
		bucketName,
		objectName,
		expires,
		reqParams,
	)
	if err != nil {
		return "", fmt.Errorf("生成预签名 URL 失败: %w", err)
	}
	return presignedURL.String(), nil
}

// PresignedPutURL 生成预签名上传（PUT）URL，供前端直传 MinIO
// expires: 有效期，例如 time.Minute * 30
func PresignedPutURL(ctx context.Context, client *minio.Client, bucketName, objectName string, expires time.Duration) (string, error) {
	presignedURL, err := client.PresignedPutObject(ctx, bucketName, objectName, expires)
	if err != nil {
		return "", fmt.Errorf("生成预签名上传 URL 失败: %w", err)
	}
	return presignedURL.String(), nil
}

// ExtractObjectNameFromURLv2 从完整 MinIO URL 中提取 objectName
// 兼容历史存量数据（数据库里存的是完整 URL 的情况）
// 例: http://minio.example.com/my-bucket/ai/user_1/a.pdf → ai/user_1/a.pdf
func ExtractObjectNameFromURLv2(fileURL, bucketName string) string {
	marker := "/" + bucketName + "/"
	idx := strings.Index(fileURL, marker)
	if idx == -1 {
		// 本身可能就是 objectName，原样返回
		return fileURL
	}
	return fileURL[idx+len(marker):]
}
