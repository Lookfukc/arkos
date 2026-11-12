package utils

import (
	"arkos/internal/global"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	ffmpeg "github.com/u2takey/ffmpeg-go"
)

// GetMediaDuration 获取音视频文件时长（秒）
func GetMediaDuration(filePath string) (float64, error) {
	info, err := ffmpeg.Probe(filePath)
	if err != nil {
		return 0, fmt.Errorf("ffprobe 执行失败: %w", err)
	}

	var probe struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			Duration   string `json:"duration"`
			DurationTs int64  `json:"duration_ts"`
			TimeBase   string `json:"time_base"`
		} `json:"streams"`
	}

	if err := json.Unmarshal([]byte(info), &probe); err != nil {
		return 0, fmt.Errorf("解析 ffprobe 输出失败: %w", err)
	}

	// 优先从 format.duration 获取
	if probe.Format.Duration != "" && probe.Format.Duration != "N/A" {
		if duration, err := strconv.ParseFloat(probe.Format.Duration, 64); err == nil && duration > 0 {
			return duration, nil
		}
	}

	// 从第一个视频流的 duration 获取
	for _, stream := range probe.Streams {
		if stream.Duration != "" && stream.Duration != "N/A" {
			if duration, err := strconv.ParseFloat(stream.Duration, 64); err == nil && duration > 0 {
				return duration, nil
			}
		}
	}

	// 从 duration_ts 和 time_base 计算（WebM 常用此方式）
	for _, stream := range probe.Streams {
		if stream.DurationTs > 0 && stream.TimeBase != "" {
			// time_base 格式如 "1/1000" 表示每个时间单位是 1/1000 秒
			parts := strings.Split(stream.TimeBase, "/")
			if len(parts) == 2 {
				numerator, err1 := strconv.ParseFloat(parts[0], 64)
				denominator, err2 := strconv.ParseFloat(parts[1], 64)
				if err1 == nil && err2 == nil && denominator > 0 {
					duration := float64(stream.DurationTs) * numerator / denominator
					if duration > 0 {
						return duration, nil
					}
				}
			}
		}
	}

	return 0, fmt.Errorf("未找到时长信息")
}

// GenerateVideoCover 从视频中截取第一帧作为封面
func GenerateVideoCover(videoPath string) (string, error) {
	dir := filepath.Dir(videoPath)
	base := filepath.Base(videoPath)
	ext := filepath.Ext(base)
	name := base[:len(base)-len(ext)]
	coverPath := filepath.Join(dir, fmt.Sprintf("%s_thumb.jpg", name))

	// 调用 ffmpeg 截图
	err := ffmpeg.Input(videoPath, ffmpeg.KwArgs{"ss": 0}).
		Output(coverPath, ffmpeg.KwArgs{
			"vframes": 1, // 只截取1帧
			"q:v":     2, // 质量等级（越小越好）
		}).
		OverWriteOutput().
		Run()

	if err != nil {
		return "", err
	}
	return coverPath, nil
}

// GenerateMediaCover 自动生成音/视频封面
func GenerateMediaCover(mediaURL string, isVideo bool) (string, error) {
	// 封面保存到本地临时文件
	tmpDir := os.TempDir()
	base := filepath.Base(mediaURL)
	name := base[:len(base)-len(filepath.Ext(base))]
	coverPath := filepath.Join(tmpDir, fmt.Sprintf("%s_thumb.jpg", name))

	var err error
	if isVideo {
		// 截取首帧
		err = ffmpeg.Input(mediaURL, ffmpeg.KwArgs{"ss": 0}).
			Output(coverPath, ffmpeg.KwArgs{
				"vframes": 1,
				"q:v":     2,
			}).
			OverWriteOutput().
			Run()
	} else {
		// 提取封面流
		err = ffmpeg.Input(mediaURL).
			Output(coverPath, ffmpeg.KwArgs{
				"an":     nil,
				"vcodec": "copy",
				"map":    "0:v",
			}).
			OverWriteOutput().
			Run()
	}

	if err != nil || !fileExists(coverPath) {
		global.Log.Debugf("正在生成默认封面...")
		err = GenerateDefaultCover(coverPath)
		if err != nil {
			return "", err
		}
	}
	return coverPath, nil
}

// GenerateDefaultCover 生成带文字的默认音频封面
func GenerateDefaultCover(path string) error {
	fontPath := getDefaultFontPath()

	// 构造 ffmpeg 命令
	cmd := exec.Command("ffmpeg",
		"-f", "lavfi",
		"-i", "color=c=gray:s=640x360:d=1",
		"-vf", fmt.Sprintf("drawtext=fontfile='%s':text='Music':fontcolor=white:fontsize=48:x=(w-text_w)/2:y=(h-text_h)/2", fontPath),
		"-frames:v", "1",
		path,
	)

	// 运行命令并捕获错误输出
	output, err := cmd.CombinedOutput()
	// 记录 ffmpeg 的完整输出日志
	global.Log.Debugf("[FFMPEG] 执行命令: %s", cmd.String())
	global.Log.Debugf("[FFMPEG] 输出信息:\n%s", string(output))

	if err != nil {
		global.Log.Errorf("[FFMPEG] 生成默认封面失败: %v", err)
		global.Log.Debugf("[FFMPEG] 失败输出信息:\n%s", string(output))
		return fmt.Errorf("生成默认封面失败: %v\n命令输出: %s", err, string(output))
	}
	global.Log.Debugf("[FFMPEG] 默认封面生成成功: %s", path)
	return nil
}

// 获取系统默认字体路径
func getDefaultFontPath() string {
	switch runtime.GOOS {
	case "windows":
		return "C:/Windows/Fonts/Arial.ttf"
	case "darwin":
		return "/Library/Fonts/Arial.ttf"
	default:
		return "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf"
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
