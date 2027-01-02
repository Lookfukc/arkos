package model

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
	// ErrMoved 表示这个键已经归别的分区管了（刚分裂过、调用方手里的分区表还是旧的），重新查一下分区表再试。
	ErrMoved = errors.New("the key belongs to another shard now; retry")
	// ErrStale 表示要改的那一行在读出来之后被别人改过了（整行提交的时候版本号对不上）。重新读一遍再提交。
	ErrStale = errors.New("the row changed since it was read; read again and retry")
)

// 集群暂时没法服务的错误：没有主节点，或者主节点联系不上。
var ErrNotReady = errors.New("the cluster is still starting")

// S3 接口用的错误：S3 层把 Code 与 Status 原样翻译成 S3 错误响应，管理接口只取 Message。
// ErrUnavailable 也是其中之一：接口层把它翻成 503。
var (
	ErrUnavailable           = s3Error(http.StatusServiceUnavailable, "ServiceUnavailable", "The cluster has no leader right now; retry shortly")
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
	// ErrDiskLow：这台节点的磁盘剩余空间低于下限，新写入被拒绝，清理出空间后恢复。
	ErrDiskLow = s3Error(http.StatusInsufficientStorage, "InsufficientStorage", "The node is running out of disk space; uploads are refused until space is freed")
	// ErrSplitting：这个桶的数据正在换分区（分区正在分裂），这一下没有做成，稍后重试即可。
	ErrSplitting = s3Error(http.StatusServiceUnavailable, "SlowDown", "The bucket is being moved to another shard; retry shortly")
	// ErrPreconditionFailed：请求带的条件（If-Match、If-None-Match）不成立，这次什么都没写。
	ErrPreconditionFailed = s3Error(http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
	// ErrConditionalRequestConflict：If-None-Match: * 要求这个位置上没有对象，可它已经有了，这次什么都没写。
	ErrConditionalRequestConflict = s3Error(http.StatusConflict, "ConditionalRequestConflict", "The conditional request cannot succeed due to a conflicting operation against this resource")
)

// S3Error 是带 HTTP 状态的接口错误。
type S3Error struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"msg"`
}

func (e *S3Error) Error() string { return e.Code + ": " + e.Message }

// Is 按状态码和错误码认：错误从主节点传回发起请求的节点之后是另一个值，但 errors.Is 照样认得出它是哪一种。
func (e *S3Error) Is(target error) bool {
	t, ok := target.(*S3Error)
	return ok && t.Status == e.Status && t.Code == e.Code
}

func s3Error(status int, code, msg string) *S3Error {
	return &S3Error{Status: status, Code: code, Message: msg}
}

// QuotaError 是带数字的配额错误：已用多少、配额多少、这次要多占多少。
// 状态码和错误码与 ErrQuotaExceeded 相同，errors.Is(err, ErrQuotaExceeded) 一样认得它。
type QuotaError struct {
	S3Error
	Used, Quota, Growth int64
}

// Unwrap 让只认 S3Error 的调用方（S3 接口）照样取到状态码和错误码。
func (e *QuotaError) Unwrap() error { return &e.S3Error }

func NewQuotaError(used, quota, growth int64) error {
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
