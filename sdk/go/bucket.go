package arkos

import (
	"context"
	"errors"
	"net/http"
)

// ErrPublicBucketNeedsAdmin 表示要创建公开读的存储桶，但 Options.AdminEndpoint 没有配置。
// 公开读只能通过管理口设置。
var ErrPublicBucketNeedsAdmin = errors.New("arkos: Options.AdminEndpoint is required to create a public-read bucket")

// EnsureBucketOptions 是 EnsureBucket 创建存储桶时使用的参数，零值表示私有存储桶。
type EnsureBucketOptions struct {
	// PublicRead 为 true 时创建的存储桶允许匿名读取，需要在 Options 里配置管理口。
	PublicRead bool
}

// BucketExists 报告存储桶是否存在。只有服务端明确回答「不存在」时才返回 false；
// 网络错误、没有权限等情况返回的 error 不为 nil，这时不能当作存储桶不存在。
//
// 配置了 Options.AdminEndpoint 时查询管理口，使用管理员账号；
// 否则查询数据口，使用密钥签名。
func (c *Client) BucketExists(ctx context.Context, bucket string) (bool, error) {
	if c.adminEndpoint != "" {
		err := c.adminCall(ctx, http.MethodGet, adminBucketPath(bucket), nil, true, nil)
		if adminStatusIs(err, http.StatusNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	resp, err := c.do(ctx, http.MethodHead, "/"+encodePath(bucket), nil, nil, nil, "")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	return bucketHeadResult(resp)
}

// EnsureBucket 确保存储桶存在：不存在时创建它并返回 true，已经存在时什么都不做并返回 false。
// 多个进程同时对同一个存储桶调用它，只会建出一个存储桶。
//
// 配置了 Options.AdminEndpoint 时通过管理口创建，可以创建公开读的存储桶；
// 否则通过数据口创建，密钥需要有管理存储桶的权限，建出来的是私有存储桶，
// 这时 EnsureBucketOptions.PublicRead 不能为 true。
func (c *Client) EnsureBucket(ctx context.Context, bucket string, opts ...EnsureBucketOptions) (bool, error) {
	var opt EnsureBucketOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	exists, err := c.BucketExists(ctx, bucket)
	if err != nil || exists {
		return false, err
	}
	if c.adminEndpoint != "" {
		err := c.createBucketAdmin(ctx, bucket, opt.PublicRead, 0)
		if adminStatusIs(err, http.StatusConflict) {
			return false, nil
		}
		return err == nil, err
	}
	if opt.PublicRead {
		return false, ErrPublicBucketNeedsAdmin
	}
	resp, err := c.do(ctx, http.MethodPut, "/"+encodePath(bucket), nil, nil, nil, "")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusConflict:
		return false, nil
	default:
		return false, checkResp(resp)
	}
}

// createBucketAdmin 通过管理口创建存储桶。存储桶已经存在时返回 Status 为 409 的 *AdminError。
func (c *Client) createBucketAdmin(ctx context.Context, bucket string, publicRead bool, quotaBytes int64) error {
	return c.adminCall(ctx, http.MethodPost, "/api/v1/buckets", map[string]any{
		"name":       bucket,
		"publicRead": publicRead,
		"quotaBytes": quotaBytes,
	}, true, nil)
}

func adminBucketPath(bucket string) string {
	return "/api/v1/buckets/" + awsEncode(bucket)
}

// adminStatusIs 报告 err 是不是 Status 等于 status 的 *AdminError。
func adminStatusIs(err error, status int) bool {
	var ae *AdminError
	return errors.As(err, &ae) && ae.Status == status
}

// bucketHeadResult 把数据口「查存储桶」的应答翻译成存在与否，调用方负责关闭 resp.Body。
func bucketHeadResult(resp *http.Response) (bool, error) {
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, checkResp(resp)
	}
}
