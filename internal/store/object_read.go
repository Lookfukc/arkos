package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"gitee.com/xie-fanlei/arkos/internal/model"
)

// ---- 数据怎么读 ----
//
// 内联的对象数据就在元数据记录里；进卷的按「卷 + 偏移 + 长度」去读。本机有这个卷就读本机，
// 没有就从卷的其它副本里读。每一段都核对校验值。

type part struct {
	run  model.Run // Vol 为空表示这一段是内联数据
	data []byte    // 这一段的数据：内联的常驻，进卷的读出来之后先留着
	off  int64     // 这一段在对象里的位置
	n    int64     // 这一段的长度
}

// ObjectData 是一个对象的数据：按顺序读，也可以跳着读（范围请求要用）。由调用方关闭。
type ObjectData struct {
	ctx   context.Context
	e     *Engine
	parts []part
	cur   int
	off   int64
	size  int64
	err   error
}

// GetObject 取对象的元数据和数据。对象不存在时返回 ErrNoSuchKey。
func (e *Engine) GetObject(ctx context.Context, bucket, key string) (Object, *ObjectData, error) {
	ctx = e.Barrier(ctx)
	o, runs, inline, ok, err := e.Meta.GetObject(ctx, bucket, key)
	if err != nil {
		return o, nil, err
	}
	if !ok {
		return o, nil, ErrNoSuchKey
	}
	d := &ObjectData{ctx: ctx, e: e, size: o.Size}
	if len(runs) == 0 {
		d.parts = []part{{data: inline, n: int64(len(inline))}}
		return o, d, nil
	}
	d.parts = make([]part, len(runs))
	var at int64
	for i, r := range runs {
		d.parts[i] = part{run: r, off: at, n: r.Len}
		at += r.Len
	}
	return o, d, nil
}

func (d *ObjectData) Size() int64 { return d.size }

// ReadErr 给出读到一半失败的原因（读到末尾不算）。
func (d *ObjectData) ReadErr() error {
	if d.err == nil || errors.Is(d.err, io.EOF) {
		return nil
	}
	return d.err
}

func (d *ObjectData) Close() error { return nil }

// Read 按顺序读。同一时刻只让一个协程读。
func (d *ObjectData) Read(p []byte) (int, error) {
	if d.err != nil {
		return 0, d.err
	}
	for d.cur < len(d.parts) {
		pt := &d.parts[d.cur]
		if pt.data == nil {
			if err := d.load(pt); err != nil {
				d.err = err
				return 0, err
			}
		}
		rel := d.off - pt.off
		if rel >= pt.n {
			if pt.run.Vol != "" {
				pt.data = nil // 走过的一段不再占内存
			}
			d.cur++
			continue
		}
		n := copy(p, pt.data[rel:])
		d.off += int64(n)
		return n, nil
	}
	d.err = io.EOF
	return 0, io.EOF
}

// Seek 按标准库的规矩移动读位置。
func (d *ObjectData) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = d.off + offset
	case io.SeekEnd:
		abs = d.size + offset
	default:
		return 0, os.ErrInvalid
	}
	if abs < 0 {
		return 0, os.ErrInvalid
	}
	d.off, d.err = abs, nil
	d.cur = 0
	for i := range d.parts {
		if abs < d.parts[i].off+d.parts[i].n {
			d.cur = i
			break
		}
		d.cur = i
	}
	return abs, nil
}

// load 把一段读出来（先试本机，再试别的副本）。
func (d *ObjectData) load(pt *part) error {
	others, err := d.e.volumeReplicas(d.ctx, pt.run.Vol)
	if err != nil {
		return fmt.Errorf("读对象数据失败: %w", err)
	}
	b, err := d.e.vols.Read(d.ctx, pt.run, others)
	if err != nil {
		return fmt.Errorf("读对象数据失败: %w", err)
	}
	pt.data = b
	return nil
}
