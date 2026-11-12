package utils

import (
	"fmt"
	"os/exec"
	"path/filepath"
)

// ConvertToMP4 转换视频为 MP4 格式（优化版）
func ConvertToMP4(inputPath, outputPath string) error {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return fmt.Errorf("FFmpeg 未安装或不在 PATH 中")
	}

	args := []string{
		"-i", inputPath,
		// 视频编码
		"-c:v", "libx264",
		"-preset", "medium",
		"-crf", "23",
		// 音频编码（关键修改）
		"-c:a", "aac",
		"-b:a", "128k",
		"-ar", "48000", // 设置采样率为 48kHz
		"-ac", "2", // 设置为立体声
		"-strict", "experimental", // 允许实验性编码器
		// 容器优化
		"-movflags", "+faststart",
		"-f", "mp4", // 明确指定输出格式
		"-y",
		outputPath,
	}

	cmd := exec.Command("ffmpeg", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("FFmpeg 转换失败: %v, 输出: %s", err, string(output))
	}

	return nil
}

// ConvertToMP4WithCopy 如果编码兼容则直接复制流（最快）
func ConvertToMP4WithCopy(inputPath, outputPath string) error {
	args := []string{
		"-i", inputPath,
		"-c:v", "copy", // 直接复制视频流
		"-c:a", "aac", // 只转码音频
		"-b:a", "128k",
		"-ar", "48000",
		"-ac", "2",
		"-movflags", "+faststart",
		"-y",
		outputPath,
	}

	cmd := exec.Command("ffmpeg", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		// 如果复制失败，回退到完全转码
		fmt.Errorf("FFmpeg 转换失败: %v, 输出: %s", err, string(output))
		return ConvertToMP4(inputPath, outputPath)
	}

	return nil
}

// ConvertToMP4Fast 快速转换
func ConvertToMP4Fast(inputPath, outputPath string) error {
	args := []string{
		"-i", inputPath,
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-crf", "28",
		"-c:a", "aac",
		"-b:a", "96k",
		"-ar", "44100",
		"-ac", "2",
		"-movflags", "+faststart",
		"-y",
		outputPath,
	}

	cmd := exec.Command("ffmpeg", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("FFmpeg 转换失败: %v, 输出: %s", err, string(output))
	}

	return nil
}

// ConvertToMP4HighQuality 高质量转换
func ConvertToMP4HighQuality(inputPath, outputPath string) error {
	args := []string{
		"-i", inputPath,
		"-c:v", "libx264",
		"-preset", "slow",
		"-crf", "18",
		"-c:a", "aac",
		"-b:a", "192k",
		"-ar", "48000",
		"-ac", "2",
		"-movflags", "+faststart",
		"-y",
		outputPath,
	}

	cmd := exec.Command("ffmpeg", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("FFmpeg 转换失败: %v, 输出: %s", err, string(output))
	}

	return nil
}

func GetMP4OutputPath(inputPath string) string {
	dir := filepath.Dir(inputPath)
	base := filepath.Base(inputPath)
	ext := filepath.Ext(base)
	name := base[:len(base)-len(ext)]
	return filepath.Join(dir, name+".mp4")
}

// ValidateMediaFile 验证媒体文件是否有效
func ValidateMediaFile(filePath string) error {
	// 使用 ffprobe 验证文件
	cmd := exec.Command("ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		filePath,
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffprobe 验证失败: %v, 输出: %s", err, string(output))
	}

	// 检查是否有有效输出
	if len(output) == 0 {
		return fmt.Errorf("无法获取媒体信息")
	}

	return nil
}
