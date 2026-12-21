package arkos_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/s3"
	"gitee.com/xie-fanlei/arkos/internal/store"
	arkos "gitee.com/xie-fanlei/arkos/sdk/go"
)

func startTestServer(t *testing.T) (*httptest.Server, string, string) {
	t.Helper()
	dir := t.TempDir()
	eng, err := store.Open(dir, store.Options{}, slog.Default())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	ak, sk := "AKTEST00000000000001", "SKTEST000000000000000000000000000001"
	err = eng.Meta.InsertKey(context.Background(), &store.AccessKey{
		AccessKey: ak,
		SecretKey: sk,
		Name:      "sdk-test",
		Grants:    []store.Grant{{Bucket: "*", Prefix: "", Perm: "admin"}},
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("InsertKey: %v", err)
	}
	h := s3.New(eng, arkos.DefaultRegion, nil, slog.Default())
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, ak, sk
}

func TestGoSDK_EndToEnd(t *testing.T) {
	srv, ak, sk := startTestServer(t)
	ctx := context.Background()

	// S3 协议要求非末尾分片至少 5MB，这里用 5MB 分片、6MB 文件测试自动分片上传（2 片）
	c, err := arkos.New(srv.URL, ak, sk, arkos.Options{
		PartSize:           5 * 1024 * 1024,
		MultipartThreshold: 5 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := c.CreateBucket(ctx, "sdk-bucket"); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}

	// 1. 小文件直传 + 下载 + Head
	small := []byte("hello arkos go sdk!")
	info, err := c.Put(ctx, "sdk-bucket", "docs/hello.txt", small, arkos.PutOptions{ContentType: "text/plain"})
	if err != nil || info.Size != int64(len(small)) {
		t.Fatalf("Put small: %v %+v", err, info)
	}
	rc, gotInfo, err := c.Get(ctx, "sdk-bucket", "docs/hello.txt")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	gotBytes, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(gotBytes, small) || gotInfo.Size != int64(len(small)) {
		t.Fatalf("Get mismatch: %q %+v", gotBytes, gotInfo)
	}
	if hi, err := c.Head(ctx, "sdk-bucket", "docs/hello.txt"); err != nil || hi.Size != int64(len(small)) {
		t.Fatalf("Head: %v %+v", err, hi)
	}

	// 2. 大文件自动分片上传（PutFile，6MB > 5MB 阈值，切分为 5MB + 1MB 两片）
	large := bytes.Repeat([]byte("A"), 6*1024*1024)
	tmpFile := filepath.Join(t.TempDir(), "large.bin")
	if err := os.WriteFile(tmpFile, large, 0o644); err != nil {
		t.Fatal(err)
	}
	var lastProg int64
	mpInfo, err := c.PutFile(ctx, "sdk-bucket", "bin/large.bin", tmpFile, arkos.PutOptions{
		ContentType: "application/octet-stream",
		OnProgress:  func(up, total int64) { lastProg = up },
	})
	if err != nil || mpInfo.Size != int64(len(large)) || lastProg != int64(len(large)) {
		t.Fatalf("PutFile multipart: err=%v info=%+v prog=%d", err, mpInfo, lastProg)
	}
	rc2, _, err := c.Get(ctx, "sdk-bucket", "bin/large.bin")
	if err != nil {
		t.Fatalf("Get large: %v", err)
	}
	gotLarge, _ := io.ReadAll(rc2)
	rc2.Close()
	if !bytes.Equal(gotLarge, large) {
		t.Fatalf("large content mismatch: got %d want %d", len(gotLarge), len(large))
	}

	// 3. List
	items, err := c.List(ctx, "sdk-bucket", "")
	if err != nil || len(items) != 2 {
		t.Fatalf("List: err=%v items=%+v", err, items)
	}

	// 4. PresignGet & PresignPut
	getURL := c.PresignGet("sdk-bucket", "docs/hello.txt", time.Minute)
	resp, err := http.Get(getURL)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("PresignGet: %v status=%v", err, resp)
	}
	resp.Body.Close()

	putURL := c.PresignPut("sdk-bucket", "docs/presigned.txt", time.Minute)
	req, _ := http.NewRequest(http.MethodPut, putURL, bytes.NewReader([]byte("via presign")))
	resp2, err := http.DefaultClient.Do(req)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("PresignPut: %v status=%v", err, resp2)
	}
	resp2.Body.Close()

	// 5. Delete & DeleteBucket
	for _, k := range []string{"docs/hello.txt", "bin/large.bin", "docs/presigned.txt"} {
		if err := c.Delete(ctx, "sdk-bucket", k); err != nil {
			t.Fatalf("Delete %s: %v", k, err)
		}
	}
	if err := c.DeleteBucket(ctx, "sdk-bucket"); err != nil {
		t.Fatalf("DeleteBucket: %v", err)
	}
}
