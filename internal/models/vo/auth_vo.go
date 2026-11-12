package vo

// LoginVO 登录返回
type LoginVO struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`         // access token 有效期，秒
	RefreshExpiresIn int64  `json:"refresh_expires_in"` // refresh token 有效期，秒
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`        // Authorization 头前缀，固定 Bearer，前端用 token_type 加空格加 token 拼请求头
	NotBeforePolicy  int    `json:"not-before-policy"` // OAuth2 标准响应占位字段，固定 0
	SessionState     string `json:"session_state"`     // 登录会话标识，同一会话内刷新 token 后不变
	Scope            string `json:"scope"`             // 授权范围，固定 profile
	MustChangePwd    bool   `json:"mustChangePwd"`     // 首次登录/被重置密码后为 true，前端应引导跳改密页
}

// UserProfileVO 我的资料
// 手机号邮箱只返回脱敏值，完整值走敏感查看接口
type UserProfileVO struct {
	ID            uint64 `json:"id,string"`
	UserName      string `json:"userName"`
	RealName      string `json:"realName"`
	NickName      string `json:"nickName"`
	Avatar        string `json:"avatar"`
	Gender        int8   `json:"gender"`
	Bio           string `json:"bio"`
	Phone         string `json:"phone"` // 脱敏 138****8000
	Email         string `json:"email"` // 脱敏 t***@x.com
	Age           int    `json:"age"`
	JobNo         string `json:"jobNo"`
	HireDate      string `json:"hireDate"`
	Birthday      string `json:"birthday"`
	MustChangePwd bool   `json:"mustChangePwd"`
}
