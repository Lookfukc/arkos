package store

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

// 管理口用的普通错误。
var (
	ErrNotFound  = errors.New("not found")
	ErrNameTaken = errors.New("name already taken")
)

// S3 接口用的错误：S3 层把 Code 与 Status 原样翻译成 S3 错误响应，管理接口只取 Message。
var (
	ErrInvalidBucketName     = s3Error(http.StatusBadRequest, "InvalidBucketName", "The specified bucket is not valid")
	ErrInvalidArgument       = s3Error(http.StatusBadRequest, "InvalidArgument", "Invalid Argument")
	ErrNoSuchBucket          = s3Error(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
	ErrBucketAlreadyOwned    = s3Error(http.StatusConflict, "BucketAlreadyOwnedByYou", "The bucket already exists")
	ErrBucketNotEmpty        = s3Error(http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty")
	ErrNoSuchKey             = s3Error(http.StatusNotFound, "NoSuchKey", "The specified key does not exist")
	ErrNoSuchUpload          = s3Error(http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist")
	ErrInvalidPart           = s3Error(http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found. The part may not have been uploaded, or the specified entity tag may not match the part's entity tag.")
	ErrInvalidPartOrder      = s3Error(http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order. Parts must be ordered by part number.")
	ErrEntityTooSmall        = s3Error(http.StatusBadRequest, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size. Each part must be at least 5 MB in size, except the last part.")
	ErrBadDigest             = s3Error(http.StatusBadRequest, "BadDigest", "The Content-MD5 you specified did not match what we received.")
	ErrIncompleteBody        = s3Error(http.StatusBadRequest, "IncompleteBody", "You did not provide the number of bytes specified by the Content-Length HTTP header")
	ErrContentSHA256Mismatch = s3Error(http.StatusBadRequest, "XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed.")
	ErrQuotaExceeded         = s3Error(http.StatusForbidden, "QuotaExceeded", "Bucket storage quota exceeded")
)

// QuotaError 是带数字的配额错误：已用多少、配额多少、这次要多占多少。
// 状态码和错误码与 ErrQuotaExceeded 相同，errors.Is(err, ErrQuotaExceeded) 一样认得它。
type QuotaError struct {
	S3Error
	Used, Quota, Growth int64
}

func (e *QuotaError) Is(target error) bool { return target == ErrQuotaExceeded }

// Unwrap 让只认 S3Error 的调用方（S3 接口）照样取到状态码和错误码。
func (e *QuotaError) Unwrap() error { return &e.S3Error }

func newQuotaError(used, quota, growth int64) error {
	msg := fmt.Sprintf("Bucket storage quota exceeded: used %d of %d bytes, this write adds %d bytes", used, quota, growth)
	return &QuotaError{
		S3Error: S3Error{Status: ErrQuotaExceeded.Status, Code: ErrQuotaExceeded.Code, Message: msg},
		Used:    used, Quota: quota, Growth: growth,
	}
}

var (
	bucketNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	ipv4LikeRe   = regexp.MustCompile(`^\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}$`)
)

// MaxKeySize 是对象名的最大长度（字节），与 S3 一致。
const MaxKeySize = 1024

// ValidateBucketName 按 S3 的规则校验桶名：3–63 位小写字母、数字、点、连字符，
// 头尾是字母或数字，不能形似 IP 地址，不能含两个连续的点或「.-」「-.」。
func ValidateBucketName(name string) error {
	switch {
	case len(name) < 3 || len(name) > 63, !bucketNameRe.MatchString(name),
		strings.Contains(name, ".."), strings.Contains(name, ".-"), strings.Contains(name, "-."),
		ipv4LikeRe.MatchString(name), strings.HasPrefix(name, "xn--"), strings.HasPrefix(name, "sthree-"):
		return ErrInvalidBucketName
	}
	return nil
}

// ValidateObjectKey 校验对象名：非空、不超过 1024 字节、是合法 UTF-8、不含空字符与反斜杠。
func ValidateObjectKey(key string) error {
	switch {
	case key == "", len(key) > MaxKeySize, !utf8.ValidString(key),
		strings.ContainsRune(key, 0), strings.ContainsRune(key, '\\'):
		return ErrInvalidArgument
	}
	return nil
}
