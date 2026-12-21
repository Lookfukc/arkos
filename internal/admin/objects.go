package admin

import (
	"bufio"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
	"gitee.com/xie-fanlei/arkos/internal/s3"
	"gitee.com/xie-fanlei/arkos/internal/store"
)

const (
	defaultListLimit  = 100
	maxListLimit      = 1000
	maxDeleteBatch    = 1000
	downloadTicketTTL = time.Minute
	defaultPresignTTL = time.Hour
	maxPresignTTL     = 7 * 24 * time.Hour
	folderContentType = "application/x-directory"
)

// objectPageVO 是一页文件列表。prefixes 是折出来的「目录」（带结尾的 /），objects 是直接放在这个前缀下的文件。
type objectPageVO struct {
	Objects   []store.Object `json:"objects"`
	Prefixes  []string       `json:"prefixes"`
	Truncated bool           `json:"truncated"`
	NextToken string         `json:"nextToken"`
}

// checkKey 校验对象名；以 / 结尾的「目录」必须还有别的字符。
func checkKey(key string) error {
	if err := store.ValidateObjectKey(key); err != nil {
		return err
	}
	if strings.HasSuffix(key, "/") && strings.Trim(key, "/") == "" {
		return httpx.Invalid("目录名不能为空")
	}
	return nil
}

func (s *Server) listObjects(c *gin.Context) {
	q := c.Request.URL.Query()
	prefix, token := q.Get("prefix"), q.Get("token")
	// 不带 delimiter 参数时按「目录」分组；要平铺的列表就传一个空的 delimiter。
	delimiter := "/"
	if q.Has("delimiter") {
		delimiter = q.Get("delimiter")
	}
	if len(prefix) > store.MaxKeySize {
		httpx.Fail(c, httpx.Invalid("prefix 太长"))
		return
	}
	limit := defaultListLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxListLimit {
			httpx.Fail(c, httpx.Invalidf("limit 须是 1–%d 的整数", maxListLimit))
			return
		}
		limit = n
	}
	if !s.checkBucketAccess(c, bucketName(c), "", "readonly") {
		return
	}
	res, err := s.e.Meta.ListObjects(c.Request.Context(), bucketName(c), prefix, delimiter, "", token, limit)
	if err != nil {
		s.fail(c, err)
		return
	}
	filtered, ok := s.filterList(c, bucketName(c), res)
	if !ok {
		return
	}
	res = filtered
	httpx.OK(c, objectPageVO{
		Objects: nonNil(res.Objects), Prefixes: nonNil(res.Prefixes),
		Truncated: res.Truncated, NextToken: res.NextToken,
	})
}

func (s *Server) deleteObject(c *gin.Context) {
	ctx := c.Request.Context()
	name, key := bucketName(c), c.Query("key")
	if err := checkKey(key); err != nil {
		s.fail(c, err)
		return
	}
	var n int
	var err error
	if !s.checkBucketAccess(c, name, key, permReadWrite) || !s.checkNotRestricted(c, RestrictDelete) {
		return
	}
	if strings.HasSuffix(key, "/") {
		// 以 / 结尾的是「目录」：连里面的东西一起删。
		n, err = s.e.DeletePrefix(ctx, name, key)
	} else {
		err = s.e.DeleteObject(ctx, name, key)
	}
	if err != nil {
		s.fail(c, err)
		return
	}
	// 以 / 结尾的是「目录」，连同里面的对象一起删；详情里记下删了几个，只删一个时不啰嗦。
	var detail any
	if n > 1 {
		detail = gin.H{"deleted": n}
	}
	s.audit(c, actObjectDelete, name+"/"+key, detail)
	httpx.OK(c, gin.H{"deleted": n})
}

type deleteObjectsIn struct {
	Keys      []string `json:"keys"`
	Recursive bool     `json:"recursive"` // 目录连里面的东西一起删；否则只删目录本身这个占位对象
}

func (s *Server) deleteObjects(c *gin.Context) {
	var in deleteObjectsIn
	if !bindJSON(c, &in) {
		return
	}
	if len(in.Keys) == 0 {
		httpx.Fail(c, httpx.Invalid("没有选择要删除的对象"))
		return
	}
	if len(in.Keys) > maxDeleteBatch {
		httpx.Fail(c, httpx.Invalidf("一次最多删除 %d 项", maxDeleteBatch))
		return
	}
	var objects, folders []string
	for _, k := range in.Keys {
		if err := checkKey(k); err != nil {
			s.fail(c, err)
			return
		}
		if strings.HasSuffix(k, "/") {
			folders = append(folders, k)
		} else {
			objects = append(objects, k)
		}
	}
	ctx := c.Request.Context()
	name := bucketName(c)
	if !s.checkNotRestricted(c, RestrictDelete) {
		return
	}
	for _, k := range in.Keys {
		if !s.checkBucketAccess(c, name, k, permReadWrite) {
			return
		}
	}
	deleted := 0
	if len(objects) > 0 {
		n, err := s.e.DeleteObjects(ctx, name, objects)
		deleted += n
		if err != nil {
			s.fail(c, err)
			return
		}
	}
	for _, f := range folders {
		if in.Recursive {
			n, err := s.e.DeletePrefix(ctx, name, f)
			deleted += n
			if err != nil {
				s.fail(c, err)
				return
			}
		} else if err := s.e.DeleteObject(ctx, name, f); err != nil {
			s.fail(c, err)
			return
		}
	}
	s.audit(c, actObjectsDelete, name, gin.H{"count": len(in.Keys), "folders": len(folders), "recursive": in.Recursive})
	httpx.OK(c, gin.H{"deleted": deleted})
}

type folderIn struct {
	Prefix string `json:"prefix"`
}

// createFolder 建一个「目录」：对象存储里没有真正的目录，这里放一个以 / 结尾的 0 字节占位对象。
func (s *Server) createFolder(c *gin.Context) {
	var in folderIn
	if !bindJSON(c, &in) {
		return
	}
	prefix := strings.Trim(in.Prefix, "/")
	if prefix == "" || strings.Contains(prefix, "//") {
		httpx.Fail(c, httpx.Invalid("目录名不能为空，也不能含有连续的 /"))
		return
	}
	key := prefix + "/"
	if err := checkKey(key); err != nil {
		s.fail(c, err)
		return
	}
	name := bucketName(c)
	if !s.checkBucketAccess(c, name, key, permReadWrite) || !s.checkNotRestricted(c, RestrictMkdir) {
		return
	}
	o, err := s.e.PutObject(c.Request.Context(), name, key, strings.NewReader(""), 0, store.Object{ContentType: folderContentType}, nil)
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actFolderCreate, name+"/"+key, nil)
	httpx.OK(c, o)
}

type copyIn struct {
	SourceKey    string `json:"sourceKey"`
	TargetBucket string `json:"targetBucket"` // 不填就是原桶
	TargetKey    string `json:"targetKey"`
}

func (s *Server) copyObject(c *gin.Context) {
	var in copyIn
	if !bindJSON(c, &in) {
		return
	}
	if err := store.ValidateObjectKey(in.SourceKey); err != nil {
		s.fail(c, err)
		return
	}
	if err := store.ValidateObjectKey(in.TargetKey); err != nil {
		s.fail(c, err)
		return
	}
	name := bucketName(c)
	dst := in.TargetBucket
	if dst == "" {
		dst = name
	}
	if !s.checkBucketAccess(c, name, in.SourceKey, permReadOnly) || !s.checkBucketAccess(c, dst, in.TargetKey, permReadWrite) ||
		!s.checkNotRestricted(c, RestrictCopy) {
		return
	}
	o, err := s.e.CopyObject(c.Request.Context(), name, in.SourceKey, dst, in.TargetKey, nil)
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actObjectCopy, name+"/"+in.SourceKey, gin.H{"to": dst + "/" + in.TargetKey})
	httpx.OK(c, o)
}

type presignIn struct {
	Key         string `json:"key"`
	Method      string `json:"method"`      // GET（默认）或 PUT（上传）
	Disposition string `json:"disposition"` // GET 时可选：inline（浏览器直接打开）或 attachment（强制下载）
	ExpiresIn   int    `json:"expiresIn"`
}

// presign 生成一条带签名的分享链接。链接用的是数据口的地址和「公开读」无关，
// 谁拿到链接在有效期内都能访问，所以有效期有上限，并且每次生成都记进操作记录。
func (s *Server) presign(c *gin.Context) {
	var in presignIn
	if !bindJSON(c, &in) {
		return
	}
	if err := store.ValidateObjectKey(in.Key); err != nil {
		s.fail(c, err)
		return
	}
	method := strings.ToUpper(in.Method)
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodPut {
		httpx.Fail(c, httpx.Invalid("method 只支持 GET 或 PUT"))
		return
	}
	disp := strings.ToLower(strings.TrimSpace(in.Disposition))
	if disp != "" && disp != "inline" && disp != "attachment" {
		httpx.Fail(c, httpx.Invalid("disposition 只支持 inline 或 attachment"))
		return
	}
	expires := defaultPresignTTL
	if in.ExpiresIn > 0 {
		if in.ExpiresIn > int(maxPresignTTL.Seconds()) {
			httpx.Fail(c, httpx.Invalid("有效期最长 7 天"))
			return
		}
		expires = time.Duration(in.ExpiresIn) * time.Second
	}
	name := bucketName(c)
	need := permReadOnly
	if method == http.MethodPut {
		need = permReadWrite
	}
	need, op := permReadOnly, RestrictShare
	if method == http.MethodPut {
		need, op = permReadWrite, RestrictUploadLink
	}
	if !s.checkBucketAccess(c, name, in.Key, need) || !s.checkNotRestricted(c, op) {
		return
	}
	raw := strings.TrimRight(s.s3URL(c), "/") + "/" + name + "/" + pathEscape(in.Key)
	if method == http.MethodGet && disp != "" {
		val := disp
		if disp == "attachment" {
			val = mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(in.Key)})
		}
		raw += "?response-content-disposition=" + url.QueryEscape(val)
	}
	now := s.now()
	u, err := s3.Presign(method, raw, consoleAccessKey, s.ConsoleSecret(), s.cfg.Region, expires, now)
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actShareLink, name+"/"+in.Key, gin.H{"method": method, "expiresAt": now.Add(expires).Format(time.RFC3339)})
	httpx.OK(c, gin.H{"url": u, "expiresAt": now.Add(expires).Format(time.RFC3339), "expiresIn": int(expires.Seconds())})
}

// pathEscape 按对象存储的惯例转义路径里的对象名：逐字节转义，只放过 / 和 RFC 3986 的非保留字符。
func pathEscape(key string) string {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		ch := key[i]
		if ch == '/' || ch == '-' || ch == '.' || ch == '_' || ch == '~' ||
			(ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
			b.WriteByte(ch)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", ch)
	}
	return b.String()
}

type ticketIn struct {
	Key string `json:"key"`
}

// downloadTicket 签发一张下载凭证：60 秒内有效，只对这一个对象有效。
func (s *Server) downloadTicket(c *gin.Context) {
	var in ticketIn
	if !bindJSON(c, &in) {
		return
	}
	if err := store.ValidateObjectKey(in.Key); err != nil {
		s.fail(c, err)
		return
	}
	if !s.checkBucketAccess(c, bucketName(c), in.Key, permReadOnly) {
		return
	}
	httpx.OK(c, gin.H{"ticket": s.signTicket(bucketName(c), in.Key), "expiresIn": int(downloadTicketTTL.Seconds())})
}

// signTicket 签一张下载凭证：内容（桶、对象名、过期时刻）加上 HMAC，不落库。
func (s *Server) signTicket(bucket, key string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%s\n%s\n%d", bucket, key, s.now().Add(downloadTicketTTL).Unix())))
	return payload + "." + base64.RawURLEncoding.EncodeToString(hmacSHA256(s.secret, []byte("download:"+payload)))
}

// verifyTicket 验证下载凭证：签名对得上、没过期、就是这一个桶里的这一个对象。
func (s *Server) verifyTicket(ticket, bucket, key string) bool {
	payload, sig, ok := strings.Cut(ticket, ".")
	if !ok {
		return false
	}
	mac := hmacSHA256(s.secret, []byte("download:"+payload))
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || subtle.ConstantTimeCompare(mac, got) != 1 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return false
	}
	parts := strings.Split(string(raw), "\n")
	if len(parts) != 3 || parts[0] != bucket || parts[1] != key {
		return false
	}
	exp, err := strconv.ParseInt(parts[2], 10, 64)
	return err == nil && s.now().Unix() < exp
}

// downloadHeaders 是对象元数据里允许原样回给浏览器的响应头。Content-Disposition 不在其中：
// 那是上传方给的，采纳它等于让上传方决定内容是显示还是下载。
var downloadHeaders = map[string]bool{
	"cache-control": true, "content-encoding": true, "content-language": true, "expires": true,
}

// inlineSafe 报告这种类型能不能直接在页面里显示。HTML、SVG 这类能带脚本的类型一律不算。
func inlineSafe(ct string) string {
	ct, _, _ = mime.ParseMediaType(ct)
	switch {
	case strings.HasPrefix(ct, "image/") && ct != "image/svg+xml":
		return ct
	case strings.HasPrefix(ct, "audio/"), strings.HasPrefix(ct, "video/"), ct == "text/plain", ct == "application/pdf":
		return ct
	}
	return ""
}

// download 把对象回给浏览器。链接里带的是短时效的凭证，所以浏览器可以直接打开它。
func (s *Server) download(c *gin.Context) {
	ctx := c.Request.Context()
	name, key := bucketName(c), c.Query("key")
	if !s.verifyTicket(c.Query("ticket"), name, key) {
		httpx.Fail(c, httpx.Unauthorized("下载凭证无效或已过期，请刷新页面后重试"))
		return
	}
	o, f, err := s.e.GetObject(ctx, name, key)
	if err != nil {
		s.fail(c, err)
		return
	}
	defer f.Close()
	ct := o.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	h := c.Writer.Header()
	h.Set("Content-Type", ct)
	for k, v := range o.Meta {
		if downloadHeaders[strings.ToLower(k)] {
			h.Set(k, v)
		}
	}
	h.Set("ETag", `"`+o.ETag+`"`)
	filename := path.Base(key)
	if filename == "" || filename == "." || filename == "/" {
		filename = name
	}
	// 对象是用户经 S3 接口传上来的，可能夹带网页脚本，而这里的响应出自控制台的域名。
	// 能带脚本的类型一律强制下载；其余类型套上沙箱策略，就算显示出来也执行不了脚本。
	// 存下来的 Content-Disposition 不采纳——它也是上传方给的。
	typ, sandbox := "attachment", true
	if c.Query("disposition") == "inline" {
		if safe := inlineSafe(ct); safe != "" {
			typ = "inline"
			if safe == "application/pdf" {
				// 浏览器的 PDF 阅读器本身是隔离的，套了沙箱策略反而显示不了；
				// 同时允许控制台同源 iframe 嵌入预览（覆盖全局的 X-Frame-Options: DENY）。
				sandbox = false
				h.Set("X-Frame-Options", "SAMEORIGIN")
			}
		}
	}
	if sandbox {
		h.Set("Content-Security-Policy", "sandbox")
	}
	h.Set("Content-Disposition", mime.FormatMediaType(typ, map[string]string{"filename": filename}))
	// 响应头发出去之后读失败，ServeContent 只能掐断连接，自己不记日志。这里把原因记下来。
	defer func() {
		err := f.ReadErr()
		if err == nil {
			return
		}
		if c.Request.Context().Err() != nil {
			s.log.Debug("客户端取消了下载", "bucket", name, "key", key)
			return
		}
		s.log.Warn("下载中途读数据失败，连接已掐断", "bucket", name, "key", key, "err", err)
	}()
	http.ServeContent(c.Writer, c.Request, "", o.LastModified, f)
}

// upload 是控制台的简单上传：multipart 表单，字段 file 是文件内容，可选字段 key 是完整的对象名（不带就用在文件名）。
func (s *Server) upload(c *gin.Context) {
	ctx := c.Request.Context()
	name := bucketName(c)
	fh, err := c.FormFile("file")
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.fail(c, err)
			return
		}
		httpx.Fail(c, httpx.Invalid("没有收到文件（表单字段名应为 file）"))
		return
	}
	key := strings.TrimLeft(c.PostForm("key"), "/")
	if key == "" {
		key = path.Base(strings.ReplaceAll(fh.Filename, "\\", "/"))
	}
	if err := store.ValidateObjectKey(key); err != nil {
		s.fail(c, err)
		return
	}
	if !s.checkBucketAccess(c, name, key, permReadWrite) || !s.checkNotRestricted(c, RestrictUpload) {
		return
	}
	f, err := fh.Open()
	if err != nil {
		s.fail(c, err)
		return
	}
	defer f.Close()
	var r io.Reader = f
	ct := fh.Header.Get("Content-Type")
	if ct == "" || ct == "application/octet-stream" {
		// 浏览器没给出类型时按文件开头的内容判断。看开头必然要先读出来，
		// 所以之后必须从同一个带缓冲的读取器接着读，否则被看过的那一段就丢了。
		br := bufio.NewReader(f)
		r = br
		if head, err := br.Peek(512); err == nil {
			ct = http.DetectContentType(head)
		}
	}
	o, err := s.e.PutObject(ctx, name, key, r, fh.Size, store.Object{ContentType: ct}, nil)
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actObjectUpload, name+"/"+key, gin.H{"size": o.Size})
	httpx.OK(c, o)
}

type initUploadIn struct {
	Key         string `json:"key"`
	ContentType string `json:"contentType"`
}

// initUpload 开始一次分片上传（控制台传大文件用）。
func (s *Server) initUpload(c *gin.Context) {
	var in initUploadIn
	if !bindJSON(c, &in) {
		return
	}
	name, key := bucketName(c), strings.TrimLeft(in.Key, "/")
	if err := store.ValidateObjectKey(key); err != nil {
		s.fail(c, err)
		return
	}
	if !s.checkBucketAccess(c, name, key, permReadWrite) || !s.checkNotRestricted(c, RestrictUpload) {
		return
	}
	id, err := s.e.NewMultipartUpload(c.Request.Context(), name, key, in.ContentType, nil)
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actUploadStart, name+"/"+key, nil)
	httpx.OK(c, gin.H{"uploadId": id})
}

func (s *Server) uploadPart(c *gin.Context) {
	ctx := c.Request.Context()
	id := c.Param("uploadId")
	n, err := strconv.Atoi(c.Param("partNumber"))
	if err != nil || n < 1 || n > store.MaxParts {
		httpx.Fail(c, httpx.Invalid("partNumber 不合法"))
		return
	}
	if !s.checkUploadAccess(c, bucketName(c), id, permReadWrite) || !s.checkNotRestricted(c, RestrictUpload) {
		return
	}
	if c.Request.ContentLength < 0 {
		httpx.Fail(c, httpx.Invalid("上传分片必须带 Content-Length"))
		return
	}
	var chk *store.Checksum
	if v := c.GetHeader("Content-MD5"); v != "" {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(b) != 16 {
			httpx.Fail(c, httpx.Invalid("Content-MD5 不是合法的 base64 值"))
			return
		}
		chk = &store.Checksum{MD5: b}
	}
	p, err := s.e.PutPart(ctx, id, n, c.Request.Body, c.Request.ContentLength, chk)
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, p)
}

// uploadProgress 看一次分片上传已经传了哪些片（断点续传用）。
func (s *Server) uploadProgress(c *gin.Context) {
	ctx := c.Request.Context()
	name, id := bucketName(c), c.Param("uploadId")
	if !s.checkUploadAccess(c, name, id, permReadWrite) {
		return
	}
	u, err := s.e.Meta.GetUpload(ctx, id)
	if err != nil || u.Bucket != name {
		httpx.Fail(c, httpx.NotFound("上传任务不存在或已结束"))
		return
	}
	parts, err := s.e.ListParts(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"upload": u, "parts": nonNil(parts)})
}

type completePartIn struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"etag"`
}

type completeUploadIn struct {
	// Parts 不填就按已上传的全部分片、以片号顺序合并。
	Parts []completePartIn `json:"parts"`
}

func (s *Server) completeUpload(c *gin.Context) {
	var in completeUploadIn
	// 分片清单可以不带：不带就按已上传的全部分片合并。
	if !bindOptionalJSON(c, &in) {
		return
	}
	ctx := c.Request.Context()
	id := c.Param("uploadId")
	if !s.checkUploadAccess(c, bucketName(c), id, permReadWrite) || !s.checkNotRestricted(c, RestrictUpload) {
		return
	}
	uploaded, err := s.e.ListParts(ctx, id)
	if err != nil {
		s.fail(c, err)
		return
	}
	if len(uploaded) == 0 {
		httpx.Fail(c, httpx.Invalid("还没有上传任何分片"))
		return
	}
	have := make(map[int]string, len(uploaded))
	for _, p := range uploaded {
		have[p.PartNumber] = p.ETag
	}
	var numbers []int
	if len(in.Parts) == 0 {
		for _, p := range uploaded {
			numbers = append(numbers, p.PartNumber)
		}
	} else {
		for _, p := range in.Parts {
			if have[p.PartNumber] == "" || !strings.EqualFold(strings.Trim(p.ETag, `"`), have[p.PartNumber]) {
				httpx.Fail(c, httpx.Invalidf("第 %d 片不存在，或分片标识对不上", p.PartNumber))
				return
			}
			numbers = append(numbers, p.PartNumber)
		}
	}
	o, err := s.e.CompleteMultipartUpload(ctx, id, numbers)
	if err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actUploadComplete, o.Bucket+"/"+o.Key, gin.H{"parts": len(numbers), "size": o.Size})
	httpx.OK(c, o)
}

func (s *Server) abortUpload(c *gin.Context) {
	if !s.checkUploadAccess(c, bucketName(c), c.Param("uploadId"), permReadWrite) {
		return
	}
	if err := s.e.AbortMultipartUpload(c.Request.Context(), c.Param("uploadId")); err != nil {
		s.fail(c, err)
		return
	}
	s.audit(c, actUploadAbort, bucketName(c), nil)
	httpx.OK(c, nil)
}
