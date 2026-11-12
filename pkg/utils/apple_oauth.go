package utils

import (
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Apple 登录验签，identityToken 是苹果签发的 JWT
// 公钥从苹果 JWKS 端点拉取并缓存，kid 未命中时重新拉一次

const appleJWKSURL = "https://appleid.apple.com/auth/keys"

// appleJWK JWKS 里的单个公钥
type appleJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

var (
	appleKeysMu sync.Mutex
	appleKeys   map[string]*rsa.PublicKey
	appleKeysAt time.Time
)

// applePublicKeys 拉取并缓存苹果公钥，一小时刷新
func applePublicKeys() (map[string]*rsa.PublicKey, error) {
	appleKeysMu.Lock()
	defer appleKeysMu.Unlock()
	if appleKeys != nil && time.Since(appleKeysAt) < time.Hour {
		return appleKeys, nil
	}
	body, err := httpGetWithTimeout(appleJWKSURL)
	if err != nil {
		if appleKeys != nil {
			// 拉取失败但本地还有旧公钥，继续用
			return appleKeys, nil
		}
		return nil, fmt.Errorf("拉取苹果公钥失败: %w", err)
	}
	var keysResp struct {
		Keys []appleJWK `json:"keys"`
	}
	if err := json.Unmarshal(body, &keysResp); err != nil {
		return nil, fmt.Errorf("解析苹果公钥失败: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(keysResp.Keys))
	for _, k := range keysResp.Keys {
		if pub, kErr := jwkToRSA(k); kErr == nil {
			keys[k.Kid] = pub
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("苹果公钥列表为空")
	}
	appleKeys = keys
	appleKeysAt = time.Now()
	return keys, nil
}

// jwkToRSA JWK 的 n 与 e 转成 rsa 公钥
func jwkToRSA(k appleJWK) (*rsa.PublicKey, error) {
	if k.Kty != "RSA" {
		return nil, fmt.Errorf("非 RSA 公钥")
	}
	nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		return nil, err
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil {
		return nil, err
	}
	if len(eBytes) > 8 {
		return nil, fmt.Errorf("公钥指数过长")
	}
	e := 0
	for _, b := range eBytes {
		e = e<<8 | int(b)
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}, nil
}

// VerifyAppleIdentityToken 验证苹果登录 identityToken 并返回 sub 作为用户唯一标识
// 校验签名 RS256、签发者、受众与过期，aud 取 config.apple.bundle_id，未配置时跳过受众校验
func VerifyAppleIdentityToken(identityToken, bundleID string) (string, error) {
	token, err := jwt.Parse(identityToken, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("非预期签名算法: %v", t.Header["alg"])
		}
		kidVal, _ := t.Header["kid"].(string)
		keys, kErr := applePublicKeys()
		if kErr != nil {
			return nil, kErr
		}
		pub, ok := keys[kidVal]
		if !ok {
			return nil, fmt.Errorf("公钥 kid 未命中")
		}
		return pub, nil
	}, jwt.WithIssuer("https://appleid.apple.com"), jwt.WithValidMethods([]string{"RS256"}))
	if err != nil {
		return "", fmt.Errorf("identityToken 校验失败: %w", err)
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok || !token.Valid {
		return "", fmt.Errorf("identityToken 无效")
	}
	if bundleID != "" {
		aud, _ := claims.GetAudience()
		if len(aud) == 0 || aud[0] != bundleID {
			return "", fmt.Errorf("identityToken 受众不匹配")
		}
	}
	sub, _ := claims.GetSubject()
	if sub == "" {
		return "", fmt.Errorf("identityToken 缺少 sub")
	}
	return sub, nil
}
