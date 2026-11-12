package common

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

/**
  调用方式：
  // 调第三方，如高德天气
  var resp amapWeatherResp
  err := common.SendJSON(ctx, common.HTTPRequest{
        URL:     "https://restapi.amap.com/v3/weather/weatherInfo",
        Query:   url.Values{"key": {cfg.Key}, "city": {adcode}},
        Timeout: 5 * time.Second,
  }, &resp)

  // 调微服务开放接口
  page, err := common.SendOpenAPI[ProductPage](ctx, common.HTTPRequest{
        URL:     cfg.BaseURL + "/api/v1/open/product/list",
        Query:   url.Values{"page": {"1"}, "pageSize": {"20"}},
        Headers: map[string]string{"apikey": cfg.APIKey},
  })
*/

// httpMaxBodyBytes 单次响应最大读取字节数
const httpMaxBodyBytes = 10 << 20

// httpClient 共享连接池，外部接口调用统一复用，整体超时 10 秒兜底
var httpClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	},
}

// HTTPRequest 外部接口请求参数
type HTTPRequest struct {
	Method  string            // http方法，空默认为GET
	URL     string            // 完整请求地址
	Query   url.Values        // 查询参数，非空追加到地址后
	Body    any               // 请求体，io.Reader 直传，其余类型json序列化
	Headers map[string]string // 附加请求头，凭证与特殊头在这里注入
	Timeout time.Duration     // 单次请求超时，0 用默认 10 秒
}

// HTTPResponse 外部接口响应
type HTTPResponse struct {
	StatusCode int    // 响应状态码
	Body       []byte // 响应体
}

// OpenAPIResult 微服务开放接口统一响应包络
type OpenAPIResult struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// Send 发送请求读回响应，不做状态码与内容解析
func Send(ctx context.Context, r HTTPRequest) (*HTTPResponse, error) {
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}

	target := r.URL
	if len(r.Query) > 0 {
		target += "?" + r.Query.Encode()
	}

	var reader io.Reader
	if r.Body != nil {
		if rd, ok := r.Body.(io.Reader); ok {
			reader = rd
		} else {
			data, err := json.Marshal(r.Body)
			if err != nil {
				return nil, fmt.Errorf("请求体序列化失败: %w", err)
			}
			reader = bytes.NewReader(data)
		}
	}
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	if reader != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, httpMaxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}
	return &HTTPResponse{
		StatusCode: resp.StatusCode,
		Body:       body,
	}, nil
}

// SendJSON 发送请求并把响应体解析到 out，状态码非 2xx 返回错误
func SendJSON(ctx context.Context, r HTTPRequest, out any) error {
	resp, err := Send(ctx, r)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("请求失败 status=%d body=%s", resp.StatusCode, httpErrBody(resp.Body))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(resp.Body, out)
}

// httpErrBody 错误信息里带的响应体片段，超长截断
func httpErrBody(body []byte) string {
	if len(body) > 512 {
		return string(body[:512]) + "..."
	}
	return string(body)
}

// SendOpenAPI 调用带 code/msg/data 包络的开放接口，业务码非 200 返回错误
func SendOpenAPI[T any](ctx context.Context, r HTTPRequest) (*T, error) {
	var env OpenAPIResult
	if err := SendJSON(ctx, r, &env); err != nil {
		return nil, err
	}
	if env.Code != 200 {
		return nil, fmt.Errorf("开放接口业务失败 code=%d msg=%s", env.Code, env.Msg)
	}
	if env.Data == nil {
		return nil, nil
	}
	var data T
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, fmt.Errorf("开放接口响应解析失败: %w", err)
	}
	return &data, nil
}
