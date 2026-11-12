package utils

import (
	"arkos/internal/global"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	// Redis key 前缀
	RedisKeyChunkTask   = "arkos:chunk:task:"   // 任务信息
	RedisKeyChunkStatus = "arkos:chunk:status:" // 分片状态
	RedisKeyChunkLock   = "arkos:chunk:lock:"   // 分片上传锁

	// 默认过期时间
	TaskExpireTime = 24 * time.Hour  // 任务24小时过期
	ChunkLockTime  = 5 * time.Minute // 分片上传锁5分钟
)

// ChunkUploadTask 分片上传任务
// 分片落本地磁盘，合并上传 MinIO 后清理，单实例部署成立
// 多实例部署时同一任务的分片必须落在同一实例，届时换 MinIO 原生分片或粘性路由
type ChunkUploadTask struct {
	UploadID       string         `json:"uploadID"`       // 上传任务唯一标识
	FileName       string         `json:"fileName"`       // 原始文件名
	FileSize       int64          `json:"fileSize"`       // 文件总大小
	TotalChunks    int            `json:"totalChunks"`    // 总分片数
	ChunkSize      int64          `json:"chunkSize"`      // 每个分片大小
	UploadedChunks map[int]string `json:"uploadedChunks"` // 已上传的分片 chunkIndex -> chunkPath
	TempDir        string         `json:"tempDir"`        // 临时存储目录
	CreatedAt      int64          `json:"createdAt"`      // 创建时间戳
	OwnerID        uint64         `json:"ownerId"`        // 归属者ID，App用户ID或管理员ID
	BizType        string         `json:"bizType"`        // 业务类型，合并时决定对象路径与登记
	MediaType      string         `json:"mediaType"`      // 媒体类型 image/video/audio/file
}

// InitChunkUpload 初始化分片上传任务
// uploadID 由文件与归属指纹生成，同参数重复 init 复用已有任务，客户端断线重连后可续传
func InitChunkUpload(fileName string, fileSize int64, totalChunks int, chunkSize int64, ownerID uint64, bizType, mediaType string) (*ChunkUploadTask, error) {
	// 生成唯一的上传ID
	uploadID := generateUploadID(fileName, fileSize, chunkSize, totalChunks, ownerID)

	// 检查任务是否存在
	taskKey := RedisKeyChunkTask + uploadID
	exists, err := Exists(taskKey)
	if err != nil {
		return nil, fmt.Errorf("检查任务失败: %w", err)
	}

	if exists {
		// 任务存在，直接返回已有的任务
		return GetChunkUploadTask(uploadID)
	}

	// 在当前项目里创建临时目录
	tempDir := filepath.Join("temp", "chunk_uploads", uploadID)
	if err := os.MkdirAll(tempDir, 0755); err != nil {
		return nil, fmt.Errorf("创建临时目录失败: %w", err)
	}

	task := &ChunkUploadTask{
		UploadID:    uploadID,
		FileName:    fileName,
		FileSize:    fileSize,
		TotalChunks: totalChunks,
		ChunkSize:   chunkSize,
		TempDir:     tempDir,
		CreatedAt:   time.Now().Unix(),
		OwnerID:     ownerID,
		BizType:     bizType,
		MediaType:   mediaType,
	}

	// 保存任务到redis
	taskData, err := json.Marshal(task)
	if err != nil {
		return nil, fmt.Errorf("序列化任务失败: %w", err)
	}

	if err := Set(taskKey, taskData, TaskExpireTime); err != nil {
		return nil, fmt.Errorf("保存任务到 Redis 失败: %w", err)
	}
	// 初始化分片状态哈希表
	statusKey := RedisKeyChunkStatus + uploadID
	statusMap := make(map[string]interface{})
	for i := 0; i < totalChunks; i++ {
		statusMap[strconv.Itoa(i)] = "pending" // pending, uploading, completed
	}

	if err := HMSetWithExpire(statusKey, statusMap, TaskExpireTime); err != nil {
		return nil, fmt.Errorf("初始化分片状态失败: %w", err)
	}

	return task, nil
}

// GetChunkUploadTask 获取上传任务
func GetChunkUploadTask(uploadID string) (*ChunkUploadTask, error) {
	taskKey := RedisKeyChunkTask + uploadID
	taskData, err := Get(taskKey)
	if err != nil {
		return nil, fmt.Errorf("获取任务失败: %w", err)
	}

	if taskData == "" {
		return nil, fmt.Errorf("任务不存在")
	}

	var task ChunkUploadTask
	if err := json.Unmarshal([]byte(taskData), &task); err != nil {
		return nil, fmt.Errorf("解析任务失败: %w", err)
	}

	return &task, nil
}

// SaveChunk 保存分片
func SaveChunk(uploadID string, chunkIndex int, chunkData io.Reader) error {
	// 获取任务信息
	task, err := GetChunkUploadTask(uploadID)
	if err != nil {
		return err
	}
	// 检查分片索引是否有效
	if chunkIndex < 0 || chunkIndex >= task.TotalChunks {
		return fmt.Errorf("无效的分片索引: %d", chunkIndex)
	}

	// 获取分片上传锁防止重复上传
	lockKey := RedisKeyChunkLock + uploadID + ":" + strconv.Itoa(chunkIndex)
	locked, err := tryLock(lockKey, ChunkLockTime)

	if err != nil {
		return fmt.Errorf("获取上传锁失败: %w", err)
	}
	if !locked {
		return fmt.Errorf("分片 %d 正在上传中，请稍后重试", chunkIndex)
	}
	defer Del(lockKey)

	// 检查分片是否已上传
	statusKey := RedisKeyChunkStatus + uploadID
	status, err := HGet(statusKey, strconv.Itoa(chunkIndex))
	if err != nil {
		return fmt.Errorf("获取分片状态失败: %w", err)
	}
	if status == "completed" {
		return nil // 分片已上传，直接返回
	}
	// 更新状态为上传中
	if err := HSet(statusKey, strconv.Itoa(chunkIndex), "uploading"); err != nil {
		return fmt.Errorf("更新分片状态失败: %w", err)
	}

	// 保存分片到临时文件
	chunkPath := filepath.Join(task.TempDir, fmt.Sprintf("chunk_%d", chunkIndex))
	file, err := os.Create(chunkPath)
	if err != nil {
		err := HSet(statusKey, strconv.Itoa(chunkIndex), "failed")
		if err != nil {
			return err
		}
		return fmt.Errorf("创建分片文件失败: %w", err)
	}
	defer file.Close()

	if _, err := io.Copy(file, chunkData); err != nil {
		err := os.Remove(chunkPath)
		if err != nil {
			return err
		}
		errs := HSet(statusKey, strconv.Itoa(chunkIndex), "failed")
		if errs != nil {
			return errs
		}
		return fmt.Errorf("保存分片数据失败: %w", err)
	}

	// 更新状态为已完成
	if err := HSet(statusKey, strconv.Itoa(chunkIndex), "completed"); err != nil {
		return fmt.Errorf("更新分片状态失败: %w", err)
	}

	// 延长任务过期时间
	if err := Expire(RedisKeyChunkTask+uploadID, TaskExpireTime); err != nil {
		return fmt.Errorf("延长任务过期时间失败: %w", err)
	}

	return nil
}

// GetUploadProgress 获取上传进度
func GetUploadProgress(uploadID string) (uploaded int, total int, percentage float64, err error) {
	task, err := GetChunkUploadTask(uploadID)
	if err != nil {
		return 0, 0, 0, err
	}

	total = task.TotalChunks

	// 从 Redis 获取所有分片状态
	statusKey := RedisKeyChunkStatus + uploadID
	statuses := make([]string, total)
	for i := 0; i < total; i++ {
		statuses[i] = strconv.Itoa(i)
	}

	results, err := HMGet(statusKey, statuses...)
	if err != nil {
		return 0, total, 0, fmt.Errorf("获取分片状态失败: %w", err)
	}

	// 统计已完成的分片数
	uploaded = 0
	for _, result := range results {
		if result != nil && result.(string) == "completed" {
			uploaded++
		}
	}

	if total > 0 {
		percentage = float64(uploaded) / float64(total) * 100
	}

	return uploaded, total, percentage, nil
}

// IsUploadComplete 检查是否所有分片都已上传
func IsUploadComplete(uploadID string) (bool, error) {
	uploaded, total, _, err := GetUploadProgress(uploadID)
	if err != nil {
		return false, err
	}
	return uploaded == total, nil
}

// MergeChunks 合并所有分片
func MergeChunks(uploadID string, outputPath string) error {
	// 检查是否完成
	complete, err := IsUploadComplete(uploadID)
	if err != nil {
		return err
	}
	if !complete {
		return fmt.Errorf("分片未全部上传，无法合并")
	}

	// 获取任务信息
	task, err := GetChunkUploadTask(uploadID)
	if err != nil {
		return err
	}

	// 确保输出目录存在
	outputDir := filepath.Dir(outputPath)
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return fmt.Errorf("创建输出目录失败: %w", err)
	}

	// 创建输出文件
	outputFile, err := os.Create(outputPath)
	if err != nil {
		return fmt.Errorf("创建输出文件失败: %w", err)
	}
	defer outputFile.Close()

	// 按顺序合并分片
	for i := 0; i < task.TotalChunks; i++ {
		chunkPath := filepath.Join(task.TempDir, fmt.Sprintf("chunk_%d", i))

		chunkFile, err := os.Open(chunkPath)
		if err != nil {
			return fmt.Errorf("打开分片 %d 失败: %w", i, err)
		}

		if _, err := io.Copy(outputFile, chunkFile); err != nil {
			chunkFile.Close()
			return fmt.Errorf("合并分片 %d 失败: %w", i, err)
		}
		chunkFile.Close()
	}

	return nil
}

// CleanupChunkUpload 清理上传任务
func CleanupChunkUpload(uploadID string) error {
	// 获取任务信息
	task, err := GetChunkUploadTask(uploadID)
	if err != nil {
		// 任务不存在，尝试清理可能残留的数据
		Del(RedisKeyChunkTask + uploadID)
		Del(RedisKeyChunkStatus + uploadID)
		return nil
	}

	// 删除临时目录
	if task.TempDir != "" {
		if err := os.RemoveAll(task.TempDir); err != nil {
			return fmt.Errorf("删除临时目录失败: %w", err)
		}
	}

	// 删除 Redis 数据
	Del(RedisKeyChunkTask + uploadID)
	Del(RedisKeyChunkStatus + uploadID)

	// 删除可能存在的锁
	for i := 0; i < task.TotalChunks; i++ {
		lockKey := RedisKeyChunkLock + uploadID + ":" + strconv.Itoa(i)
		Del(lockKey)
	}

	return nil
}

// CleanupExpiredChunkUploads 清理过期上传任务超过24小时未完成
func CleanupExpiredChunkUploads() error {
	// Redis 会自动清理过期的 key，清理对应的临时文件
	tempBaseDir := filepath.Join("temp", "chunk_uploads")

	entries, err := os.ReadDir(tempBaseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // 目录不存在，无需清理
		}
		return fmt.Errorf("读取临时目录失败: %w", err)
	}
	now := time.Now()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		uploadID := entry.Name()
		taskKey := RedisKeyChunkTask + uploadID

		// 检查 Redis 中是否还存在该任务
		exists, err := Exists(taskKey)
		if err != nil {
			continue
		}

		// 如果 Redis 中不存在，说明已过期，删除临时文件
		if !exists {
			dirPath := filepath.Join(tempBaseDir, uploadID)
			info, err := os.Stat(dirPath)
			if err != nil {
				continue
			}

			// 如果目录超过25小时未修改，删除（比 Redis 过期时间多1小时作为缓冲）
			if now.Sub(info.ModTime()) > 25*time.Hour {
				if rmErr := os.RemoveAll(dirPath); rmErr != nil {
					global.Log.Warnf("[chunk] 清理过期分片临时目录失败: dir=%s err=%v", dirPath, rmErr)
				}
			}
		}
	}
	return nil
}

// tryLock 尝试获取分布式锁，原子 SETNX，抢不到返回 false
func tryLock(key string, expiration time.Duration) (bool, error) {
	return SetNX(key, "1", expiration)
}

// generateUploadID 生成上传任务唯一标识
// 不掺时间戳，同文件同分片参数同归属生成同一 ID，重复 init 自然复用任务实现断点续传
func generateUploadID(fileName string, fileSize, chunkSize int64, totalChunks int, ownerID uint64) string {
	data := fmt.Sprintf("%s_%d_%d_%d_%d", fileName, fileSize, chunkSize, totalChunks, ownerID)
	hash := md5.Sum([]byte(data))
	return hex.EncodeToString(hash[:])
}

// GetMissingChunks 获取缺失的分片列表（用于断点续传）
func GetMissingChunks(uploadID string) ([]int, error) {
	task, err := GetChunkUploadTask(uploadID)
	if err != nil {
		return nil, err
	}

	statusKey := RedisKeyChunkStatus + uploadID
	missing := make([]int, 0)

	for i := 0; i < task.TotalChunks; i++ {
		status, err := HGet(statusKey, strconv.Itoa(i))
		if err != nil {
			return nil, fmt.Errorf("获取分片 %d 状态失败: %w", i, err)
		}

		if status != "completed" {
			missing = append(missing, i)
		}
	}

	return missing, nil
}
