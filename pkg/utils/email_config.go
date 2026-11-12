package utils

import (
	"arkos/internal/config"
	"arkos/internal/global"
	"fmt"
	"strings"

	"gopkg.in/gomail.v2"
)

// EmailConfig 邮箱配置
type EmailConfig struct {
	SMTPHost string
	SMTPPort int
	Username string
	Password string // 授权码
}

// SendEmailCode 发送 HTML 校验 验证码邮件
func SendEmailCode(to string, code string) error {
	// 构建 map，从 config 读取
	emailConfigs := make(map[string]config.EmailSender) // 或直接用 config 包里的类型
	for _, s := range config.Config.Email.Senders {
		emailConfigs[s.Domain] = s
	}

	domain := config.Config.Email.DefaultSender
	cfg, ok := emailConfigs[domain]
	if !ok {
		global.Log.Printf("不支持的邮箱类型: %s", domain)
		return fmt.Errorf("不支持的邮箱类型: %s", domain)
	}
	// HTML 邮件内容
	body := fmt.Sprintf(`
	<html>
	  <body style="font-family: Arial, sans-serif; background-color: #f4f4f4; padding: 20px;">
	    <div style="max-width: 500px; margin: auto; background: white; padding: 20px; border-radius: 8px; text-align: center;">
	      <h2 style="color: #333;">您的验证码</h2>
	      <div style="font-size: 32px; color: #4CAF50; font-weight: bold; margin: 20px 0;">
	        %s
	      </div>
	      <p style="color: #666;">此验证码 5 分钟内有效，请勿泄露给他人。</p>
	    </div>
	  </body>
	</html>
	`, code)

	// 发送邮件
	m := gomail.NewMessage()
	m.SetHeader("From", cfg.Username)
	// 设置发送人名称
	m.SetAddressHeader("From", cfg.Username, "汤汤裱画笔记")
	m.SetHeader("To", to)
	m.SetHeader("Subject", "您的验证码")
	m.SetBody("text/html", body)

	d := gomail.NewDialer(cfg.SMTPHost, cfg.SMTPPort, cfg.Username, cfg.Password)
	d.SSL = true

	if err := d.DialAndSend(m); err != nil {
		global.Log.Printf("[SendEmail ERROR] 发送失败（邮箱: %s, 收件人: %s, 错误: %v）\n",
			cfg.Username, to, err)

		if strings.Contains(err.Error(), "Invalid user or password") ||
			strings.Contains(err.Error(), "authentication failed") {
			global.Log.Printf("[SendEmail WARNING] 邮箱 %s 的授权码可能已过期，请更新！\n", cfg.Username)
		}
		return err
	}

	global.Log.Printf("[SendEmail INFO] 邮件发送成功（发件人: %s → 收件人: %s）\n", cfg.Username, to)
	return nil
}

// SendAlertEmail 发送巡检告警邮件
func SendAlertEmail(to, title, content string) error {
	emailCfgs := make(map[string]config.EmailSender)
	for _, s := range config.Config.Email.Senders {
		emailCfgs[s.Domain] = s
	}

	domain := config.Config.Email.DefaultSender
	cfg, ok := emailCfgs[domain]
	if !ok {
		return fmt.Errorf("不支持的邮箱类型: %s", domain)
	}

	body := fmt.Sprintf(`
<html>
  <body style="font-family: Arial, sans-serif; background-color: #f4f4f4; padding: 20px;">
    <div style="max-width: 600px; margin: auto; background: white; padding: 24px; border-radius: 8px;">
      <h2 style="color: #333; border-bottom: 2px solid #e74c3c; padding-bottom: 10px;">
        XT 智能运维告警通知
      </h2>
      <div style="background: #fff9f9; border-left: 4px solid #e74c3c; padding: 12px; margin: 16px 0;">
        <strong>告警标题：</strong>%s
      </div>
      <div style="background: #f9f9f9; padding: 16px; border-radius: 4px; white-space: pre-wrap; line-height: 1.6;">
        %s
      </div>
      <p style="color: #999; font-size: 12px; margin-top: 20px;">
        此邮件由 XT 智能运维系统自动发送，请勿回复。
      </p>
    </div>
  </body>
</html>
`, title, content)

	m := gomail.NewMessage()
	m.SetHeader("From", cfg.Username)
	m.SetAddressHeader("From", cfg.Username, "XT智能运维系统")
	m.SetHeader("To", to)
	m.SetHeader("Subject", fmt.Sprintf("【运维告警】%s", title))
	m.SetBody("text/html", body)

	d := gomail.NewDialer(cfg.SMTPHost, cfg.SMTPPort, cfg.Username, cfg.Password)
	d.SSL = true

	if err := d.DialAndSend(m); err != nil {
		global.Log.Errorf("[AlertEmail] 发送失败 to=%s err=%v", to, err)
		return err
	}

	global.Log.Infof("[AlertEmail] 发送成功 to=%s title=%s", to, title)
	return nil
}
