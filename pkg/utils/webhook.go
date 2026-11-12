package utils

import (
	"arkos/internal/global"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// sendWebhook 通用 Webhook 发送
func sendWebhook(url string, body any, platform string) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("序列化失败: %w", err)
	}

	resp, err := http.Post(url, "application/json", bytes.NewBuffer(data))
	if err != nil {
		return fmt.Errorf("发送失败: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	global.Log.Infof("[%s] 状态码=%d 响应=%s", platform, resp.StatusCode, string(respBody))

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s 返回状态码: %d", platform, resp.StatusCode)
	}

	global.Log.Infof("[%s] 发送成功", platform)
	return nil
}

// SendFeishuAlert 发送飞书群机器人告警
func SendFeishuAlert(webhookURL, title, content string) error {
	if webhookURL == "" {
		return fmt.Errorf("飞书 Webhook 未配置")
	}

	body := map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"header": map[string]any{
				"title": map[string]any{
					"tag":     "plain_text",
					"content": fmt.Sprintf("🚨 %s", title),
				},
				"template": "red",
			},
			"elements": []map[string]any{
				{
					"tag": "div",
					"text": map[string]any{
						"tag":     "lark_md",
						"content": content,
					},
				},
				{"tag": "hr"},
				{
					"tag": "note",
					"elements": []map[string]any{
						{
							"tag":     "plain_text",
							"content": fmt.Sprintf("AI 运维系统 · %s", time.Now().Format("2006-01-02 15:04:05")),
						},
					},
				},
			},
		},
	}

	return sendWebhook(webhookURL, body, "飞书")
}

// SendDingtalkAlert 发送钉钉群机器人告警
func SendDingtalkAlert(webhookURL, title, content string) error {
	if webhookURL == "" {
		return fmt.Errorf("钉钉 Webhook 未配置")
	}

	body := map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]any{
			"title": fmt.Sprintf("🚨 %s", title),
			"text":  fmt.Sprintf("## 🚨 %s\n\n%s\n\n> AI 运维系统 · %s", title, content, time.Now().Format("2006-01-02 15:04:05")),
		},
	}

	return sendWebhook(webhookURL, body, "钉钉")
}

// SendWechatAlert 发送企业微信群机器人告警
func SendWechatAlert(webhookURL, title, content string) error {
	if webhookURL == "" {
		return fmt.Errorf("企业微信 Webhook 未配置")
	}

	body := map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]any{
			"content": fmt.Sprintf("## 🚨 %s\n\n%s\n\n> AI 运维系统 · %s", title, content, time.Now().Format("2006-01-02 15:04:05")),
		},
	}

	return sendWebhook(webhookURL, body, "企业微信")
}
