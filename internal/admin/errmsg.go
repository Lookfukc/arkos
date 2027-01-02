package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Lookfukc/arkos/internal/httpx"
	"github.com/Lookfukc/arkos/internal/store"
)

// storeError 把错误翻译成管理接口的响应：接口层自己给出的错误（*httpx.Error）原样透出；
// 存储层的错误换成说得清的说明；拿不到已知错误时是 500，由调用方记日志。
// 文案跟着请求的语言走，由 httpx.Fail 在输出时翻译，这里只管写中文。
func storeError(err error) *httpx.Error {
	var (
		own    *httpx.Error
		tooBig *http.MaxBytesError
	)
	switch {
	case errors.As(err, &own):
		return own
	case errors.As(err, &tooBig):
		return httpx.NewError(http.StatusRequestEntityTooLarge, "请求体太大")
	case errors.Is(err, store.ErrInvalidBucketName):
		return httpx.Invalid("桶名不合法：3–63 位小写字母、数字、点和连字符，头尾须为字母或数字")
	case errors.Is(err, store.ErrInvalidArgument):
		return httpx.Invalid("参数不合法")
	case errors.Is(err, store.ErrNoSuchBucket):
		return httpx.NotFound("桶不存在")
	case errors.Is(err, store.ErrBucketAlreadyOwned):
		return httpx.NewError(http.StatusConflict, "桶已存在")
	case errors.Is(err, store.ErrBucketNotEmpty):
		return httpx.NewError(http.StatusConflict, "桶不是空的")
	case errors.Is(err, store.ErrNoSuchKey):
		return httpx.NotFound("对象不存在")
	case errors.Is(err, store.ErrNoSuchUpload):
		return httpx.NotFound("上传任务不存在或已结束")
	case errors.Is(err, store.ErrInvalidPart):
		return httpx.Invalid("分片不存在，或分片标识与上传结果对不上")
	case errors.Is(err, store.ErrInvalidPartOrder):
		return httpx.Invalid("分片必须按编号从小到大排列")
	case errors.Is(err, store.ErrEntityTooSmall):
		return httpx.Invalid("除最后一片外，每个分片不能小于 5 MB")
	case errors.Is(err, store.ErrBadDigest), errors.Is(err, store.ErrContentSHA256Mismatch):
		return httpx.Invalid("文件内容与声明的校验值不一致")
	case errors.Is(err, store.ErrIncompleteBody):
		return httpx.Invalid("上传内容不完整，请重试")
	case errors.Is(err, store.ErrQuotaExceeded):
		// 带上数字，用户才知道差多少。
		var q *store.QuotaError
		if errors.As(err, &q) {
			return httpx.NewErrorf(http.StatusForbidden, "存储桶容量不足：已用 %s，配额 %s，这次还要多占 %s",
				sizeText(q.Used), sizeText(q.Quota), sizeText(q.Growth))
		}
		return httpx.Forbidden("存储桶已超出容量配额")
	case errors.Is(err, store.ErrDiskLow):
		return httpx.NewError(http.StatusInsufficientStorage, "本机磁盘剩余空间不足，暂停接收上传：清理出空间后重试")
	case errors.Is(err, store.ErrNameTaken):
		return httpx.NewError(http.StatusConflict, "名称已被占用")
	case errors.Is(err, store.ErrNotFound):
		return httpx.NotFound("记录不存在")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return httpx.NewError(http.StatusGatewayTimeout, "处理超时，请重试")
	case errors.Is(err, store.ErrUnavailable):
		// 这个分区的副本凑不够多数派（停了节点，或者节点之间断了）：等停掉的节点回来之前一直是这样。
		return httpx.NewError(http.StatusServiceUnavailable, "集群现在选不出主节点，读写都暂时不可用：等停掉的节点回来后重试")
	case errors.Is(err, store.ErrNotReady):
		return httpx.NewError(http.StatusServiceUnavailable, "集群还在启动，稍后重试")
	case errors.Is(err, store.ErrSplitting):
		return httpx.NewError(http.StatusServiceUnavailable, "这个桶的数据正在换分区，稍后重试")
	}
	return httpx.NewError(http.StatusInternalServerError, "服务内部错误")
}

// sizeText 把字节数写成 12.3MB 这种样子，单位与控制台前端保持一致。
func sizeText(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%.0f%s", v, units[i])
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.1f", v), "0"), ".") + units[i]
}
