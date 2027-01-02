package s3

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/Lookfukc/arkos/internal/store"
)

// maxParts 是一个分片上传最多能有的分片数。
const maxParts = 10000

// createMultipartUpload 处理 POST /桶/对象?uploads：登记一次上传，回 UploadId。
func createMultipartUpload(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if err := checkKey(c.key); err != nil {
		return err
	}
	if r.Header.Get("x-amz-tagging") != "" {
		return errNotImplemented
	}
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	id, err := h.e.NewMultipartUpload(r.Context(), c.bucket, c.key, contentType(r), storedMetadata(r))
	if err != nil {
		return fromStore(err)
	}
	return writeXML(w, http.StatusOK, &InitiateMultipartUploadResult{
		Xmlns: s3Namespace, Bucket: c.bucket, Key: c.key, UploadID: id,
	})
}

// uploadPart 处理 PUT /桶/对象?uploadId=…&partNumber=N。
func uploadPart(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireUpload(r.Context(), c.uploadID, c.bucket, c.key); err != nil {
		return err
	}
	n, err := partNumber(c.q)
	if err != nil {
		return err
	}
	body, size, chk, err := h.requestBody(r, c)
	if err != nil {
		return err
	}
	// 校验和在登记这一片之前核对，对不上这一片就不存。
	part, err := h.e.PutPart(r.Context(), c.uploadID, n, body, size, chk)
	if err != nil {
		return fromStore(err)
	}
	w.Header().Set("ETag", quoteETag(part.ETag))
	w.WriteHeader(http.StatusOK)
	return nil
}

// partNumber 解析 partNumber 查询参数：1 到 10000。
func partNumber(q url.Values) (int, error) {
	raw, ok := q["partNumber"]
	if !ok || len(raw) == 0 {
		return 0, invalidArgument("Part number must be an integer between 1 and 10000, inclusive")
	}
	n, err := strconv.Atoi(raw[len(raw)-1])
	if err != nil || n < 1 || n > maxParts {
		return 0, invalidArgument("Part number must be an integer between 1 and 10000, inclusive")
	}
	return n, nil
}

// completeMultipartUpload 处理 POST /桶/对象?uploadId=…：按客户给的清单拼装。
func completeMultipartUpload(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	// 合并分片时不认条件请求头：收下了条件却照常写，比直接说「不支持」糟得多。
	for _, name := range []string{"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
		if r.Header.Get(name) != "" {
			return errNotImplemented
		}
	}
	if _, err := h.requireUpload(r.Context(), c.uploadID, c.bucket, c.key); err != nil {
		return err
	}
	var doc completeXML
	if err := decodeXML(r, &doc); err != nil {
		return err
	}
	if len(doc.Parts) == 0 {
		return errMalformedXML
	}
	parts, err := h.e.ListParts(r.Context(), c.uploadID)
	if err != nil {
		return fromStore(err)
	}
	uploaded := make(map[int]string, len(parts))
	for _, p := range parts {
		uploaded[p.PartNumber] = p.ETag
	}
	numbers := make([]int, 0, len(doc.Parts))
	prev := 0
	for _, p := range doc.Parts {
		if p.PartNumber <= prev || p.PartNumber > maxParts {
			return errInvalidPartOrder
		}
		etag, ok := uploaded[p.PartNumber]
		if !ok || stripETag(p.ETag) != etag {
			return errInvalidPart
		}
		numbers = append(numbers, p.PartNumber)
		prev = p.PartNumber
	}
	obj, err := h.e.CompleteMultipartUpload(r.Context(), c.uploadID, numbers)
	if err != nil {
		return fromStore(err)
	}
	// 地址按路径形式给（/桶/对象名），对象名里的 / 原样保留，和客户端请求时用的地址一致。
	return writeXML(w, http.StatusOK, &CompleteMultipartUploadResult{
		Xmlns: s3Namespace, Location: h.externalBase(r) + "/" + c.bucket + "/" + uriEncode(c.key, false),
		Bucket: c.bucket, Key: c.key, ETag: quoteETag(obj.ETag),
	})
}

// abortMultipartUpload 处理 DELETE /桶/对象?uploadId=…。
func abortMultipartUpload(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireUpload(r.Context(), c.uploadID, c.bucket, c.key); err != nil {
		return err
	}
	if err := h.e.AbortMultipartUpload(r.Context(), c.uploadID); err != nil {
		return fromStore(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// listParts 处理 GET /桶/对象?uploadId=…。
func listParts(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	u, err := h.requireUpload(r.Context(), c.uploadID, c.bucket, c.key)
	if err != nil {
		return err
	}
	marker := 0
	if s := c.q.Get("part-number-marker"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 0 {
			return invalidArgument("Part number marker must be a non-negative integer")
		}
		marker = n
	}
	maxP := 1000
	if s := c.q.Get("max-parts"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 0 {
			return invalidArgument("Argument max-parts must be an integer between 0 and 2147483647")
		}
		maxP = n
		if maxP > 1000 {
			maxP = 1000
		}
	}
	parts, err := h.e.ListParts(r.Context(), c.uploadID)
	if err != nil {
		return fromStore(err)
	}
	out := &ListPartsResult{
		Xmlns: s3Namespace, Bucket: u.Bucket, Key: u.Key, UploadID: u.ID,
		PartNumberMarker: marker, MaxParts: maxP, Initiator: self, Owner: self, StorageClass: "STANDARD",
	}
	for _, p := range parts {
		if p.PartNumber <= marker {
			continue
		}
		if len(out.Part) == maxP {
			out.IsTruncated = true
			break
		}
		out.Part = append(out.Part, partXML{PartNumber: p.PartNumber, LastModified: xmlTime(p.LastModified), ETag: quoteETag(p.ETag), Size: p.Size})
		out.NextPartNumberMarker = p.PartNumber
	}
	return writeXML(w, http.StatusOK, out)
}

// listMultipartUploads 处理 GET /桶?uploads：按 key-marker / upload-id-marker 翻页。
func listMultipartUploads(h *Handler, w http.ResponseWriter, r *http.Request, c *s3Req) error {
	if _, err := h.requireBucket(r.Context(), c.bucket); err != nil {
		return err
	}
	q := c.q
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	keyMarker, idMarker := q.Get("key-marker"), q.Get("upload-id-marker")
	if idMarker != "" && keyMarker == "" {
		return invalidArgument("upload-id-marker requires a key-marker")
	}
	maxUploads := 1000
	if s := q.Get("max-uploads"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return invalidArgument("Argument max-uploads must be an integer between 0 and 2147483647")
		}
		maxUploads = n
	}
	if maxUploads > 1000 {
		maxUploads = 1000
	}
	encodeURL, err := checkEncoding(q)
	if err != nil {
		return err
	}
	enc := plain
	if encodeURL {
		enc = urlEncode
	}
	out := &ListMultipartUploadsResult{
		Xmlns: s3Namespace, Bucket: c.bucket, KeyMarker: enc(keyMarker), UploadIDMarker: idMarker,
		Prefix: enc(prefix), MaxUploads: maxUploads,
	}
	if delim != "" {
		out.Delimiter = enc(delim)
	}
	if encodeURL {
		out.EncodingType = "url"
	}
	uploads, err := h.e.Meta.ListUploads(r.Context(), c.bucket, prefix)
	if err != nil {
		return fromStore(err)
	}
	seen := map[string]bool{}
	lastKey, lastID := "", ""
	for _, u := range uploads {
		cp := ""
		if delim != "" {
			cp = commonPrefix(u.Key, prefix, delim)
		}
		if skipUpload(u, cp, keyMarker, idMarker) {
			continue
		}
		if cp != "" && seen[cp] {
			continue
		}
		if len(out.Uploads)+len(out.CommonPrefixes) == maxUploads {
			out.IsTruncated = true
			break
		}
		if cp != "" {
			seen[cp] = true
			out.CommonPrefixes = append(out.CommonPrefixes, prefixXML{Prefix: enc(cp)})
			lastKey, lastID = cp, ""
		} else {
			out.Uploads = append(out.Uploads, uploadXML{Key: enc(u.Key), UploadID: u.ID, Initiator: self, Owner: self, StorageClass: "STANDARD", Initiated: xmlTime(u.Initiated)})
			lastKey, lastID = u.Key, u.ID
		}
	}
	if out.IsTruncated {
		out.NextKeyMarker, out.NextUploadIDMarker = enc(lastKey), lastID
	}
	return writeXML(w, http.StatusOK, out)
}

// skipUpload 判断这条上传是否排在翻页标记之前（含标记本身）。
func skipUpload(u store.Upload, cp, keyMarker, idMarker string) bool {
	if keyMarker == "" {
		return false
	}
	if u.Key < keyMarker || (u.Key == keyMarker && (idMarker == "" || u.ID <= idMarker)) {
		return true
	}
	// 标记是个「目录」时，整个目录都已经回过了。
	return cp != "" && cp == keyMarker
}
