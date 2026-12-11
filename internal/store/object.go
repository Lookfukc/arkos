package store

import (
	"bytes"
	"context"
	"crypto/md5" // ETag 是 S3 协议规定的 MD5，只用于完整性比对，不作安全用途
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Checksum 是写入内容时可选的完整性校验：对应请求里的 Content-MD5 与 x-amz-content-sha256。
type Checksum struct {
	MD5    []byte // Content-MD5 头 base64 解码后的 16 字节
	SHA256 string // x-amz-content-sha256 头的明文十六进制（不是 UNSIGNED-PAYLOAD / STREAMING-*）
}

// PutObject 写入一个对象并登记元数据。size 是声明的内容长度，未知传 -1；
// o 里的 ContentType 与 Meta 会原样保存，读取时回传。
func (e *Engine) PutObject(ctx context.Context, bucket, key string, r io.Reader, size int64, o Object, chk *Checksum) (Object, error) {
	if _, err := e.Meta.GetBucket(ctx, bucket); err != nil {
		return o, err
	}
	tmp, id, etag, n, err := e.spill(r, size, chk)
	if err != nil {
		return o, err
	}
	o.ID, o.Bucket, o.Key, o.Size, o.ETag, o.LastModified = id, bucket, key, n, etag, now()
	if err := e.commitFile(tmp, id); err != nil {
		return o, err
	}
	prev, err := e.Meta.PutObject(ctx, o)
	if err != nil {
		e.removeContent(id)
		return o, err
	}
	e.removeContent(prev)
	return o, nil
}

// spill 把 r 写进 tmp 目录下的一个新文件，边写边算 MD5，写完按需校验。
func (e *Engine) spill(r io.Reader, size int64, chk *Checksum) (path, id, etag string, n int64, err error) {
	id = newID()
	path = filepath.Join(e.tmp, id)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", "", "", 0, err
	}
	defer func() {
		if err != nil {
			os.Remove(path)
		}
	}()

	h := md5.New()
	s256 := sha256.New()
	var w io.Writer = io.MultiWriter(f, h)
	if chk != nil && chk.SHA256 != "" {
		w = io.MultiWriter(f, h, s256)
	}
	n, err = io.Copy(w, r)
	if err == nil && size >= 0 && n != size {
		err = ErrIncompleteBody
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && chk != nil {
		if len(chk.MD5) > 0 && !bytes.Equal(chk.MD5, h.Sum(nil)) {
			err = ErrBadDigest
		}
		if err == nil && chk.SHA256 != "" && !strings.EqualFold(chk.SHA256, hex.EncodeToString(s256.Sum(nil))) {
			err = ErrContentSHA256Mismatch
		}
	}
	return path, id, hex.EncodeToString(h.Sum(nil)), n, err
}

// commitFile 把写完的临时文件挪进 objects/。之后的写入永远是「新文件 + 改名」，不存在就地修改。
func (e *Engine) commitFile(tmp, id string) error {
	dst := e.objectPath(id)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// removeContent 删掉一个内容文件；已不存在时静默返回。
func (e *Engine) removeContent(id string) {
	if id != "" {
		_ = os.Remove(e.objectPath(id))
	}
}

// GetObject 取对象元数据与只读文件句柄，调用方负责关闭文件。
func (e *Engine) GetObject(ctx context.Context, bucket, key string) (Object, *os.File, error) {
	o, err := e.Meta.GetObject(ctx, bucket, key)
	if err != nil {
		return o, nil, err
	}
	f, err := os.Open(e.objectPath(o.ID))
	if err != nil {
		if os.IsNotExist(err) {
			return o, nil, errors.New("对象内容文件缺失: " + o.ID)
		}
		return o, nil, err
	}
	return o, f, nil
}

// DeleteObject 删除对象；对象不存在时也返回成功（与 S3 一致）。
func (e *Engine) DeleteObject(ctx context.Context, bucket, key string) error {
	id, ok, err := e.Meta.DeleteObject(ctx, bucket, key)
	if err != nil {
		return err
	}
	if ok {
		e.removeContent(id)
	}
	return nil
}

// DeleteObjects 批量删除，返回实际删掉的个数。
func (e *Engine) DeleteObjects(ctx context.Context, bucket string, keys []string) (int, error) {
	n := 0
	for _, key := range keys {
		id, ok, err := e.Meta.DeleteObject(ctx, bucket, key)
		if err != nil {
			return n, err
		}
		if ok {
			e.removeContent(id)
			n++
		}
	}
	return n, nil
}

// DeletePrefix 递归删除某个前缀下的全部对象（控制台删「目录」用），返回删掉的个数。
func (e *Engine) DeletePrefix(ctx context.Context, bucket, prefix string) (int, error) {
	hi := prefixEnd(prefix)
	total := 0
	for {
		var batch []Object
		err := e.Meta.ScanObjects(ctx, bucket, prefix, true, hi, 500, func(o Object) error {
			batch = append(batch, o)
			return nil
		})
		if err != nil {
			return total, err
		}
		if len(batch) == 0 {
			return total, nil
		}
		for _, o := range batch {
			if err := e.DeleteObject(ctx, bucket, o.Key); err != nil {
				return total, err
			}
			total++
		}
	}
}

// CopyObject 复制对象。replace 非 nil 时用它的 ContentType 与 Meta 替换原值，否则沿用源对象。
func (e *Engine) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, replace *Object) (Object, error) {
	src, err := e.Meta.GetObject(ctx, srcBucket, srcKey)
	if err != nil {
		return Object{}, err
	}
	if _, err := e.Meta.GetBucket(ctx, dstBucket); err != nil {
		return Object{}, err
	}
	o := Object{
		ID: newID(), Bucket: dstBucket, Key: dstKey, Size: src.Size, ETag: src.ETag,
		ContentType: src.ContentType, Meta: src.Meta, LastModified: now(),
	}
	if replace != nil {
		o.ContentType, o.Meta = replace.ContentType, replace.Meta
	}
	// 同一个对象原地「复制」只是改元数据，内容文件不动。
	if !(src.Bucket == dstBucket && src.Key == dstKey) {
		if err := e.linkOrCopy(src.ID, o.ID); err != nil {
			return Object{}, err
		}
	} else {
		o.ID = src.ID
	}
	prev, err := e.Meta.PutObject(ctx, o)
	if err != nil {
		if o.ID != src.ID {
			e.removeContent(o.ID)
		}
		return Object{}, err
	}
	if prev != o.ID {
		e.removeContent(prev)
	}
	return o, nil
}

// linkOrCopy 让 dstID 指向与 srcID 相同的内容：能硬链接就硬链接（不占额外空间），
// 文件系统不支持时退化为逐字节复制。两者都不会产生就地修改，硬链接是安全的。
func (e *Engine) linkOrCopy(srcID, dstID string) error {
	src, dst := e.objectPath(srcID), e.objectPath(dstID)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}
