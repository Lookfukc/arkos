package store

import (
	"context"
	"crypto/md5" // ETag 是 S3 协议规定的 MD5，只用于完整性比对，不作安全用途
	"encoding/hex"
	"errors"
	"io"
	"strconv"
)

// 分片上传的限制，与 S3 一致。
const (
	MinPartSize = 5 << 20 // 除最后一片外，每片至少 5 MiB
	MaxPartSize = 5 << 30 // 每片最多 5 GiB
	MaxParts    = 10000
)

// NewMultipartUpload 开始一次分片上传，返回上传 id。
func (e *Engine) NewMultipartUpload(ctx context.Context, bucket, key, contentType string, meta map[string]string) (string, error) {
	if _, err := e.Meta.GetBucket(ctx, bucket); err != nil {
		return "", err
	}
	id := newID()
	err := e.Meta.InsertUpload(ctx, Upload{ID: id, Bucket: bucket, Key: key, ContentType: contentType, Meta: meta, Initiated: now()})
	return id, err
}

// PutPart 写入一片。同一片号重复上传以最后一次为准；被换下来的那一片没人引用了，稍后清掉。
func (e *Engine) PutPart(ctx context.Context, uploadID string, n int, r io.Reader, size int64, chk *Checksum) (Part, error) {
	ctx = e.alignOnce(ctx)
	if n < 1 || n > MaxParts {
		return Part{}, ErrInvalidArgument
	}
	if _, err := e.Meta.GetUpload(ctx, uploadID); err != nil {
		return Part{}, err
	}
	res, err := e.receive(ctx, r, size, chk)
	if err != nil {
		return Part{}, err
	}
	p := Part{UploadID: uploadID, PartNumber: n, Size: res.Size, ETag: hex.EncodeToString(res.MD5), LastModified: now()}
	if p.ContentID, err = ContentID(specsOf(res)); err != nil {
		drop(res)
		return Part{}, err
	}
	err = e.commitContent(ctx, res, func(c NewContent) error {
		freed, err := e.Meta.PutPart(ctx, p, c)
		e.enqueueFree(freed)
		return err
	})
	if err != nil {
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

// AbortMultipartUpload 放弃上传；已经传上去的分片数据没人引用了，稍后清掉。上传不存在时也返回成功。
func (e *Engine) AbortMultipartUpload(ctx context.Context, uploadID string) error {
	freed, err := e.Meta.AbortUpload(ctx, uploadID)
	e.enqueueFree(freed)
	return err
}

// CompleteMultipartUpload 按 numbers 给出的顺序把分片拼成一个对象。
// 片号必须严格递增、每片都已上传、除最后一片外都不少于 MinPartSize。
// 拼接不搬数据：只是把各片的块清单按顺序接成这个对象的块清单。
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

	ids := make([]string, 0, len(numbers))
	concat := md5.New()
	var size int64
	prev := 0
	for i, n := range numbers {
		p, ok := byNumber[n]
		switch {
		case n <= prev:
			err = ErrInvalidPartOrder
		case !ok || p.ContentID == "":
			err = ErrInvalidPart
		case p.Size < MinPartSize && i < len(numbers)-1:
			err = ErrEntityTooSmall
		}
		if err != nil {
			return Object{}, err
		}
		refs, err := e.Meta.ContentRef(ctx, p.ContentID, e.id)
		if err != nil || len(refs) == 0 {
			return Object{}, ErrInvalidPart
		}
		for _, c := range refs {
			ids = append(ids, c.ID)
		}
		// S3 的多片 ETag：各片 ETag 的原始 16 字节拼起来再做一次 MD5，后缀「-片数」。
		raw, derr := hex.DecodeString(p.ETag)
		if derr != nil || len(raw) != 16 {
			return Object{}, errors.New("分片 ETag 损坏: " + p.ETag)
		}
		concat.Write(raw)
		size += p.Size
		prev = n
	}
	o := Object{
		ID: contentHash(ids), Bucket: u.Bucket, Key: u.Key, Size: size,
		ETag:         hex.EncodeToString(concat.Sum(nil)) + "-" + strconv.Itoa(len(numbers)),
		ContentType:  u.ContentType,
		Meta:         u.Meta,
		LastModified: now(),
	}
	freed, err := e.Meta.CommitUpload(ctx, uploadID, o)
	e.enqueueFree(freed)
	if err != nil {
		return Object{}, err
	}
	return o, nil
}
