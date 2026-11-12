package utils

import (
	"crypto/sha1"
	"fmt"
	"sort"
	"strings"
	"time"
)

var (
	appID     = "wx14ae4c4ddb4b0423"
	appSecret = "068933c2bb64cf910033311a620552f3"
	token     string
	tokenTime time.Time
)

// CheckSignature 校验微信签名是否正确
func CheckSignature(token, signature, timestamp, nonce string) bool {
	// 1. 将 token、timestamp、nonce 三个参数按字典序排序
	arr := []string{token, timestamp, nonce}
	sort.Strings(arr)

	// 2. 将三个参数字符串拼接成一个字符串
	str := strings.Join(arr, "")

	// 3. 进行 SHA1 加密
	h := sha1.New()
	h.Write([]byte(str))
	sum := fmt.Sprintf("%x", h.Sum(nil))

	// 4. 校验签名
	return sum == signature
}
