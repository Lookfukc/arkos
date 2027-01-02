package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Lookfukc/arkos/internal/store"
)

// maxXMLBody 是 XML 请求体（批量删除、完成分片）的上限。
const maxXMLBody = 8 << 20

// 这些请求头在写入时保存下来，读取时原样回传。
var storedHeaderNames = []string{
	"cache-control", "content-disposition", "content-encoding", "content-language", "expires",
	"x-amz-storage-class", "x-amz-website-redirect-location",
}

// GET 时可用这些查询参数覆盖同名响应头，给浏览器直接打开预签名 URL 用。
var responseOverrides = map[string]string{
	"response-content-type":        "Content-Type",
	"response-content-language":    "Content-Language",
	"response-expires":             "Expires",
	"response-cache-control":       "Cache-Control",
	"response-content-disposition": "Content-Disposition",
	"response-content-encoding":    "Content-Encoding",
}

func contentType(r *http.Request) string {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		return ct
	}
	return "binary/octet-stream" // S3 在客户端没给 Content-Type 时存的值
}

// storedMetadata 挑出要随对象保存的请求头：x-amz-meta-* 与几个标准的缓存、下载头。
func storedMetadata(r *http.Request) map[string]string {
	meta := map[string]string{}
	for name, vals := range r.Header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-meta-") || contains(storedHeaderNames, lower) {
			meta[lower] = strings.Join(vals, ",")
		}
	}
	// aws-chunked 只是传输时的编码，不是内容的编码。
	if enc := meta["content-encoding"]; enc != "" {
		parts := strings.Split(enc, ",")
		kept := parts[:0]
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" && !strings.EqualFold(p, "aws-chunked") {
				kept = append(kept, p)
			}
		}
		if len(kept) == 0 {
			delete(meta, "content-encoding")
		} else {
			meta["content-encoding"] = strings.Join(kept, ",")
		}
	}
	return meta
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// setObjectHeaders 回写对象的元数据头。
func setObjectHeaders(w http.ResponseWriter, o *store.Object) {
	h := w.Header()
	for name, value := range o.Meta {
		h.Set(name, value)
	}
	h.Set("Content-Type", o.ContentType)
	h.Set("ETag", quoteETag(o.ETag))
	h.Set("Last-Modified", o.LastModified.UTC().Format(http.TimeFormat))
	h.Set("Accept-Ranges", "bytes")
}

func applyResponseOverrides(h http.Header, q url.Values) {
	for param, name := range responseOverrides {
		if v := q.Get(param); v != "" {
			h.Set(name, v)
		}
	}
}

// decodeXML 读出并解析请求体里的 S3 XML 文档。带了 Content-MD5 就顺手核对。
// 太大、格式不对、根元素不对，一律回 MalformedXML。
func decodeXML(r *http.Request, v any) error {
	var body io.Reader = http.MaxBytesReader(nil, r.Body, maxXMLBody)
	var md5h hash.Hash
	if want := r.Header.Get("Content-MD5"); want != "" {
		md5h = md5.New()
		body = io.TeeReader(body, md5h)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return newErr(http.StatusBadRequest, "BadRequest", "Unable to read request body")
	}
	if md5h != nil {
		want, e := base64.StdEncoding.DecodeString(r.Header.Get("Content-MD5"))
		if e != nil || len(want) != md5.Size {
			return errInvalidDigest
		}
		if !bytes.Equal(want, md5h.Sum(nil)) {
			return fromStore(store.ErrBadDigest)
		}
	}
	if err := xml.Unmarshal(data, v); err != nil {
		return errMalformedXML
	}
	return nil
}

func putObject(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if err := checkKey(c.key); err != nil {
		return err
	}
	if r.Header.Get("x-amz-tagging") != "" {
		return errNotImplemented
	}
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	body, size, chk, err := h.requestBody(r, c)
	if err != nil {
		return err
	}
	cond, err := putCondition(r)
	if err != nil {
		return err
	}
	// 校验和在登记之前核对，对不上就不会登记：新对象读不到，同名的旧对象原样留着。
	obj, err := h.e.PutObjectIf(r.Context(), c.bucket, c.key, body, size, store.Object{ContentType: contentType(r), Meta: storedMetadata(r)}, chk, cond)
	if err != nil {
		return fromStore(err)
	}
	w.Header().Set("ETag", quoteETag(obj.ETag))
	w.WriteHeader(http.StatusOK)
	return nil
}

// putCondition 取出写入请求上的条件请求头。If-Match 和 If-None-Match 交给存储引擎，在提交的那一步判断，
// 条件不成立时什么都不会写；按时间的两个条件头在写入上不支持。
func putCondition(r *http.Request) (*store.WriteCond, error) {
	if r.Header.Get("If-Modified-Since") != "" || r.Header.Get("If-Unmodified-Since") != "" {
		return nil, errNotImplemented
	}
	cond := store.WriteCond{IfMatch: r.Header.Get("If-Match"), IfNoneMatch: r.Header.Get("If-None-Match")}
	if cond.IfMatch == "" && cond.IfNoneMatch == "" {
		return nil, nil
	}
	return &cond, nil
}

func getObject(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	o, f, err := h.e.GetObject(r.Context(), c.bucket, c.key)
	if err != nil {
		return fromStore(err)
	}
	defer f.Close()
	// 响应头发出去之后读失败，ServeContent 只能掐断连接，自己不记日志。这里把原因记下来，
	// 不然排查时只看得到客户端报「数据不完整」。
	defer func() {
		err := f.ReadErr()
		if err == nil {
			return
		}
		if r.Context().Err() != nil {
			// 客户端自己断的（关页面、取消下载）：数据流被掐是应该的，不算故障。
			h.log.Debug("客户端取消了下载", "bucket", c.bucket, "key", c.key)
			return
		}
		h.log.Warn("下载中途读数据失败，连接已掐断", "bucket", c.bucket, "key", c.key, "err", err)
	}()
	setObjectHeaders(w, &o)
	applyResponseOverrides(w.Header(), c.q)
	// Range、条件请求（If-None-Match 等）、HEAD 不带响应体，这些交给标准库处理。
	http.ServeContent(w, r, "", o.LastModified, f)
	return nil
}

func deleteObject(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	if err := h.e.DeleteObject(r.Context(), c.bucket, c.key); err != nil {
		return fromStore(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func deleteObjectTagging(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	// 对象标签没做，但对象得存在。
	if _, err := h.requireObject(r.Context(), c.bucket, c.key); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func getObjectACL(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	if _, err := h.requireObject(r.Context(), c.bucket, c.key); err != nil {
		return err
	}
	return writeXML(w, http.StatusOK, fullControl())
}

// requireObject 取一个对象的元数据；对象不在时给出 NoSuchKey。
func (h *Handler) requireObject(ctx context.Context, bucket, key string) (store.Object, error) {
	o, _, _, ok, err := h.e.Meta.GetObject(ctx, bucket, key)
	if err != nil {
		return o, fromStore(err)
	}
	if !ok {
		return o, fromStore(store.ErrNoSuchKey)
	}
	return o, nil
}

// parseCopySource 解析 x-amz-copy-source："/源桶/源对象名"，对象名在头值里只转义了一层。
func parseCopySource(v string) (bucket, key string, err error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", "", invalidArgument("Copy Source must mention the source bucket and key: sourcebucket/sourcekey")
	}
	if base, version, found := strings.Cut(v, "?"); found {
		if version != "" {
			return "", "", errNotImplemented // 版本号没做
		}
		v = base
	}
	v = strings.TrimPrefix(v, "/")
	bucket, key, found := strings.Cut(v, "/")
	if !found || bucket == "" || key == "" {
		return "", "", invalidArgument("Copy Source must mention the source bucket and key: sourcebucket/sourcekey")
	}
	// 对象名在头值里转义了一层；有的客户端不转义直接给，解不开就按原样用。
	if decoded, e := url.PathUnescape(key); e == nil {
		key = decoded
	}
	return bucket, key, nil
}

func copyObject(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if err := checkKey(c.key); err != nil {
		return err
	}
	srcBucket, srcKey, err := parseCopySource(r.Header.Get("X-Amz-Copy-Source"))
	if err != nil {
		return err
	}
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	if _, err := h.requireBucket(r.Context(), srcBucket); err != nil {
		return err
	}
	src, err := h.requireObject(r.Context(), srcBucket, srcKey)
	if err != nil {
		return err
	}
	if !isAdmin(c.ak) && !authorize(c.ak, actGetObject, srcBucket, srcKey, "") {
		return errAccessDenied
	}
	if err := checkCopyConditions(r, &src); err != nil {
		return err
	}
	// 没指定或指定 COPY 就连元数据一起照搬；REPLACE 用本次请求头里的新元数据。
	replace := strings.EqualFold(r.Header.Get("x-amz-metadata-directive"), "REPLACE")
	if directive := r.Header.Get("x-amz-metadata-directive"); directive != "" && !replace &&
		!strings.EqualFold(directive, "COPY") {
		return invalidArgument("Unknown metadata directive.")
	}
	if c.bucket == srcBucket && c.key == srcKey && !replace {
		return errCopyOntoItself
	}
	// 目标位置上的条件（If-Match、If-None-Match）：和源对象上的条件一样，不成立时什么都不写。
	cond, err := putCondition(r)
	if err != nil {
		return err
	}
	var fresh *store.Object
	if replace {
		fresh = &store.Object{ContentType: contentType(r), Meta: storedMetadata(r)}
	}
	obj, err := h.e.CopyObjectIf(r.Context(), srcBucket, srcKey, c.bucket, c.key, fresh, cond)
	if err != nil {
		// 复制时目标位置上的条件不成立一律 412（直接上传时 If-None-Match: * 撞上已有的对象是 409）。
		if errors.Is(err, store.ErrConditionalRequestConflict) {
			return errPreconditionFailed
		}
		return fromStore(err)
	}
	return writeXML(w, http.StatusOK, &CopyObjectResult{Xmlns: s3Namespace, LastModified: xmlTime(obj.LastModified), ETag: quoteETag(obj.ETag)})
}

// etagMatches 判断 If-Match / If-None-Match 里的列表（逗号分隔，可以是 *）是否命中这个 ETag。
func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		if part = strings.TrimSpace(part); part == "*" || stripETag(part) == etag {
			return true
		}
	}
	return false
}

// checkCopyConditions 核对 x-amz-copy-source-if-* 四个条件头，任一不成立即 412。
func checkCopyConditions(r *http.Request, o *store.Object) error {
	if v := r.Header.Get("x-amz-copy-source-if-none-match"); v != "" && etagMatches(v, o.ETag) {
		return errPreconditionFailed
	}
	if v := r.Header.Get("x-amz-copy-source-if-match"); v != "" && !etagMatches(v, o.ETag) {
		return errPreconditionFailed
	}
	// 客户端看到的时间只到秒，比较也按秒截断。
	modified := o.LastModified.Truncate(time.Second)
	if t, err := http.ParseTime(r.Header.Get("x-amz-copy-source-if-unmodified-since")); err == nil && modified.After(t) {
		return errPreconditionFailed
	}
	if t, err := http.ParseTime(r.Header.Get("x-amz-copy-source-if-modified-since")); err == nil && !modified.After(t) {
		return errPreconditionFailed
	}
	return nil
}

// deleteObjects 处理批量删除（POST /桶?delete）。单个对象删失败不影响其余的。
func deleteObjects(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	if r.Header.Get("Content-MD5") == "" {
		return invalidArgument("Missing required header for this request: Content-MD5")
	}
	var doc deleteXML
	if err := decodeXML(r, &doc); err != nil {
		return err
	}
	if len(doc.Objects) == 0 || len(doc.Objects) > 1000 {
		return errMalformedXML
	}
	out := &DeleteResult{Xmlns: s3Namespace}
	// 有权限删的那些合成一次提交（引擎内部再按 200 个一组拆成命令）。逐个删的话每个对象都要等一轮
	// 「提交、多数派落盘、应用」，两百个对象就是两百轮。
	var allowed []string
	seen := map[string]bool{}
	for _, o := range doc.Objects {
		// 同一个对象名在清单里写了两遍，只算一次：结果里只列一次，也只删一次。
		if seen[o.Key] {
			continue
		}
		seen[o.Key] = true
		// 进门时只查到「这个桶上有写权限」为止，这里要对每个对象名再查一次授权前缀：
		// 批量删除是整批一个请求，不逐个查的话，只被授权 imgs/ 的密钥能把整桶删光。
		if !authorize(c.ak, actDeleteObject, c.bucket, o.Key, "") {
			out.Error = append(out.Error, deleteErrorXML{Key: o.Key, Code: errAccessDenied.Code, Message: errAccessDenied.Message})
			continue
		}
		allowed = append(allowed, o.Key)
	}
	failed := map[string]bool{}
	n, err := h.e.DeleteObjects(r.Context(), c.bucket, allowed)
	if err != nil {
		// 批量提交中途出错：前面 n 个已经删掉；剩下的逐个再删一遍，各自记下各自的错误。
		// 逐个删比整批慢得多（每个对象都要等一轮提交），所以记一笔，方便查明是什么错让整批没做完。
		h.log.Warn("批量删除没有一次做完，剩下的改为逐个删", "bucket", c.bucket, "已删", n, "剩余", len(allowed)-n, "err", err)
		for _, key := range allowed[n:] {
			if e := h.e.DeleteObject(r.Context(), c.bucket, key); e != nil {
				failed[key] = true
				out.Error = append(out.Error, deleteErrorXML{Key: key, Code: asS3Error(e).Code, Message: asS3Error(e).Message})
			}
		}
	}
	if !doc.Quiet {
		for _, key := range allowed {
			if !failed[key] {
				out.Deleted = append(out.Deleted, deleteXMLObject{Key: key})
			}
		}
	}
	return writeXML(w, http.StatusOK, out)
}
