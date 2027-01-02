package arkos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Grant 表示一条访问密钥授权规则。
type Grant struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
	Perm   string `json:"perm"` // readonly | readwrite | admin
}

// CreateKeyRequest 是创建访问密钥的请求参数。
type CreateKeyRequest struct {
	Name   string  `json:"name"`
	Grants []Grant `json:"grants"`
	// ExpiresDays 是密钥的有效天数，从创建那一刻算起；0 表示永不过期。
	ExpiresDays int `json:"expiresDays"`
}

// CreatedKey 是创建访问密钥的返回结果（SecretKey 仅在创建时返回一次）。
type CreatedKey struct {
	AccessKey string  `json:"accessKey"`
	SecretKey string  `json:"secretKey"`
	Name      string  `json:"name"`
	Grants    []Grant `json:"grants"`
	Enabled   bool    `json:"enabled"`
}

// CreateKey 通过管理口创建一把 S3 访问密钥，返回 AccessKey 与一次性 SecretKey。
// 需要在 New(..., Options{AdminEndpoint, AdminUser, AdminPassword}) 中配置管理口信息。
func (c *Client) CreateKey(ctx context.Context, req CreateKeyRequest) (CreatedKey, error) {
	// 有效期换算成绝对的过期时间（RFC 3339，UTC）传给服务端。
	body := struct {
		Name      string  `json:"name"`
		Grants    []Grant `json:"grants"`
		ExpiresAt string  `json:"expiresAt,omitempty"`
	}{Name: req.Name, Grants: req.Grants}
	if req.ExpiresDays > 0 {
		body.ExpiresAt = time.Now().Add(time.Duration(req.ExpiresDays) * 24 * time.Hour).UTC().Format(time.RFC3339)
	}
	var out CreatedKey
	err := c.adminCall(ctx, http.MethodPost, "/api/v1/keys", body, true, &out)
	return out, err
}

// DeleteKey 通过管理口删除指定的访问密钥。
func (c *Client) DeleteKey(ctx context.Context, accessKey string) error {
	return c.adminCall(ctx, http.MethodDelete, "/api/v1/keys/"+awsEncode(accessKey), nil, true, nil)
}

// CreateBucketWithKey 一步完成：创建存储桶（支持公开读与容量配额）+ 为该桶创建专属授权密钥。
// perm 可选 "readonly" 或 "readwrite"（留空默认 "readwrite"）；expiresDays 是密钥的有效天数，0 表示永不过期。
func (c *Client) CreateBucketWithKey(
	ctx context.Context,
	bucket, keyName, perm string,
	publicRead bool,
	quotaBytes int64,
	expiresDays int,
) (CreatedKey, error) {
	if perm == "" {
		perm = "readwrite"
	}
	if keyName == "" {
		keyName = bucket + "-key"
	}
	if err := c.createBucketAdmin(ctx, bucket, publicRead, quotaBytes); err != nil {
		return CreatedKey{}, err
	}
	return c.CreateKey(ctx, CreateKeyRequest{
		Name:        keyName,
		Grants:      []Grant{{Bucket: bucket, Prefix: "", Perm: perm}},
		ExpiresDays: expiresDays,
	})
}

// AdminError 是管理口返回的失败：HTTP 状态码、业务码和服务端给的说明。
// 用 errors.As 可以取出它，按 Status 判断是哪种失败（401 没有登录或登录已失效，403 没有权限，404 不存在）。
type AdminError struct {
	Status int
	Code   int
	Msg    string
}

func (e *AdminError) Error() string {
	return fmt.Sprintf("arkos: HTTP %d (code=%d): %s", e.Status, e.Code, e.Msg)
}

// adminCall 调一次管理接口。需要登录的接口在令牌失效（HTTP 401）时会自动换一对令牌再试一次。
func (c *Client) adminCall(ctx context.Context, method, apiPath string, body any, needAuth bool, dest any) error {
	if c.adminEndpoint == "" {
		return errors.New("arkos: Options.AdminEndpoint is required for key management")
	}
	token := ""
	if needAuth {
		var err error
		if token, err = c.adminAccessToken(ctx); err != nil {
			return err
		}
	}
	err := c.adminSend(ctx, method, apiPath, body, token, dest)
	var ae *AdminError
	if !needAuth || !errors.As(err, &ae) || ae.Status != http.StatusUnauthorized {
		return err
	}
	if token, err = c.adminRenew(ctx, token); err != nil {
		return err
	}
	return c.adminSend(ctx, method, apiPath, body, token, dest)
}

// adminAccessToken 返回可用的访问令牌，还没有就先登录。
func (c *Client) adminAccessToken(ctx context.Context) (string, error) {
	c.adminMu.Lock()
	defer c.adminMu.Unlock()
	if c.adminToken != "" {
		return c.adminToken, nil
	}
	if err := c.adminLogin(ctx); err != nil {
		return "", err
	}
	return c.adminToken, nil
}

// adminRenew 在访问令牌 stale 被拒绝之后换一个新的。
// 同一时刻只有一个协程在做这件事：先用刷新令牌续期（不产生新的登录记录），续不了再用账号密码重新登录。
// 进来时发现别的协程已经换过令牌了，就直接用换好的那个。
func (c *Client) adminRenew(ctx context.Context, stale string) (string, error) {
	c.adminMu.Lock()
	defer c.adminMu.Unlock()
	if c.adminToken == "" || c.adminToken == stale {
		if err := c.adminRefreshTokens(ctx); err != nil {
			if err := c.adminLogin(ctx); err != nil {
				return "", err
			}
		}
	}
	return c.adminToken, nil
}

// adminLogin 用账号密码登录并保存令牌。调用方持有 adminMu。
func (c *Client) adminLogin(ctx context.Context) error {
	var out struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
	}
	err := c.adminSend(ctx, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": c.adminUser,
		"password": c.adminPassword,
	}, "", &out)
	if err != nil {
		return err
	}
	if out.AccessToken == "" {
		return errors.New("arkos: admin login returned no access token")
	}
	c.adminToken, c.adminRefresh = out.AccessToken, out.RefreshToken
	return nil
}

// adminRefreshTokens 用刷新令牌换一对新令牌并保存。调用方持有 adminMu。
func (c *Client) adminRefreshTokens(ctx context.Context) error {
	if c.adminRefresh == "" {
		return errors.New("arkos: no refresh token")
	}
	var out struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
	}
	err := c.adminSend(ctx, http.MethodPost, "/api/v1/auth/refresh", map[string]string{
		"refreshToken": c.adminRefresh,
	}, "", &out)
	if err != nil {
		return err
	}
	if out.AccessToken == "" {
		return errors.New("arkos: refresh returned no access token")
	}
	c.adminToken, c.adminRefresh = out.AccessToken, out.RefreshToken
	return nil
}

// adminSend 发一次管理口请求：token 非空时带上 Bearer 令牌。
// 服务端回答成功时把 data 解析进 dest（dest 为 nil 时忽略）并返回 nil，否则返回 adminError。
// 管理口回「暂时不可用」（503）时等一会儿再发；其余失败不重试，重发登录、建桶这类请求可能做出重复的东西。
func (c *Client) adminSend(ctx context.Context, method, apiPath string, body any, token string, dest any) error {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return err
		}
	}
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		var err error
		if resp, err = c.adminOnce(ctx, method, apiPath, b, token); err != nil {
			return err
		}
		wait, again := c.retryAfter(ctx, method, nil, resp, err, attempt)
		if !again {
			break
		}
		discard(resp)
		if perr := pause(ctx, wait); perr != nil {
			return perr
		}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("arkos: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if resp.StatusCode >= 300 || env.Code != 200 {
		return &AdminError{Status: resp.StatusCode, Code: env.Code, Msg: env.Msg}
	}
	if dest != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		return json.Unmarshal(env.Data, dest)
	}
	return nil
}

// adminOnce 发出一次管理口请求，整个请求（连同读完应答）最多用 c.adminTimeout。
func (c *Client) adminOnce(ctx context.Context, method, apiPath string, body []byte, token string) (*http.Response, error) {
	return awaitBody(ctx, c.adminTimeout, func(ctx context.Context) (*http.Response, error) {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.adminEndpoint+apiPath, r)
		if err != nil {
			return nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return c.http.Do(req)
	})
}

// awaitBody 发出一个要把应答整个读完的请求，整个过程（发出、等应答、读完）最多用 d。
// 应答读完或关掉时才停表：提前取消 ctx 会把读到一半的应答切断。
func awaitBody(parent context.Context, d time.Duration, send func(context.Context) (*http.Response, error)) (*http.Response, error) {
	ctx, cancel := context.WithCancel(parent)
	timer := time.AfterFunc(d, cancel)
	resp, err := send(ctx)
	if err != nil {
		timer.Stop()
		if parent.Err() != nil {
			return nil, parent.Err()
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("arkos: 管理口请求超过了 %s", d)
		}
		return nil, err
	}
	resp.Body = &stopOnClose{ReadCloser: resp.Body, stop: func() { timer.Stop(); cancel() }}
	return resp, nil
}

type stopOnClose struct {
	io.ReadCloser
	stop func()
	once sync.Once
}

func (b *stopOnClose) Close() error {
	b.once.Do(b.stop)
	return b.ReadCloser.Close()
}
