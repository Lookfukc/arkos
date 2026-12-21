package s3

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/store"
)

// bucketSubresources 是桶上会被查询参数点名的子资源（S3 用 ?acl、?policy 这类参数区分操作）。
var bucketSubresources = []string{
	"acl", "cors", "delete", "encryption", "lifecycle", "location", "logging", "notification",
	"object-lock", "ownershipcontrols", "policy", "publicaccessblock", "replication", "requestpayment",
	"tagging", "uploads", "versioning", "website", "accelerate", "metrics", "inventory", "intelligent-tiering",
}

// route 按方法、路径、查询参数挑出操作。挑不出来返回 nil（405）。
func route(r *http.Request, bucket, key string, q url.Values) *op {
	if bucket == "" {
		if r.Method == http.MethodGet && (r.URL.Path == "/" || r.URL.Path == "") {
			return &op{name: "ListBuckets", action: actListBuckets, fn: listBuckets}
		}
		return nil
	}
	if key == "" {
		return routeBucket(r, q)
	}
	return routeObject(r, q)
}

// subresource 返回请求点名的第一个已知桶子资源；名字大小写不敏感。
func subresource(q url.Values) string {
	for name := range q {
		n := strings.ToLower(name)
		for _, known := range bucketSubresources {
			if n == known {
				return known
			}
		}
	}
	return ""
}

func routeBucket(r *http.Request, q url.Values) *op {
	sub := subresource(q)
	switch r.Method {
	case http.MethodGet:
		switch sub {
		case "":
			return &op{name: "ListObjects", action: actListBucket, fn: listObjects}
		case "location":
			return &op{name: "GetBucketLocation", action: actBucketInfo, fn: getBucketLocation}
		case "versioning":
			return &op{name: "GetBucketVersioning", action: actBucketInfo, fn: getBucketVersioning}
		case "acl":
			return &op{name: "GetBucketAcl", action: actBucketInfo, fn: getBucketACL}
		case "uploads":
			return &op{name: "ListMultipartUploads", action: actListUploads, fn: listMultipartUploads}
		// 下面这些功能没做，但它们的标准回答是「没有这个配置」，而不是 501。
		case "cors":
			return fixed("GetBucketCors", errNoSuchCORS)
		case "tagging":
			return fixed("GetBucketTagging", errNoSuchTagSet)
		case "policy":
			return fixed("GetBucketPolicy", errPolicyNotFound)
		case "encryption":
			return fixed("GetBucketEncryption", errNoSuchEncryption)
		case "lifecycle":
			return fixed("GetBucketLifecycle", errNoSuchLifecycle)
		case "website":
			return fixed("GetBucketWebsite", errNoSuchWebsite)
		case "replication":
			return fixed("GetBucketReplication", errNoSuchReplication)
		default:
			return fixed(operationName("GetBucket", sub), errNotImplemented)
		}
	case http.MethodHead:
		return &op{name: "HeadBucket", action: actBucketInfo, fn: headBucket}
	case http.MethodPut:
		if sub == "" {
			return &op{name: "PutBucket", action: actCreateBucket, fn: createBucket}
		}
	case http.MethodDelete:
		if sub == "" {
			return &op{name: "DeleteBucket", action: actDeleteBucket, fn: deleteBucket}
		}
	case http.MethodPost:
		if sub == "delete" {
			return &op{name: "DeleteObjects", action: actDeleteObject, fn: deleteObjects}
		}
		return nil
	}
	if sub != "" {
		return fixed(operationName("Bucket", sub), errNotImplemented)
	}
	return nil
}

// objectSubresources 是对象上会被查询参数点名的子资源。
var objectSubresources = []string{"acl", "tagging", "retention", "legal-hold", "torrent", "attributes", "restore", "select", "inventory"}

func routeObject(r *http.Request, q url.Values) *op {
	present := map[string]bool{}
	for name := range q {
		present[strings.ToLower(name)] = true
	}
	sub := ""
	for _, known := range objectSubresources {
		if present[known] {
			sub = known
			break
		}
	}
	copySource := r.Header.Get("X-Amz-Copy-Source") != ""
	multipart := present["uploadid"]

	switch r.Method {
	case http.MethodGet:
		switch {
		case multipart:
			return &op{name: "ListParts", action: actListParts, fn: listParts}
		case sub == "acl":
			return &op{name: "GetObjectAcl", action: actGetObject, fn: getObjectACL}
		case sub == "tagging":
			return fixed("GetObjectTagging", errNoSuchTagSet)
		case sub != "":
			return fixed(operationName("GetObject", sub), errNotImplemented)
		}
		return &op{name: "GetObject", action: actGetObject, fn: getObject}
	case http.MethodHead:
		if sub != "" || multipart {
			return nil
		}
		return &op{name: "HeadObject", action: actGetObject, fn: getObject}
	case http.MethodPut:
		_, partNumber := q["partNumber"]
		switch {
		case multipart && partNumber:
			if copySource {
				return fixed("UploadPartCopy", errNotImplemented)
			}
			return &op{name: "UploadPart", action: actPutObject, fn: uploadPart}
		case multipart:
			return badArg("UploadPart", "Missing part number.")
		case sub != "":
			return fixed(operationName("PutObject", sub), errNotImplemented)
		case copySource:
			return &op{name: "CopyObject", action: actPutObject, fn: copyObject}
		}
		return &op{name: "PutObject", action: actPutObject, fn: putObject}
	case http.MethodDelete:
		switch {
		case multipart:
			return &op{name: "AbortMultipartUpload", action: actAbortUpload, fn: abortMultipartUpload}
		case sub == "tagging":
			return &op{name: "DeleteObjectTagging", action: actDeleteObject, fn: deleteObjectTagging}
		case sub != "":
			return fixed(operationName("DeleteObject", sub), errNotImplemented)
		}
		return &op{name: "DeleteObject", action: actDeleteObject, fn: deleteObject}
	case http.MethodPost:
		switch {
		case present["uploads"]:
			return &op{name: "CreateMultipartUpload", action: actPutObject, fn: createMultipartUpload}
		case multipart:
			return &op{name: "CompleteMultipartUpload", action: actPutObject, fn: completeMultipartUpload}
		}
		return nil
	}
	return nil
}

// operationName 把子资源名拼成操作名：object-lock → ObjectLock。
func operationName(prefix, sub string) string {
	parts := strings.Split(sub, "-")
	for i, p := range parts {
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return prefix + strings.Join(parts, "")
}

func listBuckets(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	bs, err := h.e.Meta.ListBuckets(r.Context())
	if err != nil {
		return err
	}
	out := &ListAllMyBucketsResult{Xmlns: s3Namespace, Owner: self}
	for _, b := range bs {
		if !seesBucket(c.ak, b.Name) {
			continue
		}
		out.Buckets.Bucket = append(out.Buckets.Bucket, bucketEntryXML{Name: b.Name, CreationDate: xmlTime(b.CreatedAt)})
	}
	return writeXML(w, http.StatusOK, out)
}

func createBucket(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	// CreateBucketConfiguration（区域）读了就丢：单机只有一个区域。
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	if err := h.e.Meta.InsertBucket(r.Context(), store.Bucket{Name: c.bucket, CreatedAt: time.Now().UTC()}); err != nil {
		return fromStore(err)
	}
	w.Header().Set("Location", "/"+c.bucket)
	w.WriteHeader(http.StatusOK)
	return nil
}

func headBucket(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	w.Header().Set("x-amz-bucket-region", h.region)
	w.WriteHeader(http.StatusOK)
	return nil
}

func deleteBucket(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	if err := h.e.Meta.DeleteBucket(r.Context(), c.bucket); err != nil {
		return fromStore(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func getBucketLocation(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	region := h.region
	if region == "" || region == "us-east-1" {
		region = "" // AWS 的 us-east-1 回的是一个空元素
	}
	return writeXML(w, http.StatusOK, &LocationConstraint{Xmlns: s3Namespace, Value: region})
}

func getBucketVersioning(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	return writeXML(w, http.StatusOK, &VersioningConfiguration{Xmlns: s3Namespace})
}

func getBucketACL(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	return writeXML(w, http.StatusOK, fullControl())
}

// checkEncoding 解析 encoding-type，目前只认 url（把对象名按 URL 规则编码后回，免得 XML 解析器吃掉不可见字符）。
func checkEncoding(q url.Values) (bool, error) {
	switch v := q.Get("encoding-type"); strings.ToLower(v) {
	case "":
		return false, nil
	case "url":
		return true, nil
	default:
		return false, invalidArgument("Invalid Encoding Method specified in Request")
	}
}

// listObjects 列举对象。V1 用 marker 翻页，V2（list-type=2）用 continuation-token 翻页。
func listObjects(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	q := c.q
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	v2 := q.Get("list-type") == "2"
	maxKeys := 1000
	if s := q.Get("max-keys"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return invalidArgument("max-keys must be a non-negative integer")
		}
		maxKeys = n
	}
	if maxKeys > 1000 {
		maxKeys = 1000 // 超过上限按上限算，与 S3 一致
	}
	encodeURL, err := checkEncoding(q)
	if err != nil {
		return err
	}
	enc := plain
	if encodeURL {
		enc = urlEncode
	}
	after, token := "", ""
	if v2 {
		token = q.Get("continuation-token")
		if token == "" {
			after = q.Get("start-after")
		}
	} else {
		after = q.Get("marker")
	}
	res, err := h.e.Meta.ListObjects(r.Context(), c.bucket, prefix, delim, after, token, maxKeys)
	if err != nil {
		if token != "" {
			return invalidArgument("The continuation token provided is incorrect")
		}
		return fromStore(err)
	}

	out := &ListBucketResult{
		Xmlns: s3Namespace, Name: c.bucket, Prefix: enc(prefix), MaxKeys: maxKeys,
		IsTruncated: res.Truncated,
	}
	if delim != "" {
		out.Delimiter = enc(delim)
	}
	for _, o := range res.Objects {
		item := objectXML{Key: enc(o.Key), LastModified: xmlTime(o.LastModified), ETag: quoteETag(o.ETag), Size: o.Size, StorageClass: "STANDARD"}
		if !v2 || strings.EqualFold(q.Get("fetch-owner"), "true") {
			owner := self
			item.Owner = &owner
		}
		out.Contents = append(out.Contents, item)
	}
	for _, p := range res.Prefixes {
		out.CommonPrefixes = append(out.CommonPrefixes, prefixXML{Prefix: enc(p)})
	}
	if encodeURL {
		out.EncodingType = "url"
	}
	if v2 {
		n := len(out.Contents) + len(out.CommonPrefixes)
		out.KeyCount = &n
		out.StartAfter, out.ContinuationToken = enc(after), token
		if res.Truncated {
			out.NextContinuationToken = res.NextToken // 没有下一页时不给
		}
	} else {
		out.Marker = enc(after)
		if res.Truncated && delim != "" {
			// V1 只在带分隔符时给 NextMarker：本页排在最后的那个条目（对象或目录）。
			out.NextMarker = out.Marker
			if n := len(out.Contents); n > 0 {
				out.NextMarker = out.Contents[n-1].Key
			}
			if n := len(out.CommonPrefixes); n > 0 && out.CommonPrefixes[n-1].Prefix > out.NextMarker {
				out.NextMarker = out.CommonPrefixes[n-1].Prefix
			}
		}
	}
	return writeXML(w, http.StatusOK, out)
}

func plain(s string) string { return s }

func urlEncode(s string) string { return uriEncode(s, false) }

// commonPrefix 算出 key 在 prefix 之后、分隔符第一次出现处折出来的「目录」；没有分隔符返回空串。
func commonPrefix(key, prefix, delimiter string) string {
	i := strings.Index(key[len(prefix):], delimiter)
	if i < 0 {
		return ""
	}
	return key[:len(prefix)+i+len(delimiter)]
}
