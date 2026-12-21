// Package httpx 是管理接口（控制台）的通用约定：统一响应体、分页参数、业务错误。
// 响应体固定为 { code, data, msg }：code 为 200 表示成功，其余同时作为 HTTP 状态码。
package httpx

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"

	"github.com/gin-gonic/gin"
)

// R 是统一响应体。
type R struct {
	Code    int    `json:"code"`
	Data    any    `json:"data"`
	Msg     string `json:"msg"`
	Details any    `json:"details,omitempty"`
}

// Error 是业务错误：Status 既是 HTTP 状态码，也是响应体里的 code。
type Error struct {
	Status  int
	Msg     string
	Details any
	// 带参数的文案（NewErrorf 生成）：key 是查英文表的格式串，args 是填进去的参数。
	key  string
	args []any
}

func (e *Error) Error() string { return e.Msg }

func NewError(status int, msg string) *Error { return &Error{Status: status, Msg: msg} }

func Invalid(msg string) *Error      { return NewError(http.StatusBadRequest, msg) }
func Unauthorized(msg string) *Error { return NewError(http.StatusUnauthorized, msg) }
func Forbidden(msg string) *Error    { return NewError(http.StatusForbidden, msg) }
func NotFound(msg string) *Error     { return NewError(http.StatusNotFound, msg) }

// Internal 把任意错误包成 500，详细原因放 details。
func Internal(err error) *Error {
	return &Error{Status: http.StatusInternalServerError, Msg: "服务内部错误", Details: err.Error()}
}

// AsError 把任意错误规范成 *Error；带 context.Canceled 的视为客户端断开，按 499 处理。
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Internal(err)
}

// OK 输出成功响应。列表为空时输出 []，不输出 null。
func OK(c *gin.Context, data any) {
	c.JSON(http.StatusOK, R{Code: http.StatusOK, Data: nonNil(data), Msg: Translate(Lang(c), "操作成功")})
}

// nonNil 把 nil 切片换成同类型的空切片：最外层的切片，以及结构体各个字段上的切片
// （分页响应的 rows 就是这样放的）。data 本身是 nil 的照旧输出 null。
func nonNil(data any) any {
	v := reflect.ValueOf(data)
	switch v.Kind() {
	case reflect.Slice:
		if v.IsNil() {
			return reflect.MakeSlice(v.Type(), 0, 0).Interface()
		}
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := 0; i < out.NumField(); i++ {
			if f := out.Field(i); f.CanSet() {
				out.Field(i).Set(emptyIfNil(f))
			}
		}
		return out.Interface()
	}
	return data
}

// emptyIfNil 返回 f 的值；是 nil 切片（直接放的，或者放在 any 里的）就换成空切片。
func emptyIfNil(f reflect.Value) reflect.Value {
	if f.Kind() == reflect.Interface {
		if f.IsNil() {
			return f
		}
		f = f.Elem()
	}
	if f.Kind() == reflect.Slice && f.IsNil() {
		return reflect.MakeSlice(f.Type(), 0, 0)
	}
	return f
}

// Fail 输出失败响应并终止后续处理。文案按请求的语言给出（见 i18n.go）。
func Fail(c *gin.Context, err error) {
	e := AsError(err)
	c.AbortWithStatusJSON(e.Status, R{Code: e.Status, Msg: e.text(Lang(c)), Details: e.Details})
}

// text 返回按语言渲染后的文案：带参数的先翻译格式串再填参数，其余整句查表。
func (e *Error) text(lang string) string {
	if lang == langEn && e.key != "" {
		if format, ok := enMessages[e.key]; ok {
			return fmt.Sprintf(format, e.args...)
		}
	}
	return Translate(lang, e.Msg)
}

// PageVO 是分页响应。
type PageVO struct {
	Total int64 `json:"total"`
	Pages int64 `json:"pages"`
	Rows  any   `json:"rows"`
}

// NewPage 由总数、每页条数与当前页数据组装分页响应。rows 为空时输出 []。
func NewPage(total int64, pageSize int, rows any) PageVO {
	pages := int64(0)
	if pageSize > 0 {
		pages = (total + int64(pageSize) - 1) / int64(pageSize)
	}
	if v := reflect.ValueOf(rows); rows == nil || (v.Kind() == reflect.Slice && v.IsNil()) {
		rows = []any{}
	}
	return PageVO{Total: total, Pages: pages, Rows: rows}
}

// PageParams 读取 page / pageSize 查询参数（page 从 1 起，pageSize 1–500，默认 10）。
func PageParams(c *gin.Context) (page, pageSize int) {
	page = clamp(atoi(c.Query("page"), 1), 1, 1<<30)
	pageSize = clamp(atoi(c.Query("pageSize"), 10), 1, 500)
	return page, pageSize
}

// Offset 是分页查询的偏移量。
func Offset(page, pageSize int) int { return (page - 1) * pageSize }

func atoi(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func clamp(n, lo, hi int) int {
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}
