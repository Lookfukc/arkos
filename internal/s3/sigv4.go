package s3

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SigV4 用到的常量。
const (
	algorithm       = "AWS4-HMAC-SHA256"
	emptySHA256     = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	unsignedPayload = "UNSIGNED-PAYLOAD"
	amzTimeFormat   = "20060102T150405Z" // x-amz-date 的格式
	amzDateFormat   = "20060102"         // Credential 里的日期

	maxSkew       = 15 * time.Minute   // 带签名头的请求，时间与本机允许的偏差
	maxPresignTTL = 7 * 24 * time.Hour // 预签名 URL 的最长有效期
	maxHashBody   = 64 << 20           // 没给 x-amz-content-sha256 时，最多读这么多请求体来现算哈希
)

var errNeedBody = errors.New("s3: 需要先读请求体才能验签")

// uriEncode 按 SigV4 的要求编码：只原样保留 A-Z a-z 0-9 - _ . ~，其余一律编成大写的 %XX。
// encodeSlash 为真时连 / 也编码（查询串），为假时保留 /（S3 的规范 URI）。
func uriEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			const hexDigits = "0123456789ABCDEF"
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
		}
	}
	return b.String()
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

// credential 是 Credential 字段里 scope 的四个部分。日期、区域、服务都取自请求本身，
// 不拿服务端自己的区域去比——客户端按哪个区域签的，就按哪个区域验。
type credential struct {
	accessKey, date, region, service string
}

func (c credential) scope() string {
	return c.date + "/" + c.region + "/" + c.service + "/aws4_request"
}

// deriveKey 是 SigV4 的派生密钥链。
func deriveKey(secret string, c credential) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), []byte(c.date))
	k = hmacSHA256(k, []byte(c.region))
	k = hmacSHA256(k, []byte(c.service))
	return hmacSHA256(k, []byte("aws4_request"))
}

// parseCredential 解析 "AK/20130524/us-east-1/s3/aws4_request"。出错时返回给客户端看的原因。
func parseCredential(raw string) (credential, string) {
	parts := strings.Split(raw, "/")
	if len(parts) != 5 {
		return credential{}, "Credential should be scoped with a valid terminator: 'aws4_request'"
	}
	if parts[0] == "" {
		return credential{}, "Access key ID should be non-empty."
	}
	if len(parts[1]) != 8 {
		return credential{}, "Credential should be scoped to a valid date (i.e. a date within the past 15 minutes)."
	}
	if _, err := time.Parse(amzDateFormat, parts[1]); err != nil {
		return credential{}, "Credential should be scoped to a valid date (i.e. a date within the past 15 minutes)."
	}
	if parts[2] == "" {
		return credential{}, "Credential should be scoped to a valid region."
	}
	if parts[3] == "" {
		return credential{}, "Credential should be scoped to a valid service."
	}
	if parts[4] != "aws4_request" {
		return credential{}, "Credential should be scoped with a valid terminator: 'aws4_request'"
	}
	return credential{accessKey: parts[0], date: parts[1], region: parts[2], service: parts[3]}, ""
}

// signature 是从请求里取出来的签名材料。
type signature struct {
	cred       credential
	amzDate    time.Time
	signedHdrs []string // 已转小写、去重、排好序
	sig        string
	presigned  bool
	expires    time.Duration
}

// extractSignature 取出请求的签名材料：优先看 Authorization 头，其次是预签名的查询参数。
// 两者都没有返回 (nil, nil)，即匿名请求。
func extractSignature(r *http.Request, q url.Values) (*signature, error) {
	if v := r.Header.Get("Authorization"); v != "" {
		return parseAuthorizationHeader(v, r.Header)
	}
	if q.Has("X-Amz-Algorithm") || q.Has("X-Amz-Signature") || q.Has("X-Amz-Credential") {
		return parsePresigned(q)
	}
	return nil, nil
}

func parseAuthorizationHeader(v string, hdr http.Header) (*signature, error) {
	rest, ok := strings.CutPrefix(v, algorithm)
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t' && rest[0] != ',') {
		return nil, errUnsupportedAuth
	}
	var credRaw, signed, sig string
	for _, part := range strings.Split(rest, ",") {
		k, val, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "Credential":
			credRaw = val
		case "SignedHeaders":
			signed = val
		case "Signature":
			sig = val
		}
	}
	if credRaw == "" || signed == "" || sig == "" {
		return nil, errAuthHeaderMalformed
	}
	cred, reason := parseCredential(credRaw)
	if reason != "" {
		return nil, malformedAuth(reason)
	}
	var amz time.Time
	var err error
	if d := hdr.Get("x-amz-date"); d != "" {
		amz, err = time.Parse(amzTimeFormat, d)
		if err != nil {
			return nil, malformedAuth("invalid x-amz-date.")
		}
	} else if d := hdr.Get("Date"); d != "" {
		amz, err = http.ParseTime(d)
		if err != nil {
			return nil, newErr(http.StatusForbidden, "AccessDenied", "Invalid date format")
		}
	} else {
		return nil, malformedAuth("AWS authentication requires a valid Date or x-amz-date header")
	}
	return &signature{cred: cred, amzDate: amz.UTC(), signedHdrs: parseSignedHeaders(signed), sig: sig}, nil
}

// parseSignedHeaders 把 SignedHeaders 拆成小写、去重、排好序的列表（规范请求要求按名字排序）。
func parseSignedHeaders(s string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, n := range strings.Split(s, ";") {
		n = strings.ToLower(strings.TrimSpace(n))
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func parsePresigned(q url.Values) (*signature, error) {
	if q.Get("X-Amz-Algorithm") != algorithm {
		return nil, errUnsupportedAuth
	}
	rawCred, rawDate, rawExp, signed, sig := q.Get("X-Amz-Credential"), q.Get("X-Amz-Date"), q.Get("X-Amz-Expires"), q.Get("X-Amz-SignedHeaders"), q.Get("X-Amz-Signature")
	if rawCred == "" || rawDate == "" || rawExp == "" || signed == "" || sig == "" {
		return nil, errAuthQueryMalformed
	}
	cred, reason := parseCredential(rawCred)
	if reason != "" {
		return nil, &Error{Status: http.StatusBadRequest, Code: "AuthorizationQueryParametersError", Message: "Error parsing the X-Amz-Credential parameter; " + reason}
	}
	amz, err := time.Parse(amzTimeFormat, rawDate)
	if err != nil {
		return nil, errAuthQueryMalformed
	}
	secs, err := strconv.ParseInt(rawExp, 10, 64)
	if err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Code: "AuthorizationQueryParametersError", Message: "X-Amz-Expires must be a number between 1 and 604800 seconds"}
	}
	return &signature{
		cred: cred, amzDate: amz.UTC(), signedHdrs: parseSignedHeaders(signed), sig: sig,
		presigned: true, expires: time.Duration(secs) * time.Second,
	}, nil
}

// checkTime 核对签名里的时间： Credential 里的日期必须等于签名时间；带头的签名只在 15 分钟内有效，
// 预签名按 X-Amz-Expires 算。
func (s *signature) checkTime(now time.Time) error {
	if s.cred.date != s.amzDate.Format(amzDateFormat) {
		return malformedAuth("the request date does not match the credential's date.")
	}
	now = now.UTC()
	if s.presigned {
		if s.expires < time.Second || s.expires > maxPresignTTL {
			return &Error{Status: http.StatusBadRequest, Code: "AuthorizationQueryParametersError", Message: "X-Amz-Expires must be for a duration between 1 second and 604800 seconds"}
		}
		if now.After(s.amzDate.Add(s.expires)) {
			return errExpired
		}
		if s.amzDate.Sub(now) > maxSkew {
			return newErr(http.StatusForbidden, "AccessDenied", "Request is not valid yet")
		}
		return nil
	}
	if d := now.Sub(s.amzDate); d > maxSkew || d < -maxSkew {
		return errTimeTooSkewed
	}
	return nil
}

// unescapeLoose 解一层查询串的转义；解不开就原样返回，交给后面的编码兜住。
func unescapeLoose(s string) string {
	if u, err := url.QueryUnescape(s); err == nil {
		return u
	}
	return s
}

// canonicalQuery 生成规范查询串：每对键值解一层转义再严格编码，按键、值排序。
// presigned 为真时去掉 X-Amz-Signature（它是对其余查询串的签名）。
func canonicalQuery(raw string, presigned bool) string {
	if raw == "" {
		return ""
	}
	type pair struct{ k, v string }
	var pairs []pair
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		if presigned && unescapeLoose(k) == "X-Amz-Signature" {
			continue
		}
		pairs = append(pairs, pair{uriEncode(unescapeLoose(k), true), uriEncode(unescapeLoose(v), true)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

// collapseSpaces 把头值两头的空白去掉、中间连续空白合成一个空格（SigV4 的要求）。
func collapseSpaces(v string) string {
	return strings.Join(strings.Fields(v), " ")
}

// headerValues 取某个参与签名的头的值。host 和 content-length 在 Go 服务端里可能被提走不在 Header 里，单独兜底。
func headerValues(r *http.Request, name string) []string {
	if name == "host" {
		return []string{collapseSpaces(r.Host)}
	}
	vals := r.Header.Values(textproto.CanonicalMIMEHeaderKey(name))
	if len(vals) == 0 {
		if name == "content-length" && r.ContentLength >= 0 {
			return []string{strconv.FormatInt(r.ContentLength, 10)}
		}
		return []string{""}
	}
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = collapseSpaces(v)
	}
	return out
}

// canonicalRequestHead 按 SigV4 拼规范请求里载荷哈希之前的部分。S3 的规范 URI 用原始转义形式，
// 不再逐段规范化。
func canonicalRequestHead(r *http.Request, uri, query string, signed []string) string {
	var b strings.Builder
	b.WriteString(r.Method)
	b.WriteByte('\n')
	b.WriteString(uri)
	b.WriteByte('\n')
	b.WriteString(query)
	b.WriteByte('\n')
	for _, name := range signed {
		b.WriteString(name)
		b.WriteByte(':')
		for i, v := range headerValues(r, name) {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(v)
		}
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	b.WriteString(strings.Join(signed, ";"))
	b.WriteByte('\n')
	return b.String()
}

func canonicalRequest(r *http.Request, uri, query string, signed []string, payload string) string {
	return canonicalRequestHead(r, uri, query, signed) + payload
}

func stringToSign(amzDate time.Time, scope, canonical string) string {
	return algorithm + "\n" + amzDate.Format(amzTimeFormat) + "\n" + scope + "\n" + sha256Hex(canonical)
}

// signatureFor 用密钥对规范请求算出签名。
func signatureFor(key []byte, amzDate time.Time, scope, canonical string) string {
	return hex.EncodeToString(hmacSHA256(key, []byte(stringToSign(amzDate, scope, canonical))))
}

// verify 逐个用候选的载荷哈希去验签，返回验签通过的那一个。客户端没给 x-amz-content-sha256 时
// 载荷哈希不确定，所以要有多个候选。stringToSign 一并返回，验签失败时回给客户端排查。
func (s *signature) verify(r *http.Request, secret string, payloads []string) (payload string, sts string, ok bool) {
	uri := r.URL.EscapedPath()
	if uri == "" {
		uri = "/"
	}
	head := canonicalRequestHead(r, uri, canonicalQuery(r.URL.RawQuery, s.presigned), s.signedHdrs)
	key := deriveKey(secret, s.cred)
	want := strings.ToLower(s.sig)
	for _, p := range payloads {
		sts = stringToSign(s.amzDate, s.cred.scope(), head+p)
		got := hex.EncodeToString(hmacSHA256(key, []byte(sts)))
		if hmac.Equal([]byte(got), []byte(want)) {
			return p, sts, true
		}
	}
	return "", sts, false
}

// payloadCandidates 列出这个请求可能的载荷哈希。给了 x-amz-content-sha256 就只有它；
// 没给时：请求体很小就读进内存现算（返回的 io.Reader 是可重读的新请求体），
// 否则只按 UNSIGNED-PAYLOAD 和空哈希去试。
func payloadCandidates(r *http.Request) ([]string, io.ReadCloser, error) {
	if h := r.Header.Get("x-amz-content-sha256"); h != "" {
		return []string{h}, r.Body, nil
	}
	if r.ContentLength < 0 || r.ContentLength > maxHashBody {
		return []string{unsignedPayload, emptySHA256}, r.Body, nil
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, r.Body, err
	}
	_ = r.Body.Close()
	fresh := io.NopCloser(bytes.NewReader(data))
	r.Body = fresh
	sum := sha256.Sum256(data)
	return []string{hex.EncodeToString(sum[:]), unsignedPayload, emptySHA256}, fresh, nil
}

// Sign 给请求加上 SigV4 的 Authorization 头（S3 的规则：路径保留原转义、不做规范化）。
// payload 是 x-amz-content-sha256 的取值，now 是签名时间。供测试与命令行工具使用。
func Sign(r *http.Request, accessKey, secret, region, payload string, now time.Time) {
	now = now.UTC()
	amz := now.Format(amzTimeFormat)
	cred := credential{accessKey: accessKey, date: now.Format(amzDateFormat), region: region, service: "s3"}
	r.Header.Set("x-amz-date", amz)
	r.Header.Set("x-amz-content-sha256", payload)
	signed := make([]string, 0, len(r.Header)+1)
	for name := range r.Header {
		lower := strings.ToLower(name)
		if !ignoredSigningHeaders[lower] {
			signed = append(signed, lower)
		}
	}
	signed = append(signed, "host")
	sort.Strings(signed)
	uri := r.URL.EscapedPath()
	if uri == "" {
		uri = "/"
	}
	canonical := canonicalRequest(r, uri, canonicalQuery(r.URL.RawQuery, false), signed, payload)
	sig := signatureFor(deriveKey(secret, cred), now, cred.scope(), canonical)
	r.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		algorithm, accessKey, cred.scope(), strings.Join(signed, ";"), sig))
}

// ignoredSigningHeaders 是 Sign 不签的头：Go 的客户端会自己处理或丢掉它们，签了必然对不上。
var ignoredSigningHeaders = map[string]bool{
	"authorization":       true,
	"content-length":      true,
	"transfer-encoding":   true,
	"expect":              true,
	"connection":          true,
	"keep-alive":          true,
	"upgrade":             true,
	"te":                  true,
	"trailer":             true,
	"proxy-connection":    true,
	"proxy-authorization": true,
}

// Presign 生成预签名 URL。method 与 rawURL（可带查询串）决定签名内容，expires 是有效期。
func Presign(method, rawURL, accessKey, secret, region string, expires time.Duration, now time.Time) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if u.Host == "" {
		return "", errors.New("URL 缺少主机名")
	}
	if expires < time.Second || expires > maxPresignTTL {
		return "", errors.New("有效期必须在 1 秒到 7 天之间")
	}
	now = now.UTC()
	q := u.Query()
	q.Set("X-Amz-Algorithm", algorithm)
	q.Set("X-Amz-Credential", accessKey+"/"+now.Format(amzDateFormat)+"/"+region+"/s3/aws4_request")
	q.Set("X-Amz-Date", now.Format(amzTimeFormat))
	q.Set("X-Amz-Expires", strconv.FormatInt(int64(expires/time.Second), 10))
	q.Set("X-Amz-SignedHeaders", "host")
	uri := u.EscapedPath()
	if uri == "" {
		uri = "/"
	}
	// 先按 Encode 的结果算规范查询串，再追加签名：服务端看到的查询串与这里算的必须一字不差。
	withoutSig := q.Encode()
	cred := credential{accessKey: accessKey, date: now.Format(amzDateFormat), region: region, service: "s3"}
	canonical := method + "\n" + uri + "\n" + canonicalQuery(withoutSig, true) + "\nhost:" + u.Host + "\n\nhost\n" + unsignedPayload
	q.Set("X-Amz-Signature", signatureFor(deriveKey(secret, cred), now, cred.scope(), canonical))
	u.RawQuery = q.Encode()
	return u.String(), nil
}
