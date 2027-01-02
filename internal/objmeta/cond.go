package objmeta

import (
	"strings"

	"github.com/Lookfukc/arkos/internal/model"
)

// WriteCond 是条件写入的条件：请求里 If-Match 和 If-None-Match 两个头的原样内容。
// 条件在应用命令的时候判断，和写入在同一个事务里，所以条件不成立就一定什么都没写；
// 多个写入同时带着「这个位置必须没有对象」的条件来，只有一个能成功。
type WriteCond struct {
	// IfMatch 非空：这个位置上要有对象，并且它的 ETag 在列表里（"*" 只要求有对象）。
	IfMatch string `json:"im,omitempty"`
	// IfNoneMatch 非空：这个位置上没有对象，或者它的 ETag 不在列表里（"*" 要求没有对象）。
	IfNoneMatch string `json:"in,omitempty"`
}

// CheckWriteCond 按条件核对这个位置上现在的对象。cur.Key 为空表示这里还没有对象。
// 条件不成立回 model.ErrPreconditionFailed；If-None-Match 是 "*" 而这里已经有对象时回 model.ErrConditionalRequestConflict。
func CheckWriteCond(c WriteCond, cur model.Object) error {
	exists := cur.Key != ""
	if c.IfMatch != "" && !(exists && etagListHas(c.IfMatch, cur.ETag)) {
		return model.ErrPreconditionFailed
	}
	switch {
	case c.IfNoneMatch == "":
	case strings.TrimSpace(c.IfNoneMatch) == "*":
		if exists {
			return model.ErrConditionalRequestConflict
		}
	case exists && etagListHas(c.IfNoneMatch, cur.ETag):
		return model.ErrPreconditionFailed
	}
	return nil
}

// etagListHas 判断逗号分隔的 ETag 列表里有没有这个 ETag。每一项可以带引号，也可以带 W/ 前缀；"*" 表示任意一个。
// 对象的 ETag 存的是不带引号的值。
func etagListHas(list, etag string) bool {
	for _, part := range strings.Split(list, ",") {
		part = strings.Trim(strings.TrimSpace(part), `"`)
		if len(part) > 1 && part[0] == 'W' && part[1] == '/' {
			part = strings.Trim(part[2:], `"`)
		}
		if part != "" && (part == "*" || part == etag) {
			return true
		}
	}
	return false
}
