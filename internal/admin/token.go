package admin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/store"
)

// 访问令牌是 HS256 的 JWT，载荷 { sid 会话, uid 账号, tv 密码版本, exp 过期时刻 }。
// 它本身只证明「登录过」；每个请求还要回库核对会话还在、账号没停用、密码版本没变，
// 所以登出、停用账号、改密码、踢下线都是立即生效，不用等令牌过期。
type claims struct {
	SID string `json:"sid"`
	UID int64  `json:"uid"`
	TV  int    `json:"tv"`
	EXP int64  `json:"exp"`
	IAT int64  `json:"iat"`
	// JTI 是这一次签发独有的随机标识：同一秒内签出的两个令牌也不会长得一模一样。
	JTI string `json:"jti"`
}

var (
	b64         = base64.RawURLEncoding
	errBadToken = errors.New("令牌无效")
)

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func (s *Server) signAccessToken(a store.Admin, sid string, now time.Time) (string, error) {
	pl, err := json.Marshal(claims{SID: sid, UID: a.ID, TV: a.TokenVersion, EXP: now.Add(s.cfg.AccessTTL).Unix(), IAT: now.Unix(), JTI: randomHex(8)})
	if err != nil {
		return "", err
	}
	in := b64.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + b64.EncodeToString(pl)
	return in + "." + b64.EncodeToString(hmacSHA256(s.secret, []byte(in))), nil
}

func (s *Server) parseAccessToken(token string, now time.Time) (claims, error) {
	var cl claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return cl, errBadToken
	}
	var head struct {
		Alg string `json:"alg"`
	}
	if h, err := b64.DecodeString(parts[0]); err != nil || json.Unmarshal(h, &head) != nil || head.Alg != "HS256" {
		return cl, errBadToken
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil || !hmac.Equal(hmacSHA256(s.secret, []byte(parts[0]+"."+parts[1])), sig) {
		return cl, errBadToken
	}
	pl, err := b64.DecodeString(parts[1])
	if err != nil || json.Unmarshal(pl, &cl) != nil {
		return cl, errBadToken
	}
	if cl.SID == "" || cl.UID <= 0 || cl.EXP <= now.Unix() {
		return cl, errBadToken
	}
	return cl, nil
}

// 刷新令牌是「会话 id.随机串」。随机串的 SHA-256 存在会话里，每次刷新都换一个新的；
// 用过的刷新令牌再来一次就对不上了，说明它泄漏后被人重放，这时整个会话作废，双方都得重新登录。
func newRefreshToken() (sid, secret string) {
	return randomHex(16), randomHex(32)
}

func splitRefreshToken(t string) (sid, secret string, err error) {
	sid, secret, ok := strings.Cut(t, ".")
	if !ok || len(sid) != 32 || len(secret) != 64 {
		return "", "", errBadToken
	}
	return sid, secret, nil
}

func tokenHash(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

const (
	keyAlphabet    = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	secretAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	// 去掉 0/O/1/l/I 这些容易看错的字符，随机初始密码用它生成。
	passwordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz23456789"
)

func randomString(n int, alphabet string) string {
	b := make([]byte, n)
	max := big.NewInt(int64(len(alphabet)))
	for i := range b {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic("crypto/rand 不可用: " + err.Error())
		}
		b[i] = alphabet[v.Int64()]
	}
	return string(b)
}
