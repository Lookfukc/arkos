package utils

import (
	"arkos/internal/config"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// 微信 OAuth 后端接口，测试号与正式移动应用同一套接口，换 appid 即迁移
// App 端拉起微信与 H5 网页授权产生的 code 都在这里换成 openid

// weChatTokenResp code 换 token 的响应
type weChatTokenResp struct {
	AccessToken string `json:"access_token"`
	OpenID      string `json:"openid"`
	UnionID     string `json:"unionid"`
	ErrCode     int    `json:"errcode"`
	ErrMsg      string `json:"errmsg"`
}

// weChatUserInfoResp 用户信息响应，昵称头像近年收紧可能为空
type weChatUserInfoResp struct {
	NickName   string `json:"nickname"`
	HeadImgURL string `json:"headimgurl"`
	ErrCode    int    `json:"errcode"`
}

// WeChatOpenConfig 取微信开放平台凭据
func WeChatOpenConfig() (appID, secret string) {
	return config.Config.WeChat.OpenAppID, config.Config.WeChat.OpenAppSecret
}

// WeChatCodeToToken 用授权 code 换 openid 与 unionid
// 走 config.wechat.open_app_id 与 open_app_secret，测试号填测试号凭据，正式换开放平台移动应用凭据
func WeChatCodeToToken(code string) (accessToken, openID, unionID string, err error) {
	appID, secret := WeChatOpenConfig()
	if appID == "" || secret == "" {
		return "", "", "", fmt.Errorf("微信登录未配置 open_app_id 或 open_app_secret")
	}
	api := fmt.Sprintf(
		"https://api.weixin.qq.com/sns/oauth2/access_token?appid=%s&secret=%s&code=%s&grant_type=authorization_code",
		url.QueryEscape(appID), url.QueryEscape(secret), url.QueryEscape(code))
	body, err := httpGetWithTimeout(api)
	if err != nil {
		return "", "", "", fmt.Errorf("请求微信接口失败: %w", err)
	}
	var resp weChatTokenResp
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", "", "", fmt.Errorf("解析微信响应失败: %w", err)
	}
	if resp.ErrCode != 0 || resp.OpenID == "" {
		return "", "", "", fmt.Errorf("微信授权失败 errcode=%d errmsg=%s", resp.ErrCode, resp.ErrMsg)
	}
	return resp.AccessToken, resp.OpenID, resp.UnionID, nil
}

// WeChatUserInfo 拉微信昵称头像，拿不到返回空串不报错
// 微信近年收紧了该接口，新应用可能返回空，调用方必须容忍空值
func WeChatUserInfo(accessToken, openID string) (nickname, avatar string) {
	api := fmt.Sprintf(
		"https://api.weixin.qq.com/sns/userinfo?access_token=%s&openid=%s&lang=zh_CN",
		url.QueryEscape(accessToken), url.QueryEscape(openID))
	body, err := httpGetWithTimeout(api)
	if err != nil {
		return "", ""
	}
	var resp weChatUserInfoResp
	if err := json.Unmarshal(body, &resp); err != nil || resp.ErrCode != 0 {
		return "", ""
	}
	return resp.NickName, resp.HeadImgURL
}

// WeChatOAuthURL 生成 H5 网页授权跳转链接，调试链路用
func WeChatOAuthURL(redirectURI string) string {
	appID, _ := WeChatOpenConfig()
	return fmt.Sprintf(
		"https://open.weixin.qq.com/connect/oauth2/authorize?appid=%s&redirect_uri=%s&response_type=code&scope=snsapi_userinfo&state=debug#wechat_redirect",
		url.QueryEscape(appID), url.QueryEscape(redirectURI))
}

// httpGetWithTimeout 带超时的 GET，返回响应体
func httpGetWithTimeout(api string) ([]byte, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(api)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	buf := make([]byte, 0, 1024)
	tmp := make([]byte, 4096)
	for {
		n, rErr := resp.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if n == 0 || len(buf) > 1<<20 {
			break
		}
		if rErr != nil {
			break
		}
	}
	return buf, nil
}
