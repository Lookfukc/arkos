package utils

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
)

// DecodeBase64Image 解码 base64 图片
// 返回: 图片数据流, contentType, error
func DecodeBase64Image(base64Str string) (*bytes.Reader, string, error) {
	if strings.HasPrefix(base64Str, "data:") {
		parts := strings.Split(base64Str, ",")
		if len(parts) != 2 {
			return nil, "", errors.New("无效的 base64 格式")
		}

		contentType := "image/jpeg"
		if strings.Contains(parts[0], "image/png") {
			contentType = "image/png"
		} else if strings.Contains(parts[0], "image/jpg") {
			contentType = "image/jpeg"
		} else if strings.Contains(parts[0], "image/webp") {
			contentType = "image/webp"
		}

		base64Str = parts[1]

		decoded, err := base64.StdEncoding.DecodeString(base64Str)
		if err != nil {
			return nil, "", err
		}
		return bytes.NewReader(decoded), contentType, nil

	}
	return nil, "", errors.New("不是有效的 base64 图片数据")
}

// ExtractBaseURL 提取url
func ExtractBaseURL(c *gin.Context) string {
	origin := c.GetHeader("Origin")
	if origin != "" {
		return origin // Origin 本身就只有 https://www.sban.top，不带路径
	}
	// 没有 Origin 时自己拼
	scheme := "https"
	if c.Request.TLS == nil {
		scheme = "http"
	}
	return fmt.Sprintf("%s://%s", scheme, c.Request.Host)
}

func GetBaseURLFromCtx(ctx context.Context) string {
	if baseURL, ok := ctx.Value("baseURL").(string); ok && baseURL != "" {
		return baseURL
	}
	return ""
}
