package model

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Command 是提交给一个分区的一条日志：操作码 + 提议时间 + 头 + 数据。
//
//   - Op  操作码。每个状态机有自己的号段（根分区从 OpRootBase 起，对象分区从 OpObjectBase 起）。
//   - At  提议这条命令的时间。状态机里的「现在」一律用它，同一份日志在每个节点上算出的结果才一样。
//   - Head 头：小段 JSON（对象元数据、分片清单这类），批量时每条命令的头会读进内存。
//   - Data 数据：不解释的字节。内联对象的数据放这里，应用时直接写进引擎，不做任何解析。
type Command struct {
	Op   uint32
	At   time.Time
	Head []byte
	Data []byte
}

// 通用的操作码。各状态机自己的操作码从各自的号段里编号，互不相交。
const (
	OpNoop  uint32 = 0 // 什么也不做：推高日志位置、探测领头节点
	OpBatch uint32 = 1 // 一批命令：Head 里是若干条完整命令，按顺序逐条应用
)

const (
	OpRootBase   uint32 = 16   // 根分区的操作码从这里开始
	OpObjectBase uint32 = 1024 // 对象分区的操作码从这里开始
)

// MaxHead 是一条命令的头允许的最大长度。头的长度决定批量时占多少内存，所以要有上限。
const MaxHead = 256 << 10

var ErrMalformed = errors.New("command: malformed")

// Encode 把命令编成一串字节：[操作码][提议时间][头长度][头][数据]。数据有多长不用记：剩下的都是它。
// 提议时间只到微秒：time.Time 的 JSON 和纳秒计数在不同机器上可能有出入，取微秒足够，也省几个字节。
func (c *Command) Encode() []byte {
	var lead [binary.MaxVarintLen64 * 3]byte
	n := binary.PutUvarint(lead[:], uint64(c.Op))
	n += binary.PutUvarint(lead[n:], uint64(c.At.UnixMicro()))
	n += binary.PutUvarint(lead[n:], uint64(len(c.Head)))
	out := make([]byte, 0, n+len(c.Head)+len(c.Data))
	out = append(out, lead[:n]...)
	out = append(out, c.Head...)
	out = append(out, c.Data...)
	return out
}

// DecodeCommand 解开一条命令，返回它和剩下的字节。切出来的片段都指向 buf，buf 在命令用完之前不能被改写。
func DecodeCommand(buf []byte) (c Command, rest []byte, err error) {
	if len(buf) < 3 {
		return Command{}, nil, ErrMalformed
	}
	op, n := binary.Uvarint(buf)
	if n <= 0 || op >= 1<<32-1 {
		return Command{}, nil, ErrMalformed
	}
	buf = buf[n:]
	us, n := binary.Uvarint(buf)
	if n <= 0 || us > 1<<53 {
		return Command{}, nil, ErrMalformed
	}
	buf = buf[n:]
	hl, n := binary.Uvarint(buf)
	if n <= 0 || hl > uint64(len(buf)-n) || hl > MaxHead {
		return Command{}, nil, ErrMalformed
	}
	buf = buf[n:]
	return Command{Op: uint32(op), At: time.UnixMicro(int64(us)), Head: buf[:hl], Data: buf[hl:]}, buf[hl:], nil
}

// HeadJSON 把头解释成 JSON。
func (c *Command) HeadJSON(v any) error {
	if len(c.Head) == 0 {
		return nil
	}
	if err := json.Unmarshal(c.Head, v); err != nil {
		return fmt.Errorf("操作 %d 的头解析不了: %w", c.Op, err)
	}
	return nil
}

// EncodeBatch 把若干条命令（各自的完整编码）合成一条 OpBatch 的头：[条数][长度][命令]…
func EncodeBatch(cmds [][]byte) []byte {
	size := binary.MaxVarintLen32
	for _, c := range cmds {
		size += binary.MaxVarintLen32 + len(c)
	}
	out := make([]byte, 0, size)
	out = AppendUvarint(out, uint64(len(cmds)))
	for _, c := range cmds {
		out = AppendUvarint(out, uint64(len(c)))
		out = append(out, c...)
	}
	return out
}

// DecodeBatch 解出 OpBatch 的头，得到每条命令的字节。命令本身在这里不解开：应用时逐条解。
func DecodeBatch(head []byte) ([][]byte, error) {
	n, k := binary.Uvarint(head)
	if k <= 0 || n == 0 || n > uint64(len(head)) {
		return nil, ErrMalformed
	}
	head = head[k:]
	out := make([][]byte, 0, n)
	for i := uint64(0); i < n; i++ {
		l, k := binary.Uvarint(head)
		if k <= 0 || l > uint64(len(head)-k) {
			return nil, ErrMalformed
		}
		head = head[k:]
		out = append(out, head[:l])
		head = head[l:]
	}
	if len(head) != 0 {
		return nil, ErrMalformed
	}
	return out, nil
}

// AppendUvarint 在 dst 末尾追加一个变长整数。
func AppendUvarint(dst []byte, v uint64) []byte {
	var b [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(b[:], v)
	return append(dst, b[:n]...)
}

// IdKey 把一个编号编成 8 字节大端的定长键。定长才能直接拼在别的键后面。
func IdKey(id uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], id)
	return b[:]
}

// PutId 在 dst 末尾追加一个 8 字节大端的编号。
func PutId(dst []byte, id uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], id)
	return append(dst, b[:]...)
}

// IdFrom 取出 s 开头的 8 字节大端编号；不够长返回 false。
func IdFrom(s []byte) (uint64, bool) {
	if len(s) < 8 {
		return 0, false
	}
	return binary.BigEndian.Uint64(s), true
}

// MakeCommand 用一个 JSON 头和一段数据拼一条命令，时间取现在。
func MakeCommand(op uint32, head any, data []byte) (Command, error) {
	return MakeCommandAt(op, head, data, time.Now())
}

// MakeCommandAt 同 MakeCommand，时间由调用方定（重试同一条命令时沿用第一次的时间）。
func MakeCommandAt(op uint32, head any, data []byte, at time.Time) (Command, error) {
	c := Command{Op: op, At: at.Truncate(time.Microsecond), Data: data}
	if head != nil {
		b, err := json.Marshal(head)
		if err != nil {
			return Command{}, err
		}
		if len(b) > MaxHead {
			return Command{}, fmt.Errorf("操作 %d 的头有 %d 字节，超过了上限 %d", op, len(b), MaxHead)
		}
		c.Head = b
	}
	return c, nil
}
