package common

import "time"

// =========================================================
// 分页：请求 PageDTO / 返回 PageVO / 组装与构造函数
// DB 查询走 InitDefaultValue + AssemblePageVO，
// 内存全量数据分页走 Paginate，构造走 NewPageVO
// =========================================================

// PageDTO 分页请求参数
type PageDTO struct {
	Page     int `form:"page" json:"page" example:"1"`
	PageSize int `form:"pageSize" json:"pageSize" example:"20"`
	Limit    int
	Offset   int
}

// PageVO 分页返回参数
type PageVO struct {
	Total int64 `json:"total" example:"100"`
	Pages int64 `json:"pages" example:"1"`
	Rows  any   `json:"rows" example:"{}"`
}

// InitDefaultValue 初始化默认值并计算 Limit 与 Offset
func (req *PageDTO) InitDefaultValue() {
	if req.Page == 0 {
		req.Page = 1
	}
	if req.PageSize == 0 {
		req.PageSize = 20
	}

	req.Limit = req.PageSize
	req.Offset = req.PageSize * (req.Page - 1)
}

// AssemblePageVO 由查询结果组装分页返回，总页数向上取整
// 所有分页 DTO 都内嵌 PageDTO，调用方式 q.AssemblePageVO(total, rows)
func (q *PageDTO) AssemblePageVO(total int64, rows any) *PageVO {
	pages := int64(0)
	if q.PageSize > 0 {
		pages = (total + int64(q.PageSize) - 1) / int64(q.PageSize)
	}
	return &PageVO{Total: total, Pages: pages, Rows: rows}
}

// NewPageVO 由总数、页码、页大小与数据行构建分页结果
// PageConverter 的 Build 底层使用，services 层优先用 AssemblePageVO
func NewPageVO(total int64, page, pageSize int, data interface{}) *PageVO {
	pages := 0
	if pageSize > 0 {
		pages = int((total + int64(pageSize) - 1) / int64(pageSize))
	}

	return &PageVO{
		Total: total,
		Pages: int64(pages),
		Rows:  data,
	}
}

// Paginate 泛型内存分页，对全量切片按页切片
// 适用于数据不在数据库、全量已在内存的场景，如第三方接口返回或内存缓存列表
func Paginate[T any](items []T, page, pageSize int) *PageVO {
	total := len(items)
	start := (page - 1) * pageSize
	end := start + pageSize

	if start > total {
		start = total
	}

	if end > total {
		end = total
	}

	var slicedData []T
	if start < total {
		slicedData = items[start:end]
	} else {
		slicedData = []T{}
	}
	pages := 0
	if pageSize > 0 {
		pages = (total + pageSize - 1) / pageSize
	}
	return &PageVO{
		Total: int64(total),
		Pages: int64(pages),
		Rows:  slicedData,
	}
}

// EmptyPageResult 通用空结果返回并写入短时缓存
// cacheFunc 传 Redis 写入函数，空结果缓存 5 秒防止缓存穿透
func EmptyPageResult(key string, cacheFunc func(string, any, time.Duration) error) *PageVO {
	emptyVO := &PageVO{
		Total: 0,
		Pages: 0,
		Rows:  []any{},
	}

	if cacheFunc != nil && key != "" {
		_ = cacheFunc(key, emptyVO, 5*time.Second)
	}

	return emptyVO
}
