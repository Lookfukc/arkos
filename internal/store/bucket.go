package store

import (
	"context"
)

// CreateBucket 建桶。桶名先按 S3 规则校验，已存在时返回 ErrBucketAlreadyOwned。
func (e *Engine) CreateBucket(ctx context.Context, name string) (Bucket, error) {
	if err := ValidateBucketName(name); err != nil {
		return Bucket{}, err
	}
	b := Bucket{Name: name, CreatedAt: now()}
	return b, e.Meta.InsertBucket(ctx, b)
}

// DeleteBucket 删除空桶；桶里有对象时返回 ErrBucketNotEmpty。未完成的分片上传一并放弃。
func (e *Engine) DeleteBucket(ctx context.Context, name string) error {
	if _, err := e.Meta.GetBucket(ctx, name); err != nil {
		return err
	}
	n, err := e.Meta.CountObjects(ctx, name, "")
	if err != nil {
		return err
	}
	if n > 0 {
		return ErrBucketNotEmpty
	}
	if err := e.abortBucketUploads(ctx, name); err != nil {
		return err
	}
	return e.Meta.DeleteBucket(ctx, name)
}

// DeleteBucketForce 删除桶及其中的全部对象（管理口「强制删除」用）。
func (e *Engine) DeleteBucketForce(ctx context.Context, name string) error {
	if _, err := e.Meta.GetBucket(ctx, name); err != nil {
		return err
	}
	if _, err := e.DeletePrefix(ctx, name, ""); err != nil {
		return err
	}
	if err := e.abortBucketUploads(ctx, name); err != nil {
		return err
	}
	return e.Meta.DeleteBucket(ctx, name)
}

func (e *Engine) abortBucketUploads(ctx context.Context, bucket string) error {
	uploads, err := e.Meta.ListUploads(ctx, bucket, "")
	if err != nil {
		return err
	}
	for _, u := range uploads {
		if err := e.AbortMultipartUpload(ctx, u.ID); err != nil {
			return err
		}
	}
	return nil
}
