package s3

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Lookfukc/arkos/internal/logging"
	"github.com/Lookfukc/arkos/internal/metrics"
	"github.com/Lookfukc/arkos/internal/store"
)

// Handler 是 S3 数据口。它自己就是 http.Handler，按路径分发，不依赖任何路由框架。
// 只支持 path-style（/桶/对象名）：虚拟主机式要给每个桶配域名，自建场景用不上。
type Handler struct {
	e      *store.Engine
	region string
	cors   []string // 允许跨域的来源；"*" 表示任意来源
	log    *slog.Logger
	now    func() time.Time

	mu    sync.Mutex
	touch map[string]time.Time // 各密钥最近一次刷新「最后使用时间」的时刻

	// presignAK 非空时是管理口登记的内部身份：只用来给预签名链接签名，不进密钥表，
	// 拿它做的普通签名请求一律拒绝。
	presignAK, presignSK string

	// publicURL 非空时是数据口的对外地址（ARKOS_PUBLIC_URL），响应里要给出对象的完整地址时以它开头；
	// 没配时按请求推断协议，trustProxy 为真才相信反向代理传来的 X-Forwarded-Proto。
	publicURL  string
	trustProxy bool

	// meter 非空时记每个请求的个数、耗时和收发字节（/metrics）。
	meter *metrics.HTTP
}

// SetMeter 登记请求指标的记录器。要在开始提供服务前调用。
func (h *Handler) SetMeter(m *metrics.HTTP) { h.meter = m }

// New 建一个 S3 数据口。corsOrigins 为空时不发任何跨域许可头。
func New(e *store.Engine, region string, corsOrigins []string, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	return &Handler{e: e, region: region, cors: corsOrigins, log: log, now: time.Now, touch: map[string]time.Time{}}
}

// SetPresignKey 登记一个只能用于预签名链接的内部身份（控制台生成分享链接用）。
// 它拥有全部桶的权限，但除了签名过的预签名 URL 之外什么都做不了。要在开始提供服务前调用。
func (h *Handler) SetPresignKey(accessKey, secretKey string) {
	h.presignAK, h.presignSK = accessKey, secretKey
}

// SetPublicURL 登记数据口的对外地址：publicURL 是 ARKOS_PUBLIC_URL（留空表示按请求推断），
// trustProxy 表示服务只能经反向代理访问、可以相信它传来的 X-Forwarded-Proto。要在开始提供服务前调用。
func (h *Handler) SetPublicURL(publicURL string, trustProxy bool) {
	h.publicURL, h.trustProxy = strings.TrimRight(publicURL, "/"), trustProxy
}

// RequestScheme 判断客户端访问本服务用的是 http 还是 https。
// 本服务自己只说明文 HTTP：TLS 在前面的反向代理上终结，协议由它用 X-Forwarded-Proto 传过来。
// 这个头谁都能写，所以只在 trustProxy 为真（只能经代理访问到本服务）时才认；经过多层代理时取第一段。
func RequestScheme(r *http.Request, trustProxy bool) string {
	if r.TLS != nil {
		return "https"
	}
	if trustProxy {
		first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
		if strings.EqualFold(strings.TrimSpace(first), "https") {
			return "https"
		}
	}
	return "http"
}

// externalBase 给出客户端访问数据口的基址（带协议，结尾不带斜杠）：配了对外地址就用它，否则按请求推断。
func (h *Handler) externalBase(r *http.Request) string {
	if h.publicURL != "" {
		return h.publicURL
	}
	return RequestScheme(r, h.trustProxy) + "://" + r.Host
}

// s3Req 是一个请求解析出来的东西，各处理函数共用。
type s3Req struct {
	id       string
	bucket   string
	key      string
	uploadID string
	q        url.Values
	op       string           // 操作名，日志用
	ak       *store.AccessKey // nil：匿名请求（公开桶的读）

	// 请求体：验签后才知道最终的载荷哈希与编码方式。
	payload string         // 验签通过的 x-amz-content-sha256 取值
	chunked *chunkedReader // 请求体是 aws-chunked 时非 nil
	decoded int64          // aws-chunked 声明的原始长度；未声明为 -1
}

type handlerFunc func(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error

// op 是一个 S3 操作：名字（日志）、它对应的策略动作、处理函数。
type op struct {
	name, action string
	fn           handlerFunc
}

// 返回固定错误的操作：没实现的子资源、确定不存在的配置。
func fixed(name string, e error) *op {
	return &op{name: name, action: actBucketInfo, fn: func(*Handler, http.ResponseWriter, *http.Request, *s3Req) error { return e }}
}

func badArg(name, msg string) *op {
	return fixed(name, invalidArgument(msg))
}

// slowRequest 是「这个请求慢得不正常」的门槛。下大文件的时间取决于对方收得多快，不在这个门槛的管辖内。
const slowRequest = time.Second

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := newRequestID()
	t0 := time.Now()
	// 门槛按请求体的大小放宽：收得慢是对方的事，每 32 MiB 多给一秒。
	limit := slowRequest
	if n := r.ContentLength; n > 32<<20 {
		limit += time.Duration(n>>25) * time.Second
	}
	var barrierMs, handlerMs int64 // 这两段各自用了多久，只在请求很慢时才会用到
	rw := &respWriter{ResponseWriter: w}
	rw.Header().Set("x-amz-request-id", id)
	rw.Header().Set("x-amz-id-2", id)
	rw.Header().Set("Server", "arkos")
	h.applyCORS(rw.Header(), r)
	if r.Method == http.MethodOptions {
		h.preflight(rw, r)
		return
	}
	// 请求号记进 ctx：这个请求里用 ctx 记的日志都带上它。
	r = r.WithContext(logging.WithRequestID(r.Context(), id))
	c := &s3Req{id: id, q: url.Values{}, op: "unknown"}
	if h.meter != nil {
		defer func() {
			status := rw.status
			if status == 0 {
				status = http.StatusOK
			}
			var ingress int64
			if r.ContentLength > 0 {
				ingress = r.ContentLength
			}
			h.meter.Observe("s3", c.op, status, time.Since(t0), ingress, rw.bytes)
		}()
	}
	defer func() {
		if rec := recover(); rec != nil {
			if rec == http.ErrAbortHandler {
				panic(rec) // 响应写到一半主动掐断，交给 net/http 处理
			}
			h.log.ErrorContext(r.Context(), "S3 请求处理时出错", "op", c.op, "bucket", c.bucket, "key", c.key, "panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
			if !rw.sent {
				h.writeError(rw, r, c, errors.New("panic"))
			}
		}
		// 平时一个请求几毫秒到几十毫秒。超过 limit 的一定要留下记录，带上「对齐元数据」和「处理」两段各用了多久——
		// 排查卡顿先看它落在哪一段。下载大文件花多久取决于对方收得多快，不在这里管。
		if d := time.Since(t0); d > limit && !(r.Method == http.MethodGet && c.op == "GetObject") {
			h.log.WarnContext(r.Context(), "S3 请求很慢", "op", c.op, "method", r.Method, "bucket", c.bucket, "key", c.key,
				"ms", d.Milliseconds(), "barrierMs", barrierMs, "handlerMs", handlerMs)
		}
	}()

	// 查询串解析失败只丢掉坏掉的键，不影响请求。
	c.q, _ = url.ParseQuery(r.URL.RawQuery)
	c.bucket, c.key = splitPath(r.URL.EscapedPath())
	c.uploadID = c.q.Get("uploadId")
	o := route(r, c.bucket, c.key, c.q)
	if o == nil {
		c.op = "Unsupported"
		h.writeError(rw, r, c, errMethodNotAllowed)
		return
	}
	c.op = o.name
	if o.name == "DeleteObjects" {
		limit += 5 * time.Second // 一个请求最多删一千个对象，合成几次提交，排一会儿队是正常的
	}
	// 集群里哪个节点都能接请求。本机不是主节点时，先把元数据对齐到主节点当前的进度，
	// 「刚在别的节点写完、马上到这里读」才读得到；单节点或者自己就是主节点时这一步什么都不做。
	tBarrier := time.Now()
	// 对齐过一次就够了：这次请求里后面的读不再各对齐一遍，否则一次请求要多等好几轮
	r = r.WithContext(h.e.Barrier(r.Context()))
	barrierMs = time.Since(tBarrier).Milliseconds()
	ak, err := h.authenticate(r, o, c)
	if err != nil {
		h.writeError(rw, r, c, err)
		return
	}
	c.ak = ak
	tFn := time.Now()
	err = o.fn(h, rw, r, c)
	handlerMs = time.Since(tFn).Milliseconds()
	if err != nil {
		h.writeError(rw, r, c, err)
		h.recordTraffic(r, c, rw.bytes)
		return
	}
	h.recordTraffic(r, c, rw.bytes)
	h.logRequest(r, c, rw.status)
}

// recordTraffic 把这一次请求收发了多少字节记到这个小时、这个桶的这种操作名下。
func (h *Handler) recordTraffic(r *http.Request, c *s3Req, egress int64) {
	var ingress int64
	if r.ContentLength > 0 {
		ingress = r.ContentLength
	}
	_ = h.e.Meta.RecordTraffic(context.Background(), h.now(), c.bucket, c.op, ingress, egress)
}

// respWriter 记下真正发出去的状态码与字节数，并保住 net/http 的零拷贝下载路径。
type respWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
	sent   bool // 响应头已经发出去了
}

func (w *respWriter) WriteHeader(code int) {
	if !w.sent {
		w.status, w.sent = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *respWriter) Write(b []byte) (int, error) {
	w.sent = true
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *respWriter) ReadFrom(src interface{ Read([]byte) (int, error) }) (int64, error) {
	w.sent = true
	var n int64
	var err error
	if rf, ok := w.ResponseWriter.(interface {
		ReadFrom(interface{ Read([]byte) (int, error) }) (int64, error)
	}); ok {
		n, err = rf.ReadFrom(src)
	} else {
		n, err = io.Copy(w.ResponseWriter, src)
	}
	w.bytes += n
	return n, err
}

func (w *respWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// splitPath 把 EscapedPath 切成桶名和对象名（path-style：/桶/对象…），两段各自解一层转义。
func splitPath(escaped string) (bucket, key string) {
	p, ok := strings.CutPrefix(escaped, "/")
	if !ok {
		return "", ""
	}
	if i := strings.IndexByte(p, '/'); i >= 0 {
		bucket, key = p[:i], p[i+1:]
	} else {
		bucket = p
	}
	bucket, _ = url.PathUnescape(bucket)
	key, _ = url.PathUnescape(key)
	return bucket, key
}

// authenticate 验明请求的身份并检查它能不能做这个操作。返回值 nil 表示匿名请求（只在公开桶的读操作上出现）。
func (h *Handler) authenticate(r *http.Request, o *op, c *s3Req) (*store.AccessKey, error) {
	sig, err := extractSignature(r, c.q)
	if err != nil {
		return nil, err
	}
	if sig == nil {
		if h.anonymousAllowed(r.Context(), o, c.bucket) {
			return nil, nil
		}
		return nil, errAccessDenied
	}
	ak, err := h.key(r.Context(), sig.cred.accessKey)
	if err != nil {
		return nil, err
	}
	if isPresignOnly(h, ak) && !sig.presigned {
		// 内部身份只认预签名 URL：它的密钥不该被拿来签普通请求。
		return nil, errInvalidAccessKeyID
	}
	if err := sig.checkTime(h.now()); err != nil {
		return nil, err
	}
	if sig.presigned {
		// 上传链接只管往链接指的那一个位置写数据。带上复制源的 PUT 是把别的对象拷过来，
		// 读源对象用的是签链接那一方的权限，链接的持有人未必有，所以一律不认。
		if r.Header.Get("X-Amz-Copy-Source") != "" {
			return nil, errAccessDenied
		}
		// 预签名 URL 的签名只盖住 host，不盖住请求体，载荷按 UNSIGNED-PAYLOAD 算。
		if _, sts, ok := sig.verify(r, ak.SecretKey, []string{unsignedPayload}); !ok {
			return nil, sigMismatch(sig, sts)
		}
		c.payload = unsignedPayload
	} else {
		candidates, body, err := payloadCandidates(r)
		if err != nil {
			return nil, errIncompleteBody
		}
		r.Body = body
		payload, sts, ok := sig.verify(r, ak.SecretKey, candidates)
		if !ok {
			return nil, sigMismatch(sig, sts)
		}
		c.payload = payload
		if isChunked(payload) {
			c.chunked = newChunkedReader(r.Body, sig, ak.SecretKey, payload)
			c.decoded = -1
			if n, err := strconv.ParseInt(r.Header.Get("x-amz-decoded-content-length"), 10, 64); err == nil && n >= 0 {
				c.decoded = n
			}
		}
	}
	if !authorize(ak, o.action, c.bucket, c.key, c.q.Get("prefix")) {
		return nil, errAccessDenied
	}
	if !isPresignOnly(h, ak) {
		h.touchKey(ak.AccessKey, h.now())
	}
	return ak, nil
}

// isPresignOnly 报告这个身份是不是管理口登记的、只用于预签名的内部身份。
func isPresignOnly(h *Handler, ak *store.AccessKey) bool {
	return h.presignAK != "" && ak.AccessKey == h.presignAK
}

// anonymousAllowed 报告匿名请求能不能做这个操作：只有公开读的桶上的读对象、看位置。
func (h *Handler) anonymousAllowed(ctx context.Context, o *op, bucket string) bool {
	switch o.name {
	case "GetObject", "HeadObject", "GetBucketLocation":
	default:
		return false
	}
	b, err := h.e.Meta.GetBucket(ctx, bucket)
	return err == nil && b.PublicRead
}

// key 取密钥并检查它是否可用。
func (h *Handler) key(ctx context.Context, accessKey string) (*store.AccessKey, error) {
	if h.presignAK != "" && accessKey == h.presignAK {
		ak := &store.AccessKey{
			AccessKey: h.presignAK, SecretKey: h.presignSK, Name: "控制台", Enabled: true,
			Grants: []store.Grant{{Bucket: "*", Perm: "admin"}},
		}
		return ak, nil
	}
	ak, err := h.e.Meta.GetKey(ctx, accessKey)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errInvalidAccessKeyID
	}
	if err != nil {
		return nil, err
	}
	if !ak.Enabled || (ak.ExpiresAt != nil && !h.now().Before(*ak.ExpiresAt)) {
		return nil, errAccessDenied
	}
	return &ak, nil
}

func sigMismatch(sig *signature, sts string) error {
	return &Error{
		Status:            http.StatusForbidden,
		Code:              "SignatureDoesNotMatch",
		Message:           errSignatureMismatch.Message,
		AWSAccessKeyID:    sig.cred.accessKey,
		StringToSign:      sts,
		SignatureProvided: sig.sig,
	}
}

// touchKey 刷新密钥的「最后使用时间」，同一把密钥一分钟内只写一次库。
func (h *Handler) touchKey(accessKey string, now time.Time) {
	h.mu.Lock()
	if last, ok := h.touch[accessKey]; ok && now.Sub(last) < time.Minute {
		h.mu.Unlock()
		return
	}
	h.touch[accessKey] = now
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = h.e.Meta.TouchKey(ctx, accessKey, now)
}

// requireBucket 确认桶存在，不存在时给出 NoSuchBucket。
func (h *Handler) requireBucket(ctx context.Context, name string) (store.Bucket, error) {
	b, err := h.e.Meta.GetBucket(ctx, name)
	return b, fromStore(err)
}

// requireUpload 取进行中的上传，并核对它确实属于请求里的桶和对象名。
func (h *Handler) requireUpload(ctx context.Context, id, bucket, key string) (store.Upload, error) {
	u, err := h.e.Meta.GetUpload(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		err = store.ErrNoSuchUpload
	}
	if err != nil {
		return u, fromStore(err)
	}
	if u.Bucket != bucket || u.Key != key {
		return u, fromStore(store.ErrNoSuchUpload)
	}
	return u, nil
}

// requestBody 准备要写进引擎的请求体：换上 aws-chunked 解码器、挂上校验和计算、取 Content-MD5 与 x-amz-content-sha256。
// 返回的 after 在内容落盘后调用，核对 x-amz-checksum-* 指定的校验和。
func (h *Handler) requestBody(r *http.Request, c *s3Req) (body io.Reader, size int64, chk *store.Checksum, after func() error, err error) {
	body, size = r.Body, r.ContentLength
	cs := parseChecksums(r)
	if c.chunked != nil {
		body, size = c.chunked, c.decoded
		if cs != nil {
			c.chunked.onTrailer = func() { cs.trailer(c.chunked.trailers) }
		}
	}
	chk = &store.Checksum{}
	if v := r.Header.Get("Content-MD5"); v != "" {
		raw, e := base64.StdEncoding.DecodeString(v)
		if e != nil || len(raw) != md5.Size {
			return nil, 0, nil, nil, errInvalidDigest
		}
		chk.MD5 = raw
	}
	if len(c.payload) == 64 && !isChunked(c.payload) && c.payload != unsignedPayload {
		chk.SHA256 = c.payload
	}
	after = func() error { return nil }
	if cs != nil {
		body = cs.wrap(body)
		after = cs.verify
	}
	return body, size, chk, after, nil
}

// checkKey 校验对象名（S3 对象名最长 1024 字节）。
func checkKey(key string) error {
	if len(key) > store.MaxKeySize {
		return errKeyTooLong
	}
	if err := store.ValidateObjectKey(key); err != nil {
		return invalidArgument("Invalid key name")
	}
	return nil
}

// writeError 把错误翻译成 S3 错误响应。响应头已经发出去（下载中途出错）时只能掐断连接，
// 免得客户端把半截内容当成完整的。
func (h *Handler) writeError(w *respWriter, r *http.Request, c *s3Req, err error) error {
	e := s3ErrorFor(err)
	if e.Status >= http.StatusInternalServerError {
		if r.Context().Err() != nil {
			// 客户端自己断开的（超时、取消、关了连接）：不是服务端出错，只留一条调试日志。
			// 压测收工那一刻客户端会掐断所有在途请求，按错误记的话每次都有几百条。
			h.log.Debug("S3 请求没做完，客户端已断开", "op", c.op, "bucket", c.bucket, "key", c.key, "err", err)
		} else {
			h.log.ErrorContext(r.Context(), "S3 请求失败", "op", c.op, "bucket", c.bucket, "key", c.key, "err", err)
		}
	}
	if w.sent {
		panic(http.ErrAbortHandler)
	}
	if r.Method == http.MethodHead {
		w.Header().Del("Content-Type")
		w.WriteHeader(e.Status)
		return nil
	}
	writeXMLError(w, e, r.URL.EscapedPath(), c.id)
	return nil
}

func (h *Handler) logRequest(r *http.Request, c *s3Req, status int) {
	if status >= http.StatusInternalServerError {
		return // 已经在 writeError 里记过了
	}
	level := slog.LevelDebug
	if status >= http.StatusBadRequest {
		level = slog.LevelWarn
	}
	h.log.Log(r.Context(), level, "S3 请求", "op", c.op, "method", r.Method, "bucket", c.bucket, "key", c.key, "status", status)
}

// applyCORS 给带 Origin 的响应加上跨域许可头。来源不在名单里就什么都不加，浏览器自然会拦。
func (h *Handler) applyCORS(hdr http.Header, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}
	for _, allowed := range h.cors {
		if allowed == "*" {
			hdr.Set("Access-Control-Allow-Origin", "*")
			break
		}
		if strings.EqualFold(allowed, origin) {
			hdr.Set("Access-Control-Allow-Origin", origin)
			hdr.Add("Vary", "Origin")
			break
		}
	}
	if hdr.Get("Access-Control-Allow-Origin") != "" {
		hdr.Set("Access-Control-Expose-Headers", exposedHeaders)
	}
}

// preflight 回答浏览器的跨域预检。
func (h *Handler) preflight(w http.ResponseWriter, r *http.Request) {
	if w.Header().Get("Access-Control-Allow-Origin") == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	method := r.Header.Get("Access-Control-Request-Method")
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost, http.MethodDelete:
		w.Header().Set("Access-Control-Allow-Methods", method)
	default:
		// 不认识的方法不给许可，浏览器会拦下真正的请求。
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if v := r.Header.Get("Access-Control-Request-Headers"); v != "" {
		w.Header().Set("Access-Control-Allow-Headers", v)
	}
	w.Header().Set("Access-Control-Max-Age", "3000")
	w.WriteHeader(http.StatusNoContent)
}

// exposedHeaders 是允许浏览器脚本读到的响应头。
const exposedHeaders = "ETag, x-amz-request-id, x-amz-id-2, x-amz-version-id, x-amz-delete-marker, x-amz-storage-class, " +
	"x-amz-mp-parts-count, x-amz-copy-source-version-id, x-amz-server-side-encryption, x-amz-expiration, " +
	"x-amz-checksum-crc32, x-amz-checksum-crc32c, x-amz-checksum-crc64nvme, x-amz-checksum-sha1, x-amz-checksum-sha256"

func newRequestID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
