package s3

import (
	"encoding/xml"
	"errors"
	"net/http"

	"github.com/Lookfukc/arkos/internal/store"
)

// Error 是要回给客户端的 S3 错误。Status、Code 都取 S3 协议里规定的值，各个 SDK 靠 Code 分支。
type Error struct {
	Status  int
	Code    string
	Message string
	// 下面三项只在 SignatureDoesNotMatch 时带上，与 S3 的错误响应一致，方便客户端排查。
	AWSAccessKeyID    string
	StringToSign      string
	SignatureProvided string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// CallerError 标记「这个错误已经定好了怎么回给客户端」。读请求体的那一层（internal/store 里的 receive）
// 靠它区分两类错误：签名核对不过、分片格式不对这类要原样回给客户端；单纯的网络中断才归成「数据不完整」。
func (e *Error) CallerError() {}

func newErr(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg}
}

// 常用错误。Error 是不可变的，全局共享即可。
var (
	errAccessDenied        = newErr(http.StatusForbidden, "AccessDenied", "Access Denied")
	errSignatureMismatch   = newErr(http.StatusForbidden, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided. Check your key and signing method.")
	errInvalidAccessKeyID  = newErr(http.StatusForbidden, "InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records.")
	errAuthHeaderMalformed = newErr(http.StatusBadRequest, "AuthorizationHeaderMalformed", "The authorization header is malformed; the request is not valid.")
	errAuthQueryMalformed  = newErr(http.StatusBadRequest, "AuthorizationQueryParametersError", "Query-string authentication version 4 requires the X-Amz-Algorithm, X-Amz-Credential, X-Amz-Date, X-Amz-SignedHeaders, X-Amz-Expires and X-Amz-Signature parameters.")
	errUnsupportedAuth     = newErr(http.StatusBadRequest, "InvalidRequest", "The authorization mechanism you have provided is not supported. Please use AWS4-HMAC-SHA256.")
	errTimeTooSkewed       = newErr(http.StatusForbidden, "RequestTimeTooSkewed", "The difference between the request time and the server's time is too large.")
	errExpired             = newErr(http.StatusForbidden, "AccessDenied", "Request has expired")
	errNotImplemented      = newErr(http.StatusNotImplemented, "NotImplemented", "A header or query you provided implies functionality that is not implemented.")
	errMethodNotAllowed    = newErr(http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	errMalformedXML        = newErr(http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema")
	errPreconditionFailed  = newErr(http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
	errInvalidDigest       = newErr(http.StatusBadRequest, "InvalidDigest", "The Content-MD5 you specified is not valid.")
	errSHA256Mismatch      = newErr(http.StatusBadRequest, "XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed.")
	errKeyTooLong          = newErr(http.StatusBadRequest, "KeyTooLongError", "Your key is too long")
	errNoSuchTagSet        = newErr(http.StatusNotFound, "NoSuchTagSet", "The TagSet does not exist")
	errNoSuchCORS          = newErr(http.StatusNotFound, "NoSuchCORSConfiguration", "The CORS configuration does not exist")
	errPolicyNotFound      = newErr(http.StatusNotFound, "PolicyNotFound", "The bucket policy does not exist")
	errNoSuchEncryption    = newErr(http.StatusNotFound, "ServerSideEncryptionConfigurationNotFoundError", "The server side encryption was not found")
	errNoSuchLifecycle     = newErr(http.StatusNotFound, "NoSuchLifecycleConfiguration", "The lifecycle configuration does not exist.")
	errNoSuchWebsite       = newErr(http.StatusNotFound, "NoSuchWebsiteConfiguration", "The specified bucket does not have a website configuration")
	errNoSuchReplication   = newErr(http.StatusNotFound, "ReplicationConfigurationNotFoundError", "The replication configuration was not found")
	errCopyOntoItself      = newErr(http.StatusBadRequest, "InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes.")
	errMissingTrailer      = newErr(http.StatusBadRequest, "InvalidRequest", "The trailer header promised in x-amz-trailer is missing from the request.")
	errBadChunk            = newErr(http.StatusBadRequest, "InvalidChunkSizeError", "You specified an invalid chunk size.")
	errIncompleteBody      = newErr(http.StatusBadRequest, "IncompleteBody", "The request body was malformed aws-chunked encoding.")
	errEntityTooSmall      = newErr(http.StatusBadRequest, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size. Each part must be at least 5 MB in size, except the last part.")
	errInvalidPart         = newErr(http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found. The part may not have been uploaded, or the specified entity tag may not match the part's entity tag.")
	errInvalidPartOrder    = newErr(http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order. Parts must be ordered by part number.")
)

func invalidArgument(msg string) *Error {
	return &Error{Status: http.StatusBadRequest, Code: "InvalidArgument", Message: msg}
}

func badDigest(algo string) *Error {
	return newErr(http.StatusBadRequest, "BadDigest", "The "+algo+" you specified did not match the calculated checksum.")
}

func malformedAuth(reason string) *Error {
	return newErr(http.StatusBadRequest, "AuthorizationHeaderMalformed", "The authorization header is malformed; "+reason)
}

// fromStore 把存储引擎的错误翻成 S3 错误；不认识的错误原样返回，最后按内部错误处理。
func fromStore(err error) error {
	var se *store.S3Error
	if errors.As(err, &se) {
		return &Error{Status: se.Status, Code: se.Code, Message: se.Message}
	}
	return err
}

// asS3Error 取出错误里的 S3 语义；不认识的错误按 InternalError 回。
func asS3Error(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return newErr(http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again.")
}

// s3ErrorFor 把任何一处产生的错误翻成要回给客户端的 S3 错误：存储引擎给出的状态码和错误码原样用
// （没有这个对象、集群暂时不可用……），其余按 InternalError 回。验签名时查密钥、读元数据、写数据，
// 各处的错误都从 writeError 的入口出去，所以在这里统一翻一遍。
func s3ErrorFor(err error) *Error {
	return asS3Error(fromStore(err))
}

type xmlError struct {
	XMLName           xml.Name `xml:"Error"`
	Code              string   `xml:"Code"`
	Message           string   `xml:"Message"`
	AWSAccessKeyID    string   `xml:"AWSAccessKeyId,omitempty"`
	SignatureProvided string   `xml:"SignatureProvided,omitempty"`
	StringToSign      string   `xml:"StringToSign,omitempty"`
	Resource          string   `xml:"Resource"`
	RequestID         string   `xml:"RequestId"`
}

func writeXMLError(w http.ResponseWriter, e *Error, resource, requestID string) {
	body, _ := xml.Marshal(xmlError{
		Code:              e.Code,
		Message:           e.Message,
		AWSAccessKeyID:    e.AWSAccessKeyID,
		SignatureProvided: e.SignatureProvided,
		StringToSign:      e.StringToSign,
		Resource:          resource,
		RequestID:         requestID,
	})
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(e.Status)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(body)
}
