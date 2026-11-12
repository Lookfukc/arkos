package utils

// VerifyCaptcha 验证码校验
/**
captchaAnswer：前端传递的数据
verifyCode：redis存储的数据
*/
func VerifyCaptcha(captchaAnswer, verifyCode string) bool {
	// 校验验证码
	return captchaAnswer == verifyCode
}
