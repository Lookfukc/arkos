package result

import (
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
)

// R 统一响应结构
type R struct {
	Code    int         `json:"code"`
	Data    interface{} `json:"data"`
	Msg     string      `json:"msg"`
	Details interface{} `json:"details,omitempty"` // 错误详情（如字段级校验错误），成功时省略
}

// PermissionError 权限错误类型，携带结构化权限信息
type PermissionError struct {
	Message        string `json:"message"`
	PermissionType uint8  `json:"permissionType"`
	NeedPassword   bool   `json:"needPassword"`
	NeedApproval   bool   `json:"needApproval"`
	Status         string `json:"status"`
}

func (e *PermissionError) Error() string {
	return e.Message
}

// BizError 业务错误类型
type BizError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *BizError) Error() string {
	return e.Message
}

// 预定义业务错误码
const (
	SUCCESS            = 200
	ERROR              = -1   // 通用失败
	BAD_REQUEST        = 400  // 参数错误
	NOTTOKEN           = 401  // 未登录 / token 失效
	FORBIDDEN          = 403  // 无权限
	NOT_FOUND          = 404  // 资源不存在
	TOO_MANY_REQUESTS  = 429  // 请求过多 / 限流
	INTERNAL_ERROR     = 500  // 服务器内部错误
	ILLEGAL_ACCESS     = 700  // 非法访问
	ACCOUNT_CANCELLING = 1001 // 账号注销中
	ACCOUNT_EXCEPTION  = 1002 // 账号异常
	ACCOUNT_FREEZE     = 1003 // 账号冻结
	SHARE_NOT_EXIST    = 1004 // 分享不存在或已过期
)

// 预定义业务错误
var (
	ErrAccountCancelling = &BizError{Code: ACCOUNT_CANCELLING, Message: "该用户正在注销中"}
	ErrAccountException  = &BizError{Code: ACCOUNT_EXCEPTION, Message: "用户账户异常"}
	ErrAccountFreeze     = &BizError{Code: ACCOUNT_FREEZE, Message: "账户已冻结，请联系管理员"}
)

// Result 基础响应
func Result(httpCode int, code int, data interface{}, msg string, c *gin.Context) {
	c.JSON(httpCode, R{
		Code:    code,
		Data:    data,
		Msg:     msg,
		Details: nil,
	})
}

// =========================================================
// 成功响应
// =========================================================

// Ok 成功，无数据
func Ok(c *gin.Context) {
	Result(http.StatusOK, SUCCESS, map[string]interface{}{}, "操作成功", c)
}

// OkMessage 成功，仅消息
func OkMessage(c *gin.Context, messages ...string) {
	message := "操作成功"
	if len(messages) > 0 && messages[0] != "" {
		message = messages[0]
	}
	Result(http.StatusOK, SUCCESS, map[string]interface{}{}, message, c)
}

// OkData 成功，带数据
func OkData(data interface{}, c *gin.Context) {
	Result(http.StatusOK, SUCCESS, data, "SUCCESS", c)
}

// OkResult 成功，带数据和消息
func OkResult(data interface{}, message string, c *gin.Context) {
	Result(http.StatusOK, SUCCESS, data, message, c)
}

// =========================================================
// 失败响应
// =========================================================

// Fail 通用失败（400）
func Fail(c *gin.Context) {
	Result(http.StatusBadRequest, ERROR, map[string]interface{}{}, "FAILED", c)
}

// FailWithMessage 通用业务失败（400）
func FailWithMessage(message string, c *gin.Context) {
	Result(http.StatusBadRequest, ERROR, map[string]interface{}{}, message, c)
}

// FailParamError 参数校验错误（400），details 携带字段级错误（如 validator 错误、map[string]string）
func FailParamError(c *gin.Context, msg string, details interface{}) {
	c.JSON(http.StatusOK, R{
		Code:    BAD_REQUEST,
		Data:    map[string]interface{}{},
		Msg:     msg,
		Details: details,
	})
}

// FailNotFound 资源不存在（404）
func FailNotFound(message string, c *gin.Context) {
	Result(http.StatusNotFound, NOT_FOUND, map[string]interface{}{}, message, c)
}

// FailNOTOKENMessage 未登录 / token 失效（401）
// 注：保留原函数名以兼容现有调用（auth_verify.go 等）
func FailNOTOKENMessage(message string, c *gin.Context) {
	Result(http.StatusUnauthorized, NOTTOKEN, map[string]interface{}{}, message, c)
}

// FailForbidden 无权限（403）
func FailForbidden(message string, c *gin.Context) {
	Result(http.StatusForbidden, FORBIDDEN, map[string]interface{}{}, message, c)
}

// FailPermission 权限错误（403），返回结构化权限信息（NeedPassword / NeedApproval 等）
func FailPermission(c *gin.Context, err *PermissionError) {
	c.JSON(http.StatusForbidden, R{
		Code: FORBIDDEN,
		Data: err,
		Msg:  err.Message,
	})
}

// FailIllegalAccess 非法访问（403）
func FailIllegalAccess(message string, c *gin.Context) {
	Result(http.StatusForbidden, ILLEGAL_ACCESS, map[string]interface{}{}, message, c)
}

// FailTooManyRequests 请求过多 / 限流（429）
func FailTooManyRequests(message string, c *gin.Context) {
	Result(http.StatusTooManyRequests, TOO_MANY_REQUESTS, map[string]interface{}{}, message, c)
}

// FailCodeMessage 服务器内部错误（500）
func FailCodeMessage(message string, c *gin.Context) {
	Result(http.StatusInternalServerError, INTERNAL_ERROR, map[string]interface{}{}, message, c)
}

// FailShareResult 分享不存在或已过期（404）
func FailShareResult(message string, c *gin.Context) {
	Result(http.StatusNotFound, SHARE_NOT_EXIST, map[string]interface{}{}, message, c)
}

// FailWithResult 失败并携带数据（400）
func FailWithResult(data interface{}, message string, c *gin.Context) {
	Result(http.StatusBadRequest, ERROR, data, message, c)
}

// FailBizError 业务错误响应（HTTP 200，前端按 code 判断业务结果）
func FailBizError(err *BizError, c *gin.Context) {
	Result(http.StatusOK, err.Code, map[string]interface{}{}, err.Message, c)
}

// =========================================================
// 其他
// =========================================================

// SSEData 将数据转换为 SSE 格式的 JSON 字符串
func SSEData(data interface{}) (string, error) {
	bytes, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	return string(bytes), nil
}
