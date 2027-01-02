package s3

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/Lookfukc/arkos/internal/store"
)

// 集群选不出主节点时（见 store 的 errNoQuorum），不管错误是验签名时查密钥带出来的，还是读元数据带出来的，
// 回给客户端的都该是 503：SDK 看到 503 会隔一会儿重试，看到 500 InternalError 多半当成服务端出了问题。
func TestStoreErrorsAreTranslatedWhereverTheyComeFrom(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"集群暂时不可用", fmt.Errorf("根分区: %w", store.ErrUnavailable), http.StatusServiceUnavailable, "ServiceUnavailable"},
		{"桶正在换分区", fmt.Errorf("写元数据: %w", store.ErrSplitting), http.StatusServiceUnavailable, "SlowDown"},
		{"没有这个对象", fmt.Errorf("读元数据: %w", store.ErrNoSuchKey), http.StatusNotFound, "NoSuchKey"},
		{"存储引擎没给状态码的错误", errors.New("disk on fire"), http.StatusInternalServerError, "InternalError"},
	}
	for _, c := range cases {
		got := s3ErrorFor(c.err)
		if got.Status != c.wantStatus || got.Code != c.wantCode {
			t.Errorf("%s：回成了 %d %s，应该是 %d %s", c.name, got.Status, got.Code, c.wantStatus, c.wantCode)
		}
	}
}
