package result

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
)

// ErrorDetail 自动从 error 提取的错误详情，作为 R.Details 的结构化载体。
type ErrorDetail struct {
	Type    string      `json:"type"`             // 错误类型：validation / biz / permission / raw
	Message string      `json:"message"`          // err.Error() 原文
	Fields  interface{} `json:"fields,omitempty"` // validator 字段级错误：map[字段]原因
	Extra   interface{} `json:"extra,omitempty"`  // 结构化附加信息（BizError / PermissionError 本体）
}

// ExtractError 从任意 error 自动扒出详情。
// 依次识别 validator 字段级校验错误、BizError、PermissionError，其余归为 raw。
// 注意：raw 类型会把 err.Error() 原文带出给前端，生产环境若担心泄露内部信息，应在上游对错误做包裹/脱敏。
func ExtractError(err error) *ErrorDetail {
	if err == nil {
		return nil
	}
	d := &ErrorDetail{Type: "raw", Message: err.Error()}

	// 1) validator 字段级校验错误 → 解析成 map[字段]原因
	var valErrs validator.ValidationErrors
	if errors.As(err, &valErrs) {
		d.Type = "validation"
		f := make(map[string]string, len(valErrs))
		for _, fe := range valErrs {
			f[fe.Field()] = fmt.Sprintf("字段 %s 不满足 %s 规则", fe.Field(), fe.Tag())
		}
		d.Fields = f
		return d
	}

	// 2) 业务错误
	var biz *BizError
	if errors.As(err, &biz) {
		d.Type = "biz"
		d.Extra = biz
		return d
	}

	// 3) 权限错误
	var pe *PermissionError
	if errors.As(err, &pe) {
		d.Type = "permission"
		d.Extra = pe
		return d
	}
	return d
}

// FailErr 失败并自动把 err 解析成 details（HTTP 400 / code=ERROR）。
// 调用方无需手写错误内容，真实错误链由 ExtractError 自动产出。
func FailErr(c *gin.Context, err error) {
	c.JSON(http.StatusBadRequest, R{
		Code:    ERROR,
		Data:    map[string]interface{}{},
		Msg:     "FAILED",
		Details: ExtractError(err),
	})
}
