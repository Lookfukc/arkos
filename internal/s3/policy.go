package s3

import (
	"strings"

	"gitee.com/xie-fanlei/arkos/internal/store"
)

// 策略动作。密钥的授权是「桶 + 前缀 + 权限」，这里把每个 S3 操作归到其中一个动作上。
const (
	actListBuckets  = "s3:ListAllMyBuckets"
	actCreateBucket = "s3:CreateBucket"
	actDeleteBucket = "s3:DeleteBucket"
	actBucketInfo   = "s3:GetBucketLocation" // 落在这个桶上的任意一条授权即可
	actListBucket   = "s3:ListBucket"
	actListUploads  = "s3:ListBucketMultipartUploads"
	actGetObject    = "s3:GetObject"
	actPutObject    = "s3:PutObject"
	actDeleteObject = "s3:DeleteObject"
	actAbortUpload  = "s3:AbortMultipartUpload"
	actListParts    = "s3:ListMultipartUploadParts"
)

// isAdmin 报告密钥是否有管理授权（管理授权不受桶和前缀限制）。
func isAdmin(k *store.AccessKey) bool {
	for _, g := range k.Grants {
		if g.Perm == "admin" {
			return true
		}
	}
	return false
}

func coversBucket(g store.Grant, bucket string) bool {
	return g.Bucket == bucket || g.Bucket == "*"
}

// covers 报告授权的前缀是否罩住 name：空前缀或 "*" 罩住一切。
func covers(g store.Grant, name string) bool {
	return g.Prefix == "" || g.Prefix == "*" || strings.HasPrefix(name, g.Prefix)
}

// authorize 判断密钥能不能对 bucket/key 做这个动作。prefix 是列举请求的前缀，只对列举类动作有意义。
func authorize(k *store.AccessKey, action, bucket, key, prefix string) bool {
	if isAdmin(k) {
		return true
	}
	// 列桶谁都能列，列出来的只是自己有授权的桶。
	if action == actListBuckets {
		return true
	}
	// 建桶、删桶只有管理授权能做。
	if action == actCreateBucket || action == actDeleteBucket {
		return false
	}
	write := action == actPutObject || action == actDeleteObject || action == actAbortUpload
	for _, g := range k.Grants {
		if !coversBucket(g, bucket) {
			continue
		}
		if write && g.Perm != "readwrite" {
			continue
		}
		switch action {
		case actGetObject, actPutObject, actAbortUpload, actListParts:
			if covers(g, key) {
				return true
			}
		case actDeleteObject:
			// 批量删除进门时没有单独的对象名：桶上有写权限即可放进来，
			// 每个对象名由 deleteObjects 再查一次前缀；删单个对象在这里就要看前缀。
			if key == "" || covers(g, key) {
				return true
			}
		case actListBucket, actListUploads:
			if covers(g, prefix) {
				return true
			}
		case actBucketInfo:
			return true
		}
	}
	return false
}

// seesBucket 报告密钥在这个桶上有没有任何授权（ListBuckets 只列出这样的桶）。
func seesBucket(k *store.AccessKey, bucket string) bool {
	if isAdmin(k) {
		return true
	}
	for _, g := range k.Grants {
		if coversBucket(g, bucket) {
			return true
		}
	}
	return false
}
