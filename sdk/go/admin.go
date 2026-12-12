package arkos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Grant 表示一条访问密钥授权规则。
type Grant struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
	Perm   string `json:"perm"` // readonly | readwrite | admin
}

// CreateKeyRequest 是创建访问密钥的请求参数。
type CreateKeyRequest struct {
	Name        string  `json:"name"`
	Grants      []Grant `json:"grants"`
	ExpiresDays int     `json:"expiresDays,omitempty"` // 0 表示永不过期
}

// CreatedKey 是创建访问密钥的返回结果（SecretKey 仅在创建时返回一次）。
type CreatedKey struct {
	AccessKey string  `json:"accessKey"`
	SecretKey string  `json:"secretKey"`
	Name      string  `json:"name"`
	Grants    []Grant `json:"grants"`
	Enabled   bool    `json:"enabled"`
}

// AdminClient 连接 arkos 管理口（默认 http://127.0.0.1:9001），用于以代码方式建桶与创建访问密钥。
// 数据口（:9000）不暴露管理接口，因此管理操作必须走管理口。
type AdminClient struct {
	endpoint string
	username string
	password string
	token    string
	http     *http.Client
}

// NewAdmin 创建一个管理口客户端。adminEndpoint 示例："http://127.0.0.1:9001"。
func NewAdmin(adminEndpoint, username, password string, httpClient ...*http.Client) *AdminClient {
	if !strings.Contains(adminEndpoint, "://") {
		adminEndpoint = "http://" + adminEndpoint
	}
	hc := &http.Client{}
	if len(httpClient) > 0 && httpClient[0] != nil {
		hc = httpClient[0]
	}
	return &AdminClient{
		endpoint: strings.TrimRight(adminEndpoint, "/"),
		username: username,
		password: password,
		http:     hc,
	}
}

// Login 登录管理口并缓存访问令牌。其他方法在未登录时会自动调用 Login。
func (a *AdminClient) Login(ctx context.Context) error {
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	err := a.call(ctx, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": a.username,
		"password": a.password,
	}, false, &out)
	if err != nil {
		return err
	}
	a.token = out.AccessToken
	return nil
}

// CreateBucket 通过管理口创建存储桶（支持同时设置公开读与容量配额，quotaBytes=0 表示不限）。
func (a *AdminClient) CreateBucket(ctx context.Context, name string, publicRead bool, quotaBytes int64) error {
	return a.call(ctx, http.MethodPost, "/api/v1/buckets", map[string]any{
		"name":       name,
		"publicRead": publicRead,
		"quotaBytes": quotaBytes,
	}, true, nil)
}

// CreateKey 创建一把 S3 访问密钥，返回 AccessKey 与一次性 SecretKey。
func (a *AdminClient) CreateKey(ctx context.Context, req CreateKeyRequest) (CreatedKey, error) {
	var out CreatedKey
	err := a.call(ctx, http.MethodPost, "/api/v1/keys", req, true, &out)
	return out, err
}

// DeleteKey 删除指定的访问密钥。
func (a *AdminClient) DeleteKey(ctx context.Context, accessKey string) error {
	return a.call(ctx, http.MethodDelete, "/api/v1/keys/"+awsEncode(accessKey), nil, true, nil)
}

// CreateBucketWithKey 一步完成：创建存储桶 + 为该桶创建专属授权密钥。
// perm 可选 "readonly" 或 "readwrite"（留空默认 "readwrite"）。
func (a *AdminClient) CreateBucketWithKey(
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
	if err := a.CreateBucket(ctx, bucket, publicRead, quotaBytes); err != nil {
		return CreatedKey{}, err
	}
	return a.CreateKey(ctx, CreateKeyRequest{
		Name:        keyName,
		Grants:      []Grant{{Bucket: bucket, Prefix: "", Perm: perm}},
		ExpiresDays: expiresDays,
	})
}

func (a *AdminClient) call(ctx context.Context, method, apiPath string, body any, needAuth bool, dest any) error {
	if needAuth && a.token == "" {
		if err := a.Login(ctx); err != nil {
			return err
		}
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.endpoint+apiPath, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if needAuth {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("arkos admin: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if resp.StatusCode >= 300 || env.Code != 200 {
		return fmt.Errorf("arkos admin: HTTP %d (code=%d): %s", resp.StatusCode, env.Code, env.Msg)
	}
	if dest != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		return json.Unmarshal(env.Data, dest)
	}
	return nil
}
