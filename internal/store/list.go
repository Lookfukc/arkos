package store

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
)

// ListResult 是一次列举的结果。Prefixes 是按分隔符合并出来的「目录」（以分隔符结尾）。
type ListResult struct {
	Objects   []Object
	Prefixes  []string
	Truncated bool
	NextToken string
}

// listCursor 记录扫描位置：key 之后的条目，inclusive 为真时从 key 自身算起。
type listCursor struct {
	key       string
	inclusive bool
}

// 列举游标的编码：1 个标志字节（o=不含，i=含）+ 键本身。
func encodeCursor(c listCursor) string {
	flag := "o"
	if c.inclusive {
		flag = "i"
	}
	return base64.RawURLEncoding.EncodeToString([]byte(flag + c.key))
}

func decodeCursor(s string) (listCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) == 0 {
		return listCursor{}, ErrInvalidArgument
	}
	c := listCursor{key: string(raw[1:])}
	switch raw[0] {
	case 'o':
	case 'i':
		c.inclusive = true
	default:
		return listCursor{}, ErrInvalidArgument
	}
	return c, nil
}

const scanBatch = 1000

var errStopScan = errors.New("stop scan")

// scanRange 从游标处扫至多 limit 个键交给 fn。hi 为空表示前缀的区间没有可表达的上界
// （前缀以 0xFF 字节结尾），这时逐个比对前缀，越界即停。fn 返回 errStopScan 时提前结束且不算错误。
func (e *Engine) scanRange(ctx context.Context, bucket string, cur listCursor, hi, prefix string, limit int, fn func(Object) error) error {
	lo, incl := cur.key, cur.inclusive
	if lo == "" {
		incl = true
	}
	objs, err := e.Meta.ListObjects(ctx, bucket, lo, incl, hi, limit)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if hi == "" && !strings.HasPrefix(o.Key, prefix) {
			break
		}
		if err := fn(o); err != nil {
			if errors.Is(err, errStopScan) {
				return nil
			}
			return err
		}
	}
	return nil
}

// ListObjects 按键序列举一个桶（S3 ListObjectsV1/V2 与管理口文件列表共用）。
//
//	prefix     只列以它开头的键
//	delimiter  非空时，键在 prefix 之后第一次出现它的位置把后续内容折成一个「目录」
//	after      只列严格大于它的键（start-after），只影响第一页
//	token      上一页给出的 NextToken
//	maxKeys    本页最多返回的条目数（对象与目录合计）
//
// 结果满一页时，只有后面确实还有条目才置 Truncated。
func (e *Engine) ListObjects(ctx context.Context, bucket, prefix, delimiter, after, token string, maxKeys int) (*ListResult, error) {
	res := &ListResult{}
	if _, err := e.Meta.GetBucket(ctx, bucket); err != nil {
		return nil, err
	}
	if maxKeys <= 0 {
		return res, nil
	}
	cur := listCursor{key: prefix, inclusive: true}
	if token != "" {
		var err error
		if cur, err = decodeCursor(token); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(cur.key, prefix) {
			return nil, ErrInvalidArgument
		}
	}
	hi := prefixEnd(prefix)
	full := func() bool { return len(res.Objects)+len(res.Prefixes) >= maxKeys }
	// beyond 非空表示已经折出一个目录：落在它之前的键都属于那个目录，跳过不数。
	beyond := ""

scan:
	for {
		skipAfter := after
		scanned, exhausted := 0, false
		err := e.scanRange(ctx, bucket, cur, hi, prefix, scanBatch, func(o Object) error {
			if full() {
				return errStopScan
			}
			scanned++
			// start-after：越过它之后不再比较。比的是「条目」——折出来的目录也算一个条目，
			// 否则上一页已经回过的目录，这一页会再回一遍。
			if skipAfter != "" {
				if cp := commonPrefix(o.Key, prefix, delimiter); cp != "" && cp <= skipAfter {
					end := prefixEnd(cp)
					if end == "" {
						exhausted = true
						return errStopScan
					}
					cur = listCursor{key: end}
					return nil
				}
				if o.Key <= skipAfter {
					cur = listCursor{key: o.Key}
					return nil
				}
				skipAfter = ""
			}
			if beyond != "" && o.Key < beyond {
				return nil
			}
			beyond = ""
			if cp := commonPrefix(o.Key, prefix, delimiter); cp != "" {
				res.Prefixes = append(res.Prefixes, cp)
				end := prefixEnd(cp)
				if end == "" {
					exhausted = true
					return errStopScan
				}
				// 游标直接跳到这个目录之后，目录里剩下的键不用数。
				cur, beyond = listCursor{key: end}, end
				return nil
			}
			res.Objects = append(res.Objects, o)
			cur = listCursor{key: o.Key}
			return nil
		})
		if err != nil {
			return nil, err
		}
		switch {
		case exhausted:
			return res, nil // 折叠出一个目录后区间就到头了
		case full():
			break scan // 本页凑满，去探测后面还有没有
		case scanned < scanBatch:
			return res, nil // 扫到了区间末尾
		}
		// 这一批扫满了但本页还没凑满（都被 start-after 跳过或折进了目录），接着扫。
	}

	// 本页已满：从游标处再看一眼，确有下一条才标记截断。
	more := false
	err := e.scanRange(ctx, bucket, cur, hi, prefix, 1, func(Object) error {
		more = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Truncated = more
	res.NextToken = encodeCursor(cur)
	return res, nil
}

// commonPrefix 返回 key 折叠出的目录（从桶根算起、含分隔符）；不折叠时返回空串。
func commonPrefix(key, prefix, delimiter string) string {
	if delimiter == "" || !strings.HasPrefix(key, prefix) {
		return ""
	}
	rest := key[len(prefix):]
	i := strings.Index(rest, delimiter)
	if i < 0 {
		return ""
	}
	return key[:len(prefix)+i+len(delimiter)]
}
