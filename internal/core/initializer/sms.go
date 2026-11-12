package initializer

import (
	"arkos/internal/config"
	"arkos/internal/global"

	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/client"
	dypnsapi "github.com/alibabacloud-go/dypnsapi-20170525/v3/client"
	dysms "github.com/alibabacloud-go/dysmsapi-20170525/v3/client"
	"github.com/alibabacloud-go/tea/tea"
	credential "github.com/aliyun/credentials-go/credentials"
)

func InitSMS() error {
	c := config.Config.Aliyun.SMS
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = "dysmsapi.aliyuncs.com"
	}
	// 创建阿里云凭证
	cred, err := credential.NewCredential(&credential.Config{
		Type:            tea.String("access_key"),
		AccessKeyId:     tea.String(c.AccessKeyId),
		AccessKeySecret: tea.String(c.AccessKeySecret),
	})
	if err != nil {
		global.Log.Debugf("[InitSMS] 初始化阿里云凭证失败:", err)
		return err
	}
	global.Log.Debugf("[InitSMS] 阿里云凭证初始化成功")

	// 创建客户端
	oa := &openapi.Config{
		Credential: cred,
		Endpoint:   tea.String(endpoint),
	}
	client, err := dysms.NewClient(oa)
	if err != nil {
		global.Log.Debugf("[InitSMS] 创建阿里云短信客户端失败:", err)
		return err
	}
	global.Log.Debugf("[InitSMS] 阿里云短信服务客户端创建成功")

	// 保存到全局变量
	global.SMSClient = client

	// 日志输出
	if global.Log != nil {
		global.Log.Debugf("阿里云短信服务初始化成功")
	}

	return nil
}

// InitSmsAuth 初始化号码认证服务（dypnsapi）客户端，用于 SendSMSByAuth / VerifySmsCode。
// 非阻断式：失败仅返回 error，由调用方决定是否告警继续。
func InitSmsAuth() error {
	c := config.Config.Aliyun.SmsAuth
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = "dysmsapi.aliyuncs.com"
	}
	// 创建阿里云凭证
	cred, err := credential.NewCredential(&credential.Config{
		Type:            tea.String("access_key"),
		AccessKeyId:     tea.String(c.AccessKeyId),
		AccessKeySecret: tea.String(c.AccessKeySecret),
	})
	if err != nil {
		global.Log.Debugf("[InitSmsAuth] 初始化阿里云凭证失败:", err)
		return err
	}
	global.Log.Debugf("[InitSmsAuth] 阿里云号码认证服务凭证初始化成功")

	// 创建号码认证客户端
	oa := &openapi.Config{
		Credential: cred,
		Endpoint:   tea.String(endpoint),
	}
	client, err := dypnsapi.NewClient(oa)
	if err != nil {
		global.Log.Debugf("[InitSmsAuth] 创建号码认证客户端失败:", err)
		return err
	}
	global.Log.Debugf("[InitSmsAuth] 号码认证客户端创建成功")

	// 保存到全局变量
	global.SmsAuthClient = client

	// 日志输出
	if global.Log != nil {
		global.Log.Debugf("号码认证服务初始化成功")
	}

	return nil
}
