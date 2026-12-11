package admin

import (
	"context"
	"errors"
	"net/http"

	"arkos/internal/httpx"
	"arkos/internal/store"
)

// storeMessage 把错误翻译成管理接口的状态码和给管理员看的中文说明。
// 接口层自己给出的错误（httpx.Error）原样透出；存储层的错误换成说得清的中文；
// 拿不到已知错误时状态码是 500，由调用方记日志。
func storeMessage(err error) (int, string) {
	var (
		own    *httpx.Error
		tooBig *http.MaxBytesError
	)
	switch {
	case errors.As(err, &own):
		return own.Status, own.Msg
	case errors.As(err, &tooBig):
		return http.StatusRequestEntityTooLarge, "请求体太大"
	case errors.Is(err, store.ErrInvalidBucketName):
		return http.StatusBadRequest, "桶名不合法：3–63 位小写字母、数字、点和连字符，头尾须为字母或数字"
	case errors.Is(err, store.ErrInvalidArgument):
		return http.StatusBadRequest, "参数不合法"
	case errors.Is(err, store.ErrNoSuchBucket):
		return http.StatusNotFound, "桶不存在"
	case errors.Is(err, store.ErrBucketAlreadyOwned):
		return http.StatusConflict, "桶已存在"
	case errors.Is(err, store.ErrBucketNotEmpty):
		return http.StatusConflict, "桶不是空的"
	case errors.Is(err, store.ErrNoSuchKey):
		return http.StatusNotFound, "对象不存在"
	case errors.Is(err, store.ErrNoSuchUpload):
		return http.StatusNotFound, "上传任务不存在或已结束"
	case errors.Is(err, store.ErrInvalidPart):
		return http.StatusBadRequest, "分片不存在，或分片标识与上传结果对不上"
	case errors.Is(err, store.ErrInvalidPartOrder):
		return http.StatusBadRequest, "分片必须按编号从小到大排列"
	case errors.Is(err, store.ErrEntityTooSmall):
		return http.StatusBadRequest, "除最后一片外，每个分片不能小于 5 MB"
	case errors.Is(err, store.ErrBadDigest), errors.Is(err, store.ErrContentSHA256Mismatch):
		return http.StatusBadRequest, "文件内容与声明的校验值不一致"
	case errors.Is(err, store.ErrIncompleteBody):
		return http.StatusBadRequest, "上传内容不完整，请重试"
	case errors.Is(err, store.ErrNameTaken):
		return http.StatusConflict, "名称已被占用"
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, "记录不存在"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return http.StatusGatewayTimeout, "处理超时，请重试"
	}
	return http.StatusInternalServerError, ""
}
