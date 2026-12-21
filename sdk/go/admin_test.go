package arkos_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/admin"
	"gitee.com/xie-fanlei/arkos/internal/config"
	"gitee.com/xie-fanlei/arkos/internal/s3"
	"gitee.com/xie-fanlei/arkos/internal/store"
	arkos "gitee.com/xie-fanlei/arkos/sdk/go"
)

func TestGoSDK_CreateBucketWithKey(t *testing.T) {
	dir := t.TempDir()
	eng, err := store.Open(dir, store.Options{}, slog.Default())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	cfg := &config.Config{
		Region:        arkos.DefaultRegion,
		PublicURL:     "http://127.0.0.1:9000",
		AdminUser:     "admin",
		AdminPassword: "Admin-Pass-12345",
		AccessTTL:     15 * time.Minute,
		RefreshTTL:    24 * time.Hour,
	}
	admSrv, err := admin.New(ctx, cfg, eng, "0.1.0", slog.Default())
	if err != nil {
		t.Fatalf("admin.New: %v", err)
	}
	if _, _, err := admSrv.Bootstrap(ctx); err != nil {
		t.Fatalf("admin.Bootstrap: %v", err)
	}
	adminHTTP := httptest.NewServer(admSrv.Routes(http.NotFoundHandler()))
	t.Cleanup(adminHTTP.Close)

	s3HTTP := httptest.NewServer(s3.New(eng, arkos.DefaultRegion, nil, slog.Default()))
	t.Cleanup(s3HTTP.Close)

	adm, err := arkos.New("", "", "", arkos.Options{
		AdminEndpoint: adminHTTP.URL,
		AdminUser:     "admin",
		AdminPassword: "Admin-Pass-12345",
	})
	if err != nil {
		t.Fatalf("arkos.New: %v", err)
	}

	// 一步创建存储桶 + 专属读写密钥
	key, err := adm.CreateBucketWithKey(ctx, "app-uploads", "app-uploads-rw", "readwrite", false, 100*1024*1024, 30)
	if err != nil {
		t.Fatalf("CreateBucketWithKey: %v", err)
	}
	if key.AccessKey == "" || key.SecretKey == "" {
		t.Fatalf("expected accessKey and secretKey, got %+v", key)
	}

	// 立刻用刚生成的密钥连 S3 数据口上传文件
	client, err := arkos.New(s3HTTP.URL, key.AccessKey, key.SecretKey)
	if err != nil {
		t.Fatalf("arkos.New: %v", err)
	}
	if _, err := client.Put(ctx, "app-uploads", "hello.txt", []byte("created via admin sdk")); err != nil {
		t.Fatalf("Put with created key: %v", err)
	}
	if err := adm.DeleteKey(ctx, key.AccessKey); err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
}
