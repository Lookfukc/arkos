package common

import (
	"path/filepath"
	"strings"
)

// IsValidImageExtension 判断是否为支持的图片文件扩展名
func IsValidImageExtension(filename string) bool {
	allowedExtensions := []string{
		".jpg", ".jpeg", ".png", ".gif", ".bmp", ".webp", ".tiff",
	}
	return IsValidFileExtension(filename, allowedExtensions)
}

// IsValidAudioExtension 判断是否为支持的音频文件扩展名
func IsValidAudioExtension(filename string) bool {
	allowedExtensions := []string{
		".mp3", ".wav", ".flac", ".aac", ".ogg", ".m4a", ".wma", ".aiff",
	}
	return IsValidFileExtension(filename, allowedExtensions)
}

// IsValidVideoExtension 判断是否为支持的视频文件扩展名
func IsValidVideoExtension(filename string) bool {
	allowedExtensions := []string{
		".mp4", ".mov", ".avi", ".mkv", ".flv", ".wmv", ".webm", ".3gp", ".m4v",
	}
	return IsValidFileExtension(filename, allowedExtensions)
}

// IsValidDocumentExtension 判断是否为支持的文档文件扩展名（用于 AI 聊天附件）
func IsValidDocumentExtension(filename string) bool {
	allowedExtensions := []string{
		// 文本文件
		".txt", ".md", ".csv",
		// PDF
		".pdf",
		// Office 文档
		".doc", ".docx", // Word
		".xls", ".xlsx", ".xlsm", // Excel
		".ppt", ".pptx", // PowerPoint
	}
	return IsValidFileExtension(filename, allowedExtensions)
}

// IsValidAttachmentExtension 判断是否为支持的附件文件扩展名（图片 + 文档）
func IsValidAttachmentExtension(filename string) bool {
	isBool := false
	if IsValidImageExtension(filename) ||
		IsValidAudioExtension(filename) ||
		IsValidVideoExtension(filename) ||
		IsValidDocumentExtension(filename) {
		isBool = true
	}
	// 再检查是否为文档
	return isBool
}

// 媒体类型识别结果，按扩展名白名单归类
const (
	MediaTypeImage = "image"
	MediaTypeVideo = "video"
	MediaTypeAudio = "audio"
	MediaTypeFile  = "file"
)

// DetectMediaType 按扩展名识别媒体类型，图片音频视频各归其类，文档归文件
// 不在任何白名单内返回 false，调用方按不支持的类型拒绝
func DetectMediaType(filename string) (string, bool) {
	switch {
	case IsValidImageExtension(filename):
		return MediaTypeImage, true
	case IsValidAudioExtension(filename):
		return MediaTypeAudio, true
	case IsValidVideoExtension(filename):
		return MediaTypeVideo, true
	case IsValidDocumentExtension(filename):
		return MediaTypeFile, true
	}
	return "", false
}

// IsValidFileExtension 通用方法：检查文件扩展名是否在允许列表中
func IsValidFileExtension(filename string, allowedExtensions []string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	for _, validExt := range allowedExtensions {
		if ext == validExt {
			return true
		}
	}
	return false
}
