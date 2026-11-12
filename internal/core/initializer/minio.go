package initializer

import (
	"arkos/internal/config"
	"arkos/internal/global"
	"context"
	"crypto/tls"
	"net/http"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var MinioClient *minio.Client

// MinioPresignClient 用对外地址签预签名 URL 的客户端，签名含 Host 必须按对外地址单独建
var MinioPresignClient *minio.Client

func InitMinioClient() {
	minioConfig := config.Config.Minio

	options := &minio.Options{
		Creds:  credentials.NewStaticV4(minioConfig.AccessKey, minioConfig.SecretKey, ""),
		Secure: minioConfig.Secure,
	}

	// 只有 https 且是自签名证书才需要跳过验证
	if minioConfig.Secure {
		options.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
	}

	client, err := minio.New(minioConfig.Endpoint, options)
	if err != nil {
		global.Log.Fatalf("MinIO client 初始化失败: %v", err)
	}
	MinioClient = client

	// 预签名 URL 是给客户端直接访问的，用对外地址签，未配置则复用内网地址
	// 对外地址后端自身可能不可达，必须显式带 Region 跳过签名前的 bucket region 网络探测
	presignEndpoint := minioConfig.PublicEndpoint
	if presignEndpoint == "" {
		presignEndpoint = minioConfig.Endpoint
	}
	// 内网 http 对外 https 的组合部署靠 public_secure 单独控制 scheme，不配沿用 secure
	presignSecure := minioConfig.Secure
	if minioConfig.PublicSecure != nil {
		presignSecure = *minioConfig.PublicSecure
	}
	presignOptions := &minio.Options{
		Creds:  credentials.NewStaticV4(minioConfig.AccessKey, minioConfig.SecretKey, ""),
		Secure: presignSecure,
		Region: "us-east-1",
	}
	if presignSecure {
		presignOptions.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
	}
	if presignClient, err := minio.New(presignEndpoint, presignOptions); err != nil {
		global.Log.Warnf("MinIO 预签名 client 初始化失败，预签名回退内网地址: %v", err)
		MinioPresignClient = client
	} else {
		MinioPresignClient = presignClient
	}

	// 幂等建桶：存在就跳过
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bucket := minioConfig.Bucket
	if bucket == "" {
		global.Log.Fatalf("MinIO bucket 未配置（config.minio.bucket）")
	}

	// bucket 探测与创建失败仅告警不阻断，文件功能降级，权限链路不受影响
	exists, err := client.BucketExists(ctx, bucket)
	if err != nil {
		global.Log.WithError(err).Warn("查询 MinIO bucket 失败，文件上传功能将不可用")
		return
	}
	if exists {
		global.Log.Infof("MinIO bucket 已存在: %s", bucket)
		return
	}

	if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
		global.Log.WithError(err).Warn("创建 MinIO bucket 失败，文件上传功能将不可用")
		return
	}
	global.Log.Infof("MinIO bucket 创建成功: %s", bucket)
}
