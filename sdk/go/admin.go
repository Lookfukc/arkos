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

// CreateKey 通过管理口创建一把 S3 访问密钥，返回 AccessKey 与一次性 SecretKey。
// 需要在 New(..., Options{AdminEndpoint, AdminUser, AdminPassword}) 中配置管理口信息。
func (c *Client) CreateKey(ctx context.Context, req CreateKeyRequest) (CreatedKey, error) {
	var out CreatedKey
	err := c.adminCall(ctx, http.MethodPost, "/api/v1/keys", req, true, &out)
	return out, err
}

// DeleteKey 通过管理口删除指定的访问密钥。
func (c *Client) DeleteKey(ctx context.Context, accessKey string) error {
	return c.adminCall(ctx, http.MethodDelete, "/api/v1/keys/"+awsEncode(accessKey), nil, true, nil)
}

// CreateBucketWithKey 一步完成：创建存储桶（支持公开读与容量配额）+ 为该桶创建专属授权密钥。
// perm 可选 "readonly" 或 "readwrite"（留空默认 "readwrite"）。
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
	if err := c.adminCall(ctx, http.MethodPost, "/api/v1/buckets", map[string]any{
		"name":       bucket,
		"publicRead": publicRead,
		"quotaBytes": quotaBytes,
	}, true, nil); err != nil {
		return CreatedKey{}, err
	}
	return c.CreateKey(ctx, CreateKeyRequest{
		Name:        keyName,
		Grants:      []Grant{{Bucket: bucket, Prefix: "", Perm: perm}},
		ExpiresDays: expiresDays,
	})
}

func (c *Client) adminLogin(ctx context.Context) error {
	if c.adminEndpoint == "" {
		return errors.New("arkos: Options.AdminEndpoint is required for key management")
	}
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	err := c.adminCall(ctx, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": c.adminUser,
		"password": c.adminPassword,
	}, false, &out)
	if err != nil {
		return err
	}
	c.adminToken = out.AccessToken
	return nil
}

func (c *Client) adminCall(ctx context.Context, method, apiPath string, body any, needAuth bool, dest any) error {
	if c.adminEndpoint == "" {
		return errors.New("arkos: Options.AdminEndpoint is required for key management")
	}
	if needAuth && c.adminToken == "" {
		if err := c.adminLogin(ctx); err != nil {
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
	req, err := http.NewRequestWithContext(ctx, method, c.adminEndpoint+apiPath, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if needAuth {
		req.Header.Set("Authorization", "Bearer "+c.adminToken)
	}
	resp, err := c.http.Do(req)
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
		return fmt.Errorf("arkos: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if resp.StatusCode >= 300 || env.Code != 200 {
		return fmt.Errorf("arkos: HTTP %d (code=%d): %s", resp.StatusCode, env.Code, env.Msg)
	}
	if dest != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		return json.Unmarshal(env.Data, dest)
	}
	return nil
}
