// Package arkos 是 arkos 对象存储的官方 Go SDK，仅依赖 Go 标准库，零第三方依赖。
// 支持对象上传（大文件自动分片上传）、下载、删除、列举、存储桶管理以及临时预签名链接。
package arkos

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultRegion 默认签名区域，与 arkos 服务端默认配置一致。
	DefaultRegion = "us-east-1"
	// DefaultPartSize 默认分片大小（8 MB）。
	DefaultPartSize int64 = 8 * 1024 * 1024
	// DefaultMultipartThreshold 超过此体积的文件自动切换为分片上传（16 MB）。
	DefaultMultipartThreshold int64 = 16 * 1024 * 1024
)

// Options 是创建 Client 时的可选配置。
// 如需通过代码建桶并签发密钥，填写 AdminEndpoint / AdminUser / AdminPassword 即可直接调用 CreateKey / CreateBucketWithKey。
type Options struct {
	Region             string
	HTTPClient         *http.Client
	PartSize           int64
	MultipartThreshold int64
	AdminEndpoint      string
	AdminUser          string
	AdminPassword      string
}

// Client 是 arkos 对象存储客户端。并发安全，可全局复用。
type Client struct {
	endpoint           *url.URL
	accessKey          string
	secretKey          string
	region             string
	http               *http.Client
	partSize           int64
	multipartThreshold int64
	adminEndpoint      string
	adminUser          string
	adminPassword      string

	// 管理口的登录状态。adminMu 保护这两个字段，并保证同一时刻只有一个协程在登录或换令牌。
	adminMu      sync.Mutex
	adminToken   string
	adminRefresh string
}

// ObjectInfo 是对象的元信息。
type ObjectInfo struct {
	Key          string
	Size         int64
	ETag         string
	ContentType  string
	LastModified time.Time
}

// PutOptions 是上传对象时的可选参数。
type PutOptions struct {
	ContentType string
	PartSize    int64
	OnProgress  func(uploaded, total int64)
}

// CompletedPart 表示已上传完成的单个分片。
type CompletedPart struct {
	PartNumber int
	ETag       string
}

// New 创建一个 arkos 客户端。endpoint 示例："http://127.0.0.1:9000"（仅调用管理接口时可留空）。
func New(endpoint, accessKey, secretKey string, opts ...Options) (*Client, error) {
	var u *url.URL
	if endpoint != "" {
		if !strings.Contains(endpoint, "://") {
			endpoint = "http://" + endpoint
		}
		var err error
		u, err = url.Parse(strings.TrimRight(endpoint, "/"))
		if err != nil {
			return nil, fmt.Errorf("arkos: invalid endpoint: %w", err)
		}
	}
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}
	region := opt.Region
	if region == "" {
		region = DefaultRegion
	}
	hc := opt.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 0}
	}
	partSize := opt.PartSize
	if partSize <= 0 {
		partSize = DefaultPartSize
	}
	threshold := opt.MultipartThreshold
	if threshold <= 0 {
		threshold = DefaultMultipartThreshold
	}
	adminEP := strings.TrimRight(opt.AdminEndpoint, "/")
	if adminEP != "" && !strings.Contains(adminEP, "://") {
		adminEP = "http://" + adminEP
	}
	return &Client{
		endpoint:           u,
		accessKey:          accessKey,
		secretKey:          secretKey,
		region:             region,
		http:               hc,
		partSize:           partSize,
		multipartThreshold: threshold,
		adminEndpoint:      adminEP,
		adminUser:          opt.AdminUser,
		adminPassword:      opt.AdminPassword,
	}, nil
}

// CreateBucket 创建存储桶。
func (c *Client) CreateBucket(ctx context.Context, bucket string) error {
	resp, err := c.do(ctx, http.MethodPut, "/"+encodePath(bucket), nil, nil, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return checkResp(resp)
}

// DeleteBucket 删除空存储桶。
func (c *Client) DeleteBucket(ctx context.Context, bucket string) error {
	resp, err := c.do(ctx, http.MethodDelete, "/"+encodePath(bucket), nil, nil, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return checkResp(resp)
}

// Put 上传字节数据到指定存储桶与对象路径。
func (c *Client) Put(ctx context.Context, bucket, key string, data []byte, opts ...PutOptions) (ObjectInfo, error) {
	var opt PutOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	ct := opt.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	if int64(len(data)) >= c.multipartThreshold {
		return c.putMultipart(ctx, bucket, key, bytes.NewReader(data), int64(len(data)), opt)
	}
	sum := sha256Hex(data)
	headers := http.Header{"Content-Type": {ct}}
	resp, err := c.do(ctx, http.MethodPut, objectPath(bucket, key), nil, headers, bytes.NewReader(data), sum)
	if err != nil {
		return ObjectInfo{}, err
	}
	defer resp.Body.Close()
	if err := checkResp(resp); err != nil {
		return ObjectInfo{}, err
	}
	if opt.OnProgress != nil {
		opt.OnProgress(int64(len(data)), int64(len(data)))
	}
	return ObjectInfo{
		Key:         key,
		Size:        int64(len(data)),
		ETag:        strings.Trim(resp.Header.Get("ETag"), `"`),
		ContentType: ct,
	}, nil
}

// PutFile 上传本地文件。体积达到阈值时自动走分片上传（Multipart Upload）。
func (c *Client) PutFile(ctx context.Context, bucket, key, filePath string, opts ...PutOptions) (ObjectInfo, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return ObjectInfo{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ObjectInfo{}, err
	}
	var opt PutOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if fi.Size() >= c.multipartThreshold {
		return c.putMultipart(ctx, bucket, key, f, fi.Size(), opt)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return ObjectInfo{}, err
	}
	return c.Put(ctx, bucket, key, data, opt)
}

// Get 下载对象，调用方负责关闭返回的 io.ReadCloser。
func (c *Client) Get(ctx context.Context, bucket, key string) (io.ReadCloser, ObjectInfo, error) {
	resp, err := c.do(ctx, http.MethodGet, objectPath(bucket, key), nil, nil, nil, "")
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	if err := checkResp(resp); err != nil {
		resp.Body.Close()
		return nil, ObjectInfo{}, err
	}
	info := parseObjectHeaders(key, resp.Header, resp.ContentLength)
	return resp.Body, info, nil
}

// Head 获取对象元信息（不下载正文）。
func (c *Client) Head(ctx context.Context, bucket, key string) (ObjectInfo, error) {
	resp, err := c.do(ctx, http.MethodHead, objectPath(bucket, key), nil, nil, nil, "")
	if err != nil {
		return ObjectInfo{}, err
	}
	defer resp.Body.Close()
	if err := checkResp(resp); err != nil {
		return ObjectInfo{}, err
	}
	return parseObjectHeaders(key, resp.Header, resp.ContentLength), nil
}

// Delete 删除对象。
func (c *Client) Delete(ctx context.Context, bucket, key string) error {
	resp, err := c.do(ctx, http.MethodDelete, objectPath(bucket, key), nil, nil, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return checkResp(resp)
}

// DeleteObjects 批量删除对象（S3 的批量删除接口，一次请求最多 1000 个，多了内部自动分批）。
// 对象本来就不存在也算成功。
func (c *Client) DeleteObjects(ctx context.Context, bucket string, keys []string) error {
	type xmlObject struct {
		Key string `xml:"Key"`
	}
	for start := 0; start < len(keys); start += 1000 {
		payload := struct {
			XMLName xml.Name    `xml:"Delete"`
			Quiet   bool        `xml:"Quiet"`
			Objects []xmlObject `xml:"Object"`
		}{Quiet: true}
		for _, k := range keys[start:min(start+1000, len(keys))] {
			payload.Objects = append(payload.Objects, xmlObject{Key: k})
		}
		body, err := xml.Marshal(payload)
		if err != nil {
			return err
		}
		q := url.Values{"delete": {""}}
		// S3 规定批量删除必须带 Content-MD5，服务端照这个核对请求体。
		sum := md5.Sum(body)
		headers := http.Header{
			"Content-Type": {"application/xml"},
			"Content-MD5":  {base64.StdEncoding.EncodeToString(sum[:])},
		}
		resp, err := c.do(ctx, http.MethodPost, "/"+encodePath(bucket), q, headers, bytes.NewReader(body), sha256Hex(body))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := checkResp(resp); err != nil {
			return err
		}
	}
	return nil
}

// List 列出存储桶下指定前缀的全部对象，页数多了内部自动翻页。
func (c *Client) List(ctx context.Context, bucket, prefix string) ([]ObjectInfo, error) {
	var res []ObjectInfo
	var token string
	for {
		page, next, err := c.ListPage(ctx, bucket, prefix, token, 0)
		if err != nil {
			return nil, err
		}
		res = append(res, page...)
		if next == "" {
			return res, nil
		}
		token = next
	}
}

// ListPage 列出一页对象。maxKeys 为 0 时用服务端默认的页大小。
// 第二个返回值是下一页的起始标记，为空表示已经列完。
func (c *Client) ListPage(ctx context.Context, bucket, prefix, token string, maxKeys int) ([]ObjectInfo, string, error) {
	q := url.Values{"list-type": {"2"}}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if token != "" {
		q.Set("continuation-token", token)
	}
	if maxKeys > 0 {
		q.Set("max-keys", strconv.Itoa(maxKeys))
	}
	resp, err := c.do(ctx, http.MethodGet, "/"+encodePath(bucket), q, nil, nil, "")
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if err := checkResp(resp); err != nil {
		return nil, "", err
	}
	var out struct {
		IsTruncated           bool   `xml:"IsTruncated"`
		NextContinuationToken string `xml:"NextContinuationToken"`
		Contents              []struct {
			Key          string `xml:"Key"`
			Size         int64  `xml:"Size"`
			ETag         string `xml:"ETag"`
			LastModified string `xml:"LastModified"`
		} `xml:"Contents"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, "", err
	}
	res := make([]ObjectInfo, 0, len(out.Contents))
	for _, item := range out.Contents {
		t, _ := time.Parse(time.RFC3339, item.LastModified)
		res = append(res, ObjectInfo{
			Key:          item.Key,
			Size:         item.Size,
			ETag:         strings.Trim(item.ETag, `"`),
			LastModified: t,
		})
	}
	if !out.IsTruncated || out.NextContinuationToken == "" {
		return res, "", nil
	}
	return res, out.NextContinuationToken, nil
}

// ---- 分片上传底层接口 ----

// InitMultipart 初始化分片上传任务，返回 uploadID。
func (c *Client) InitMultipart(ctx context.Context, bucket, key, contentType string) (string, error) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	q := url.Values{"uploads": {""}}
	headers := http.Header{"Content-Type": {contentType}}
	resp, err := c.do(ctx, http.MethodPost, objectPath(bucket, key), q, headers, nil, "")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if err := checkResp(resp); err != nil {
		return "", err
	}
	var out struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.UploadID == "" {
		return "", errors.New("arkos: empty uploadId")
	}
	return out.UploadID, nil
}

// UploadPart 上传单个分片，返回该分片的 ETag。
func (c *Client) UploadPart(ctx context.Context, bucket, key, uploadID string, partNumber int, data []byte) (CompletedPart, error) {
	q := url.Values{
		"partNumber": {strconv.Itoa(partNumber)},
		"uploadId":   {uploadID},
	}
	sum := sha256Hex(data)
	resp, err := c.do(ctx, http.MethodPut, objectPath(bucket, key), q, nil, bytes.NewReader(data), sum)
	if err != nil {
		return CompletedPart{}, err
	}
	defer resp.Body.Close()
	if err := checkResp(resp); err != nil {
		return CompletedPart{}, err
	}
	return CompletedPart{
		PartNumber: partNumber,
		ETag:       strings.Trim(resp.Header.Get("ETag"), `"`),
	}, nil
}

// CompleteMultipart 合并已上传的分片为完整对象。
func (c *Client) CompleteMultipart(ctx context.Context, bucket, key, uploadID string, parts []CompletedPart) (ObjectInfo, error) {
	type xmlPart struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	payload := struct {
		XMLName xml.Name  `xml:"CompleteMultipartUpload"`
		Parts   []xmlPart `xml:"Part"`
	}{}
	for _, p := range parts {
		payload.Parts = append(payload.Parts, xmlPart{PartNumber: p.PartNumber, ETag: `"` + strings.Trim(p.ETag, `"`) + `"`})
	}
	body, err := xml.Marshal(payload)
	if err != nil {
		return ObjectInfo{}, err
	}
	q := url.Values{"uploadId": {uploadID}}
	headers := http.Header{"Content-Type": {"application/xml"}}
	resp, err := c.do(ctx, http.MethodPost, objectPath(bucket, key), q, headers, bytes.NewReader(body), sha256Hex(body))
	if err != nil {
		return ObjectInfo{}, err
	}
	defer resp.Body.Close()
	if err := checkResp(resp); err != nil {
		return ObjectInfo{}, err
	}
	var out struct {
		ETag string `xml:"ETag"`
	}
	_ = xml.NewDecoder(resp.Body).Decode(&out)
	etag := strings.Trim(out.ETag, `"`)
	// 合并接口的响应里没有大小和类型，补一次 Head 拿准；Head 失败不影响“已合并成功”这个事实。
	info, err := c.Head(ctx, bucket, key)
	if err != nil {
		return ObjectInfo{Key: key, ETag: etag}, nil
	}
	if etag != "" {
		info.ETag = etag
	}
	return info, nil
}

// AbortMultipart 取消分片上传并清理已传分片。
func (c *Client) AbortMultipart(ctx context.Context, bucket, key, uploadID string) error {
	q := url.Values{"uploadId": {uploadID}}
	resp, err := c.do(ctx, http.MethodDelete, objectPath(bucket, key), q, nil, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return checkResp(resp)
}

func (c *Client) putMultipart(ctx context.Context, bucket, key string, r io.Reader, total int64, opt PutOptions) (ObjectInfo, error) {
	partSize := opt.PartSize
	if partSize <= 0 {
		partSize = c.partSize
	}
	uploadID, err := c.InitMultipart(ctx, bucket, key, opt.ContentType)
	if err != nil {
		return ObjectInfo{}, err
	}
	buf := make([]byte, partSize)
	var parts []CompletedPart
	var uploaded int64
	for partNum := 1; ; partNum++ {
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			cp, err := c.UploadPart(ctx, bucket, key, uploadID, partNum, buf[:n])
			if err != nil {
				_ = c.AbortMultipart(context.Background(), bucket, key, uploadID)
				return ObjectInfo{}, err
			}
			parts = append(parts, cp)
			uploaded += int64(n)
			if opt.OnProgress != nil {
				opt.OnProgress(uploaded, total)
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			_ = c.AbortMultipart(context.Background(), bucket, key, uploadID)
			return ObjectInfo{}, rerr
		}
	}
	info, err := c.CompleteMultipart(ctx, bucket, key, uploadID, parts)
	if err != nil {
		_ = c.AbortMultipart(context.Background(), bucket, key, uploadID)
		return ObjectInfo{}, err
	}
	info.Size = uploaded
	info.ContentType = opt.ContentType
	return info, nil
}

// ---- 预签名临时链接 ----

// PresignGet 生成带临时签名的下载/浏览链接。
func (c *Client) PresignGet(bucket, key string, expires time.Duration) string {
	return c.presign(http.MethodGet, bucket, key, expires)
}

// PresignPut 生成带临时签名的上传链接。
func (c *Client) PresignPut(bucket, key string, expires time.Duration) string {
	return c.presign(http.MethodPut, bucket, key, expires)
}

func (c *Client) presign(method, bucket, key string, expires time.Duration) string {
	secs := int64(expires.Seconds())
	if secs <= 0 {
		secs = 3600
	}
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, c.region)
	rawPath := objectPath(bucket, key)

	q := url.Values{
		"X-Amz-Algorithm":     {"AWS4-HMAC-SHA256"},
		"X-Amz-Credential":    {c.accessKey + "/" + scope},
		"X-Amz-Date":          {amzDate},
		"X-Amz-Expires":       {strconv.FormatInt(secs, 10)},
		"X-Amz-SignedHeaders": {"host"},
	}
	canonQuery := canonicalQuery(q)
	canonHeaders := "host:" + c.endpoint.Host + "\n"
	canonReq := strings.Join([]string{
		method, rawPath, canonQuery, canonHeaders, "host", "UNSIGNED-PAYLOAD",
	}, "\n")
	sts := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, scope, sha256Hex([]byte(canonReq)),
	}, "\n")
	sig := hex.EncodeToString(hmacSHA256(signingKey(c.secretKey, dateStamp, c.region), []byte(sts)))
	return fmt.Sprintf("%s%s?%s&X-Amz-Signature=%s", c.endpoint.String(), rawPath, canonQuery, sig)
}

// ---- SigV4 请求签名与底层 HTTP ----

func (c *Client) do(ctx context.Context, method, rawPath string, query url.Values, headers http.Header, body io.Reader, payloadHash string) (*http.Response, error) {
	if c.endpoint == nil {
		return nil, errors.New("arkos: 没有数据口地址，创建客户端时要给 endpoint")
	}
	if payloadHash == "" {
		payloadHash = sha256Hex(nil)
	}
	u := c.endpoint.String() + rawPath
	if len(query) > 0 {
		u += "?" + canonicalQuery(query)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, c.region)

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	canonHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", c.endpoint.Host, payloadHash, amzDate)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonReq := strings.Join([]string{
		method, rawPath, canonicalQuery(query), canonHeaders, signedHeaders, payloadHash,
	}, "\n")
	sts := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, scope, sha256Hex([]byte(canonReq)),
	}, "\n")
	sig := hex.EncodeToString(hmacSHA256(signingKey(c.secretKey, dateStamp, c.region), []byte(sts)))
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKey, scope, signedHeaders, sig,
	))
	return c.http.Do(req)
}

func checkResp(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("arkos: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
}

func parseObjectHeaders(key string, h http.Header, cl int64) ObjectInfo {
	t, _ := http.ParseTime(h.Get("Last-Modified"))
	return ObjectInfo{
		Key:          key,
		Size:         cl,
		ETag:         strings.Trim(h.Get("ETag"), `"`),
		ContentType:  h.Get("Content-Type"),
		LastModified: t,
	}
}

func objectPath(bucket, key string) string {
	clean := strings.TrimLeft(path.Clean("/"+key), "/")
	parts := strings.Split(clean, "/")
	for i, p := range parts {
		parts[i] = awsEncode(p)
	}
	return "/" + awsEncode(bucket) + "/" + strings.Join(parts, "/")
}

func encodePath(s string) string { return awsEncode(s) }

func awsEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, awsEncode(k)+"="+awsEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func signingKey(secret, dateStamp, region string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte("s3"))
	return hmacSHA256(kService, []byte("aws4_request"))
}
