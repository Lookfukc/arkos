package store

import (
	"context"
	"crypto/md5" // ETag 是 S3 协议规定的 MD5，只用于完整性比对，不作安全用途
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// 分片上传的限制，与 S3 一致。
const (
	MinPartSize = 5 << 20 // 除最后一片外，每片至少 5 MiB
	MaxPartSize = 5 << 30 // 每片最多 5 GiB
	MaxParts    = 10000
)

func (e *Engine) uploadDir(id string) string {
	return filepath.Join(e.uploads, id)
}

func (e *Engine) partPath(uploadID string, n int) string {
	return filepath.Join(e.uploadDir(uploadID), strconv.Itoa(n))
}

// NewMultipartUpload 开始一次分片上传，返回上传 id。
func (e *Engine) NewMultipartUpload(ctx context.Context, bucket, key, contentType string, meta map[string]string) (string, error) {
	if _, err := e.Meta.GetBucket(ctx, bucket); err != nil {
		return "", err
	}
	id := newID()
	if err := os.Mkdir(e.uploadDir(id), 0o755); err != nil {
		return "", err
	}
	err := e.Meta.InsertUpload(ctx, Upload{ID: id, Bucket: bucket, Key: key, ContentType: contentType, Meta: meta, Initiated: now()})
	if err != nil {
		_ = os.RemoveAll(e.uploadDir(id))
		return "", err
	}
	return id, nil
}

// PutPart 写入一片。同一片号重复上传以最后一次为准。
func (e *Engine) PutPart(ctx context.Context, uploadID string, n int, r io.Reader, size int64, chk *Checksum) (Part, error) {
	if n < 1 || n > MaxParts {
		return Part{}, ErrInvalidArgument
	}
	if _, err := e.Meta.GetUpload(ctx, uploadID); err != nil {
		return Part{}, err
	}
	tmp, _, etag, written, err := e.spill(r, size, chk)
	if err != nil {
		return Part{}, err
	}
	dst := e.partPath(uploadID, n)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return Part{}, err
	}
	p := Part{UploadID: uploadID, PartNumber: n, Size: written, ETag: etag, LastModified: now()}
	if err := e.Meta.PutPart(ctx, p); err != nil {
		_ = os.Remove(dst)
		return Part{}, err
	}
	return p, nil
}

// ListParts 列出已上传的分片，按片号升序。
func (e *Engine) ListParts(ctx context.Context, uploadID string) ([]Part, error) {
	if _, err := e.Meta.GetUpload(ctx, uploadID); err != nil {
		return nil, err
	}
	return e.Meta.ListParts(ctx, uploadID)
}

// AbortMultipartUpload 放弃上传并清掉已传的分片；上传不存在时也返回成功。
func (e *Engine) AbortMultipartUpload(ctx context.Context, uploadID string) error {
	if isID(uploadID) {
		_ = os.RemoveAll(e.uploadDir(uploadID))
	}
	return e.Meta.AbortUpload(ctx, uploadID)
}

// CompleteMultipartUpload 按 numbers 给出的顺序把分片拼成一个对象。
// 片号必须严格递增、每片都已上传、除最后一片外都不少于 MinPartSize。
func (e *Engine) CompleteMultipartUpload(ctx context.Context, uploadID string, numbers []int) (Object, error) {
	u, err := e.Meta.GetUpload(ctx, uploadID)
	if err != nil {
		return Object{}, err
	}
	if len(numbers) == 0 {
		return Object{}, ErrInvalidPart
	}
	have, err := e.Meta.ListParts(ctx, uploadID)
	if err != nil {
		return Object{}, err
	}
	byNumber := make(map[int]Part, len(have))
	for _, p := range have {
		byNumber[p.PartNumber] = p
	}

	id := newID()
	tmp := filepath.Join(e.tmp, id)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return Object{}, err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()

	// S3 的多片 ETag：各片 ETag 的原始 16 字节拼起来再做一次 MD5，后缀 "-片数"。
	concat := md5.New()
	var size int64
	prev := 0
	for i, n := range numbers {
		p, ok := byNumber[n]
		switch {
		case n <= prev:
			err = ErrInvalidPartOrder
		case !ok:
			err = ErrInvalidPart
		case p.Size < MinPartSize && i < len(numbers)-1:
			err = ErrEntityTooSmall
		}
		if err != nil {
			break
		}
		// 拼接分片时顺手算出 S3 的多片 ETag：各片 ETag 的原始 16 字节拼起来再做一次 MD5。
		raw, derr := hex.DecodeString(p.ETag)
		if derr != nil || len(raw) != 16 {
			err = errors.New("分片 ETag 损坏: " + p.ETag)
			break
		}
		concat.Write(raw)
		err = appendFile(out, e.partPath(uploadID, n))
		if err != nil {
			break
		}
		size += p.Size
		prev = n
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Object{}, err
	}

	o := Object{
		ID: id, Bucket: u.Bucket, Key: u.Key, Size: size,
		ETag:         hex.EncodeToString(concat.Sum(nil)) + "-" + strconv.Itoa(len(numbers)),
		ContentType:  u.ContentType,
		Meta:         u.Meta,
		LastModified: now(),
	}
	if err = e.commitFile(tmp, id); err != nil {
		return Object{}, err
	}
	prevID, err := e.Meta.CommitUpload(ctx, uploadID, o)
	if err != nil {
		e.removeContent(id)
		return Object{}, err
	}
	_ = os.RemoveAll(e.uploadDir(uploadID))
	e.removeContent(prevID)
	return o, nil
}

func appendFile(w io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
