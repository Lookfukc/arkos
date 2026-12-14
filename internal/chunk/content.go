package chunk

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
)

// Layout 检查一份块清单是否规整：编号合法、从 0 开始首尾相接、除最后一块外都是满块、没有空块。
// 返回这份内容的总长度。元数据里记的清单都来自本机切出来的结果，应用日志时会再查一遍。
func Layout(specs []Spec) (int64, error) {
	var off int64
	for i, sp := range specs {
		if !ValidID(sp.ID) {
			return 0, fmt.Errorf("%w：第 %d 块的编号不合法", ErrLayout, i+1)
		}
		if sp.Offset != off {
			return 0, fmt.Errorf("%w：第 %d 块的偏移不对", ErrLayout, i+1)
		}
		if sp.Size <= 0 || sp.Size > MaxSize {
			return 0, fmt.Errorf("%w：第 %d 块的长度不对", ErrLayout, i+1)
		}
		if i < len(specs)-1 && sp.Size != MaxSize {
			return 0, fmt.Errorf("%w：第 %d 块没有写满", ErrLayout, i+1)
		}
		off += sp.Size
	}
	return off, nil
}

// ContentID 算一份内容的编号：把块清单（每块的编号、偏移、长度）按顺序拼起来做 SHA-256。
// 清单一样编号就一样，所以同一份数据重写得到的编号不变，元数据里只需要记一次这份清单。
func ContentID(specs []Spec) string {
	h := sha256.New()
	var num [8]byte
	for _, sp := range specs {
		_, _ = h.Write([]byte(sp.ID))
		binary.BigEndian.PutUint64(num[:], uint64(sp.Offset))
		_, _ = h.Write(num[:])
		binary.BigEndian.PutUint64(num[:], uint64(sp.Size))
		_, _ = h.Write(num[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ErrLayout 表示一份块清单不规整（编号、偏移或长度对不上）。这是预期内的错误，由调用方处理。
var ErrLayout = errors.New("块清单不规整")
