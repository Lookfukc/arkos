package utils

import (
	"arkos/internal/config"
	"arkos/internal/global"
	"errors"
	"fmt"
	"math/rand"
	"time"

	dypnsapi "github.com/alibabacloud-go/dypnsapi-20170525/v3/client"
	dysms "github.com/alibabacloud-go/dysmsapi-20170525/v3/client"
	"github.com/alibabacloud-go/tea/tea"
)

// SendSMSByStandard 通过常规短信服务（dysmsapi）发送验证码
// 适用场景：企业实名账号，已有审核通过的签名和模板
func SendSMSByStandard(phone string) (string, error) {
	// 生成随机6位验证码
	code := fmt.Sprintf("%06d", rand.New(rand.NewSource(time.Now().UnixNano())).Int31n(1000000))
	//code := GenerateRandomCode(6)
	// 拼模板参数
	templateParam := fmt.Sprintf(`{"code":"%s"}`, code)

	// 读取配置
	c := config.Config.Aliyun.SMS
	// 构造请求
	req := &dysms.SendSmsRequest{
		PhoneNumbers:  tea.String(phone),
		SignName:      tea.String(c.SignName),
		TemplateCode:  tea.String(c.TemplateCode),
		TemplateParam: tea.String(templateParam),
	}

	// 调用阿里云短信发送
	result, err := global.SMSClient.SendSms(req)
	if err != nil {
		return "", err
	}
	global.Log.Debugln("阿里云短信 result 结果：", result)
	if *result.Body.Code != "OK" {
		return "", fmt.Errorf("发送失败: %s", *result.Body.Message)
	}

	// 返回验证码给调用方
	return code, nil
}

// SendSMSByAuth 通过号码认证服务（dypnsapi）发送验证码
// 适用场景：个人实名账号，使用系统赠送签名和模板
func SendSMSByAuth(phone string) (string, error) {
	// 读取号码认证配置
	c := config.Config.Aliyun.SmsAuth
	// 号码认证的 SendSmsVerifyCode 接口由平台自动生成验证码
	// 我们只需要传模板参数，code 由阿里云生成并发送
	// 如果你希望自己生成验证码，可以把 TemplateParam 改为 {"code":"123456"}
	// 但推荐让平台生成，然后通过 CheckSmsVerifyCode 核验验证码

	// 构造请求 - 使用 dypnsapi 的 SendSmsVerifyCode
	req := &dypnsapi.SendSmsVerifyCodeRequest{
		PhoneNumber:   tea.String(phone),
		SignName:      tea.String(c.SignName),
		TemplateCode:  tea.String(c.TemplateCode),
		TemplateParam: tea.String(`{"code":"##code##","min":"5"}`), // 让平台生成6位验证码，5分钟有效
	}

	result, err := global.SmsAuthClient.SendSmsVerifyCode(req)
	if err != nil {
		return "", fmt.Errorf("号码认证短信发送失败: %w", err)
	}

	global.Log.Debugln("号码认证短信 result:", result)
	if *result.Body.Code != "OK" {
		return "", fmt.Errorf("号码认证短信发送失败: %s", *result.Body.Message)
	}

	// 注意：号码认证模式下，验证码由阿里云生成并发送
	// 你需要额外调用 CheckSmsVerifyCode 接口来核验用户输入的验证码
	// 这里返回空字符串表示验证码不由我们生成
	return "", nil
}

// VerifySmsCode 核验号码认证服务(SmsAuth)发送的验证码。
// 仅在发码用 SendSMSByAuth 后调用；核验结果以服务端 Model.VerifyResult 为准。
func VerifySmsCode(phone, code string) (bool, error) {
	if global.SmsAuthClient == nil {
		return false, errors.New("号码认证服务未启用")
	}
	req := &dypnsapi.CheckSmsVerifyCodeRequest{
		PhoneNumber: tea.String(phone),
		VerifyCode:  tea.String(code),
	}

	result, err := global.SmsAuthClient.CheckSmsVerifyCode(req)
	if err != nil {
		return false, fmt.Errorf("验证码核验失败: %w", err)
	}
	if result == nil || result.Body == nil || result.Body.Model == nil {
		return false, errors.New("验证码核验响应异常")
	}

	// 接口层是否成功（Code != OK = 系统级错误，单独报错）
	if result.Body.Code != nil && *result.Body.Code != "OK" {
		return false, fmt.Errorf("验证码核验接口失败: %s", tea.StringValue(result.Body.Message))
	}

	// 核验结果仅以 Model.VerifyResult 为准：PASS=通过，UNKNOWN=失败
	verifyResult := tea.StringValue(result.Body.Model.VerifyResult)
	passed := verifyResult == "PASS"
	global.Log.Debugf("验证码核验 verifyResult=%s passed=%v", verifyResult, passed)
	return passed, nil
}

func VerifySmsCodeTest(phone, code string) (bool, error) {
	key := PhoneKey("send:phone:", phone)
	stored, err := Get(key)
	if err != nil || stored == "" {
		return false, nil
	}
	if stored != code {
		return false, nil
	}
	Del(key) // 验证通过即删，一次性使用
	return true, nil
}
