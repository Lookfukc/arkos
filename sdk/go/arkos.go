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
	"net"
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
	// ResponseHeaderTimeout 是等服务器开始应答的时间，只管不带请求体的请求（读取、查询、删除、列出），
	// 默认 60 秒。上传时服务器要读完请求体才应答，下载时读多久取决于数据多大，都不受它限制；
	// 要限制一次上传或下载的总时间，给各方法的 ctx 设上截止时间。
	ResponseHeaderTimeout time.Duration
	// MaxRetries 是遇到「暂时不可用」（HTTP 503）或连接断了时自动重试的次数：0 表示默认的 3 次，-1 表示不重试。
	MaxRetries int
	// RetryDelay 是第一次重试之前等待的时间，之后每重试一次加倍，默认 200 毫秒。
	RetryDelay time.Duration
	// AdminTimeout 是一次管理口请求（建桶、签发密钥等）的总时间上限，默认 15 秒。
	AdminTimeout time.Duration
}

// 默认的网络设置：连接 5 秒内要建起来，不带请求体的请求 60 秒内要等到应答。
const (
	defaultDialTimeout   = 5 * time.Second
	defaultHeaderTimeout = 60 * time.Second
	defaultMaxRetries    = 3
	defaultRetryDelay    = 200 * time.Millisecond
	defaultAdminTimeout  = 15 * time.Second
	maxRetryAfter        = 3 * time.Second
)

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
	headerTimeout      time.Duration
	maxRetries         int
	retryDelay         time.Duration
	adminTimeout       time.Duration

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
		hc = &http.Client{Transport: defaultTransport()}
	}
	headerTimeout := opt.ResponseHeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = defaultHeaderTimeout
	}
	maxRetries := opt.MaxRetries
	if maxRetries == 0 {
		maxRetries = defaultMaxRetries
	} else if maxRetries < 0 {
		maxRetries = 0
	}
	retryDelay := opt.RetryDelay
	if retryDelay <= 0 {
		retryDelay = defaultRetryDelay
	}
	adminTimeout := opt.AdminTimeout
	if adminTimeout <= 0 {
		adminTimeout = defaultAdminTimeout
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
		headerTimeout:      headerTimeout,
		maxRetries:         maxRetries,
		retryDelay:         retryDelay,
		adminTimeout:       adminTimeout,
	}, nil
}

// defaultTransport 给出默认的网络设置：建连接、TLS 握手各限 5 秒，连接空闲 60 秒后关闭。
// 不设整个请求的总时限：上传和下载的数据可以很大，要限总时间由调用方通过 ctx 来限。
func defaultTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: defaultDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   defaultDialTimeout,
		ExpectContinueTimeout: time.Second,
	}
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

// do 发一次数据口请求，必要时重试。返回的响应由调用方关闭。
func (c *Client) do(ctx context.Context, method, rawPath string, query url.Values, headers http.Header, body io.Reader, payloadHash string) (*http.Response, error) {
	if c.endpoint == nil {
		return nil, errors.New("arkos: 没有数据口地址，创建客户端时要给 endpoint")
	}
	if payloadHash == "" {
		payloadHash = sha256Hex(nil)
	}
	// 记下请求体的起点：重试时从这儿把请求体重新发一遍。
	start := int64(0)
	if s, ok := body.(io.Seeker); ok {
		start, _ = s.Seek(0, io.SeekCurrent)
	}
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if s, ok := body.(io.Seeker); ok {
				if _, err := s.Seek(start, io.SeekStart); err != nil {
					return nil, err
				}
			}
		}
		resp, err := c.send(ctx, method, rawPath, query, headers, body, payloadHash)
		wait, again := c.retryAfter(ctx, method, body, resp, err, attempt)
		if !again {
			return resp, err
		}
		if resp != nil {
			discard(resp)
		}
		if err := pause(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// send 发一次请求：每次都重新签名（签名里有当前时间）。不带请求体的请求等待应答的时间有上限。
func (c *Client) send(ctx context.Context, method, rawPath string, query url.Values, headers http.Header, body io.Reader, payloadHash string) (*http.Response, error) {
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
	return c.awaitHeaders(req, body == nil)
}

// awaitHeaders 发出请求。timed 为 true 时，服务器超过 c.headerTimeout 还没有开始应答就放弃；
// 应答的头一到，这个时限就不再起作用，之后读响应体要多久都不受限。
// 上传和下载的响应体不能靠取消 ctx 来计时限：应答已经开始之后再取消，读到的数据会被截断。
func (c *Client) awaitHeaders(req *http.Request, timed bool) (*http.Response, error) {
	if !timed || c.headerTimeout <= 0 {
		return c.http.Do(req)
	}
	parent := req.Context()
	wait, cancel := context.WithCancel(parent)
	req = req.WithContext(wait)
	timer := time.AfterFunc(c.headerTimeout, cancel)
	resp, err := c.http.Do(req)
	if !timer.Stop() {
		// 时限到了：即使应答正好赶到，它的响应体也会被切断，按超时算。
		if resp != nil {
			resp.Body.Close()
		}
		if parent.Err() != nil {
			return nil, parent.Err()
		}
		return nil, fmt.Errorf("arkos: %s %s: %s 内没有等到服务器的应答", req.Method, req.URL.Path, c.headerTimeout)
	}
	if err != nil {
		cancel()
		return nil, err
	}
	// 响应体关掉的时候再释放等待用的 ctx：它不取消，响应体才能一直读到完。
	resp.Body = &releaseOnClose{ReadCloser: resp.Body, release: cancel}
	return resp, nil
}

type releaseOnClose struct {
	io.ReadCloser
	release context.CancelFunc
	once    sync.Once
}

func (b *releaseOnClose) Close() error {
	b.once.Do(b.release)
	return b.ReadCloser.Close()
}

// retryAfter 决定这一次没成功之后要不要再试、等多久再试。
// 服务器回「暂时不可用」（503）说明这次请求没有被执行，原样再发一遍是安全的；
// 连接没建立起来、或者应答没读完就断了，只有不带请求体的读取才敢再发（带请求体的那一次可能已经被执行了）。
// 带请求体的请求只有能倒带（实现了 io.Seeker）的才重试。
func (c *Client) retryAfter(ctx context.Context, method string, body io.Reader, resp *http.Response, err error, attempt int) (time.Duration, bool) {
	if attempt >= c.maxRetries || ctx.Err() != nil {
		return 0, false
	}
	wait := c.retryDelay * time.Duration(1<<uint(attempt))
	switch {
	case err != nil:
		if body != nil || (method != http.MethodGet && method != http.MethodHead) || !isConnTrouble(err) {
			return 0, false
		}
	case resp.StatusCode == http.StatusServiceUnavailable:
		if !rewindable(body) {
			return 0, false
		}
		// 服务器说了等多久就等多久，最多 3 秒。
		if n, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && n > 0 {
			wait = min(time.Duration(n)*time.Second, maxRetryAfter)
		}
	default:
		return 0, false
	}
	return wait, true
}

// rewindable 报告这个请求体能不能从头再发一遍（没有请求体，或者能倒带）。
func rewindable(body io.Reader) bool {
	if body == nil {
		return true
	}
	_, ok := body.(io.Seeker)
	return ok
}

// isConnTrouble 报告这个错误是不是连不上、连接被断开这类马上就失败的事。
// 超时不算：服务端只是慢，再发一次只会更慢，所以超时不重试。
func isConnTrouble(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return !ne.Timeout()
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// discard 把一次还要重试的响应读完关掉，连接可以留给下一次用。
func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

// pause 等待 d，ctx 先结束就返回它的错误。
func pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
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
