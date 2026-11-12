package utils

import (
	"arkos/pkg/result"
	"fmt"
	"strconv"

	"github.com/gin-gonic/gin"
)

// =========================================================
// Struct 绑定（自动校验，失败自动响应 400 并带上错误详情）
// 调用约定：返回 ok=false 时已写入响应，调用方应直接 return。
// =========================================================

// BindJSON 绑定 JSON body 到 T 并校验
func BindJSON[T any](c *gin.Context) (*T, bool) {
	var req T
	if err := c.ShouldBindJSON(&req); err != nil {
		result.FailParamError(c, "参数错误", result.ExtractError(err))
		return nil, false
	}
	return &req, true
}

// BindQuery 绑定 query 参数到 T 并校验（struct 字段用 form tag）
func BindQuery[T any](c *gin.Context) (*T, bool) {
	var req T
	if err := c.ShouldBindQuery(&req); err != nil {
		result.FailParamError(c, "参数错误", result.ExtractError(err))
		return nil, false
	}
	return &req, true
}

// BindURI 绑定 path 参数到 T 并校验（struct 字段用 uri tag）
func BindURI[T any](c *gin.Context) (*T, bool) {
	var req T
	if err := c.ShouldBindUri(&req); err != nil {
		result.FailParamError(c, "参数错误", result.ExtractError(err))
		return nil, false
	}
	return &req, true
}

// =========================================================
// 单值绑定 —— Query
// =========================================================

// QueryString 从 query 取必填字符串
func QueryString(c *gin.Context, key string) (string, bool) {
	v := c.Query(key)
	if v == "" {
		result.FailParamError(c, fmt.Sprintf("缺少参数: %s", key), nil)
		return "", false
	}
	return v, true
}

// QueryInt 从 query 取必填 int
func QueryInt(c *gin.Context, key string) (int, bool) {
	v, ok := QueryString(c, key)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		result.FailParamError(c, fmt.Sprintf("参数 %s 必须是整数", key), nil)
		return 0, false
	}
	return n, true
}

// QueryInt64 从 query 取必填 int64
func QueryInt64(c *gin.Context, key string) (int64, bool) {
	v, ok := QueryString(c, key)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		result.FailParamError(c, fmt.Sprintf("参数 %s 必须是整数", key), nil)
		return 0, false
	}
	return n, true
}

// QueryUint64 从 query 取必填 uint64
func QueryUint64(c *gin.Context, key string) (uint64, bool) {
	v, ok := QueryString(c, key)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		result.FailParamError(c, fmt.Sprintf("参数 %s 必须是正整数", key), nil)
		return 0, false
	}
	return n, true
}

// =========================================================
// 单值绑定 —— Path Param
// =========================================================

// ParamString 从 path 取必填字符串
func ParamString(c *gin.Context, key string) (string, bool) {
	v := c.Param(key)
	if v == "" {
		result.FailParamError(c, fmt.Sprintf("缺少路径参数: %s", key), nil)
		return "", false
	}
	return v, true
}

// ParamInt 从 path 取必填 int
func ParamInt(c *gin.Context, key string) (int, bool) {
	v, ok := ParamString(c, key)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		result.FailParamError(c, fmt.Sprintf("路径参数 %s 必须是整数", key), nil)
		return 0, false
	}
	return n, true
}

// ParamInt64 从 path 取必填 int64
func ParamInt64(c *gin.Context, key string) (int64, bool) {
	v, ok := ParamString(c, key)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		result.FailParamError(c, fmt.Sprintf("路径参数 %s 必须是整数", key), nil)
		return 0, false
	}
	return n, true
}

// ParamUint64 从 path 取必填 uint64
func ParamUint64(c *gin.Context, key string) (uint64, bool) {
	v, ok := ParamString(c, key)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		result.FailParamError(c, fmt.Sprintf("路径参数 %s 必须是正整数", key), nil)
		return 0, false
	}
	return n, true
}

// FormUint64 从 multipart/form-data 字段取必填 uint64
func FormUint64(c *gin.Context, key string) (uint64, bool) {
	v := c.PostForm(key)
	if v == "" {
		result.FailParamError(c, fmt.Sprintf("缺少表单参数 %s", key), nil)
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		result.FailParamError(c, fmt.Sprintf("表单参数 %s 必须是正整数", key), nil)
		return 0, false
	}
	return n, true
}
