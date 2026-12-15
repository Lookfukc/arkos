package store

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testEngine(t *testing.T) *Engine {
	t.Helper()
	e, err := Open(t.TempDir(), Options{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func mustBucket(t *testing.T, e *Engine, name string) {
	t.Helper()
	if _, err := e.CreateBucket(context.Background(), name); err != nil {
		t.Fatalf("CreateBucket %s: %v", name, err)
	}
}

func put(t *testing.T, e *Engine, bucket, key, body string) Object {
	t.Helper()
	o, err := e.PutObject(context.Background(), bucket, key, strings.NewReader(body), int64(len(body)), Object{ContentType: "text/plain"}, nil)
	if err != nil {
		t.Fatalf("PutObject %s: %v", key, err)
	}
	return o
}

func get(t *testing.T, e *Engine, bucket, key string) (Object, string) {
	t.Helper()
	o, f, err := e.GetObject(context.Background(), bucket, key)
	if err != nil {
		t.Fatalf("GetObject %s: %v", key, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return o, string(b)
}

func keys(os []Object) []string {
	out := make([]string, len(os))
	for i, o := range os {
		out[i] = o.Key
	}
	return out
}

func join(ss []string) string { return strings.Join(ss, ",") }

func TestValidateNames(t *testing.T) {
	for _, ok := range []string{"abc", "a-b.c", "my-bucket-1", "s3.example.com", "123"} {
		if err := ValidateBucketName(ok); err != nil {
			t.Errorf("%q 应合法: %v", ok, err)
		}
	}
	for _, bad := range []string{"ab", "a_b", "MyBucket", "192.168.1.1", "xn--abc", "a..b", "a.-b", "-abc", "abc-", ".abc", "", "a b"} {
		if err := ValidateBucketName(bad); err == nil {
			t.Errorf("%q 应非法", bad)
		}
	}
	if err := ValidateBucketName(strings.Repeat("a", 63)); err != nil {
		t.Errorf("63 位桶名应合法: %v", err)
	}
	if err := ValidateBucketName(strings.Repeat("a", 64)); err == nil {
		t.Error("64 位桶名应非法")
	}
	for _, ok := range []string{"a", "a/b/c.txt", "with space+plus%25", "中文/文件 名.txt", "\x01"} {
		if err := ValidateObjectKey(ok); err != nil {
			t.Errorf("对象名 %q 应合法: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "a\\b", "a\x00b", strings.Repeat("k", 1025), "\xff\xfe"} {
		if err := ValidateObjectKey(bad); err == nil {
			t.Errorf("对象名 %q 应非法", bad)
		}
	}
	if err := ValidateObjectKey(strings.Repeat("k", 1024)); err != nil {
		t.Errorf("1024 字节对象名应合法: %v", err)
	}
}

func TestPrefixEnd(t *testing.T) {
	for in, want := range map[string]string{"photos/": "photos0", "a": "b", "a\xff": "b", "\xff\xff": ""} {
		if got := prefixEnd(in); got != want {
			t.Errorf("prefixEnd(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBucketLifecycle(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()

	if _, err := e.CreateBucket(ctx, "Bad_Name"); err != ErrInvalidBucketName {
		t.Fatalf("非法桶名应被拒绝: %v", err)
	}
	b, err := e.CreateBucket(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if b.CreatedAt.IsZero() || b.Name != "photos" {
		t.Errorf("CreateBucket 返回不对: %+v", b)
	}
	if _, err := e.CreateBucket(ctx, "photos"); err != ErrBucketAlreadyOwned {
		t.Fatalf("重复建桶应报 ErrBucketAlreadyOwned: %v", err)
	}

	put(t, e, "photos", "a.txt", "hello")
	if err := e.DeleteBucket(ctx, "photos"); err != ErrBucketNotEmpty {
		t.Fatalf("非空桶应报 ErrBucketNotEmpty: %v", err)
	}
	if err := e.DeleteBucketForce(ctx, "photos"); err != nil {
		t.Fatalf("DeleteBucketForce: %v", err)
	}
	if _, err := e.Meta.GetBucket(ctx, "photos"); err != ErrNoSuchBucket {
		t.Fatalf("删后应报 ErrNoSuchBucket: %v", err)
	}
	if err := e.DeleteBucket(ctx, "nope"); err != ErrNoSuchBucket {
		t.Fatalf("不存在的桶应报 ErrNoSuchBucket: %v", err)
	}

	bs, err := e.Meta.ListBuckets(ctx)
	if err != nil || len(bs) != 0 {
		t.Fatalf("ListBuckets = %v, %v", bs, err)
	}
	mustBucket(t, e, "b-one")
	mustBucket(t, e, "b-two")
	if err := e.Meta.SetBucketPublic(ctx, "b-two", true); err != nil {
		t.Fatal(err)
	}
	if b, err := e.Meta.GetBucket(ctx, "b-two"); err != nil || !b.PublicRead {
		t.Errorf("SetBucketPublic 没生效: %+v %v", b, err)
	}
	if err := e.Meta.SetBucketPublic(ctx, "nope", true); err != ErrNoSuchBucket {
		t.Errorf("给不存在的桶改设置应报错: %v", err)
	}
}

func TestObjectRoundTrip(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()
	mustBucket(t, e, "data")

	if _, err := e.PutObject(ctx, "nope", "a", strings.NewReader("x"), 1, Object{}, nil); err != ErrNoSuchBucket {
		t.Fatalf("往不存在的桶写应报错: %v", err)
	}

	o1 := put(t, e, "data", "dir/a.txt", "v1")
	o, body := get(t, e, "data", "dir/a.txt")
	if body != "v1" || o.Size != 2 || o.ETag != o1.ETag || o.ContentType != "text/plain" || o.ID != o1.ID {
		t.Fatalf("读回不对: %+v %q", o, body)
	}
	sum := md5.Sum([]byte("v1"))
	if o.ETag != hex.EncodeToString(sum[:]) {
		t.Errorf("ETag = %s, want %s", o.ETag, hex.EncodeToString(sum[:]))
	}
	old := o.ID

	o2 := put(t, e, "data", "dir/a.txt", "value-two")
	if alive, err := e.Meta.ContentExists(ctx, old); err != nil || alive {
		t.Errorf("覆盖后旧内容应没人引用: alive=%v %v", alive, err)
	}
	if _, body := get(t, e, "data", "dir/a.txt"); body != "value-two" || o2.ID == old {
		t.Errorf("覆盖没生效: %q", body)
	}
	n, err := e.Meta.CountObjects(ctx, "data", "dir/")
	if err != nil || n != 1 {
		t.Errorf("CountObjects = %d, %v", n, err)
	}

	if err := e.DeleteObject(ctx, "data", "dir/a.txt"); err != nil {
		t.Fatal(err)
	}
	if err := e.DeleteObject(ctx, "data", "dir/a.txt"); err != nil {
		t.Errorf("重复删除应幂等: %v", err)
	}
	if _, _, err := e.GetObject(ctx, "data", "dir/a.txt"); err != ErrNoSuchKey {
		t.Errorf("删后应报 ErrNoSuchKey: %v", err)
	}
	if alive, err := e.Meta.ContentExists(ctx, o2.ID); err != nil || alive {
		t.Errorf("删除后内容应没人引用: alive=%v %v", alive, err)
	}
}

func TestSpecialKeys(t *testing.T) {
	e := testEngine(t)
	mustBucket(t, e, "data")
	for _, k := range []string{"with space+plus%25", "中文/文件 名.txt", "a=b&c?d#e", "//leading", "trailing/", "\x01ctrl", "q?ü"} {
		put(t, e, "data", k, "body:"+k)
	}
	for _, k := range []string{"with space+plus%25", "中文/文件 名.txt", "a=b&c?d#e", "//leading", "trailing/", "\x01ctrl", "q?ü"} {
		if _, body := get(t, e, "data", k); body != "body:"+k {
			t.Errorf("键 %q 读回不对: %q", k, body)
		}
	}
	res, err := e.ListObjects(context.Background(), "data", "", "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	// SQLite 的 TEXT 默认按字节序排，与 Go 的字符串比较一致：0x01 控制字符最前，中文（UTF-8 以 0xE4 开头）最后。
	want := []string{"\x01ctrl", "//leading", "a=b&c?d#e", "q?ü", "trailing/", "with space+plus%25", "中文/文件 名.txt"}
	if got := keys(res.Objects); join(got) != join(want) {
		t.Errorf("列举顺序 = %q, want %q", got, want)
	}
}

func TestListPaging(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()
	mustBucket(t, e, "data")
	for _, k := range []string{"a.txt", "b/1.txt", "b/2.txt", "b/10.txt", "c/1.txt", "d.txt"} {
		put(t, e, "data", k, "x")
	}

	// 不折叠、整页
	res, err := e.ListObjects(ctx, "data", "", "", "", "", 100)
	if err != nil || res.Truncated || len(res.Objects) != 6 {
		t.Fatalf("整页列举不对: %+v %v", res, err)
	}
	// 不折叠、翻页：每页 4 个
	res, _ = e.ListObjects(ctx, "data", "", "", "", "", 4)
	if !res.Truncated || len(keys(res.Objects)) != 4 || res.NextToken == "" {
		t.Fatalf("第一页不对: %+v", res)
	}
	res2, err := e.ListObjects(ctx, "data", "", "", "", res.NextToken, 4)
	if err != nil || res2.Truncated || join(keys(res2.Objects)) != "c/1.txt,d.txt" {
		t.Fatalf("第二页不对: %+v %v", res2, err)
	}
	// 页大小刚好等于总数：不应标记截断
	if res, _ = e.ListObjects(ctx, "data", "", "", "", "", 6); res.Truncated {
		t.Errorf("刚好一页不应截断: %+v", res)
	}
	// start-after
	res, _ = e.ListObjects(ctx, "data", "", "", "b/1.txt", "", 100)
	if join(keys(res.Objects)) != "b/10.txt,b/2.txt,c/1.txt,d.txt" {
		t.Errorf("start-after 不对: %q", keys(res.Objects))
	}

	// 按目录折叠
	res, _ = e.ListObjects(ctx, "data", "", "/", "", "", 100)
	if join(keys(res.Objects)) != "a.txt,d.txt" || join(res.Prefixes) != "b/,c/" || res.Truncated {
		t.Errorf("折叠列举不对: %q %q", keys(res.Objects), res.Prefixes)
	}
	// 折叠 + 翻页：每页 2 条
	var objs, dirs []string
	token := ""
	for i := 0; i < 5; i++ {
		res, err = e.ListObjects(ctx, "data", "", "/", "", token, 2)
		if err != nil {
			t.Fatal(err)
		}
		objs, dirs = append(objs, keys(res.Objects)...), append(dirs, res.Prefixes...)
		if !res.Truncated {
			break
		}
		token = res.NextToken
	}
	if join(objs) != "a.txt,d.txt" || join(dirs) != "b/,c/" {
		t.Errorf("折叠翻页不对: %q %q", objs, dirs)
	}
	// 目录内列举
	res, _ = e.ListObjects(ctx, "data", "b/", "", "", "", 100)
	if join(keys(res.Objects)) != "b/1.txt,b/10.txt,b/2.txt" {
		t.Errorf("前缀列举不对: %q", keys(res.Objects))
	}
	res, _ = e.ListObjects(ctx, "data", "b/", "/", "", "", 100)
	if len(res.Prefixes) != 0 || len(res.Objects) != 3 {
		t.Errorf("目录内再折叠不对: %q %q", keys(res.Objects), res.Prefixes)
	}
	// 嵌套目录只折一层
	put(t, e, "data", "deep/x/y/z.txt", "x")
	res, _ = e.ListObjects(ctx, "data", "", "/", "", "", 100)
	if join(res.Prefixes) != "b/,c/,deep/" {
		t.Errorf("嵌套目录不对: %q", res.Prefixes)
	}
	// 非法 token
	if _, err := e.ListObjects(ctx, "data", "", "", "", "!!!not-base64", 10); err != ErrInvalidArgument {
		t.Errorf("非法 token 应报 ErrInvalidArgument: %v", err)
	}
	if _, err := e.ListObjects(ctx, "data", "zz/", "", "", encodeCursor(listCursor{key: "b/"}), 10); err != ErrInvalidArgument {
		t.Errorf("越出前缀的 token 应报错: %v", err)
	}
	// 空桶 / 不存在的桶
	mustBucket(t, e, "empty")
	if res, err := e.ListObjects(ctx, "empty", "", "/", "", "", 10); err != nil || len(res.Objects)+len(res.Prefixes) != 0 {
		t.Errorf("空桶列举不对: %+v %v", res, err)
	}
	if _, err := e.ListObjects(ctx, "nope", "", "", "", "", 10); err != ErrNoSuchBucket {
		t.Errorf("不存在的桶应报错: %v", err)
	}
}

// TestListManyRows 覆盖「一批扫满」的路径：键数超过一个扫描批次，且一页之内跨批。
func TestListManyRows(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()
	mustBucket(t, e, "data")
	for i := 0; i < scanBatch+37; i++ {
		put(t, e, "data", fmtKey(i), "x")
	}
	res, err := e.ListObjects(ctx, "data", "", "", "", "", scanBatch+100)
	if err != nil || len(res.Objects) != scanBatch+37 || res.Truncated {
		t.Fatalf("大批量整页不对: n=%d truncated=%v err=%v", len(res.Objects), res.Truncated, err)
	}
	res, _ = e.ListObjects(ctx, "data", "", "", "", "", 500)
	if !res.Truncated || len(res.Objects) != 500 {
		t.Fatalf("大批量分页第一页不对: %d %v", len(res.Objects), res.Truncated)
	}
	total := len(res.Objects)
	for res.Truncated {
		res, err = e.ListObjects(ctx, "data", "", "", "", res.NextToken, 500)
		if err != nil {
			t.Fatal(err)
		}
		total += len(res.Objects)
	}
	if total != scanBatch+37 {
		t.Errorf("翻页总数 = %d, want %d", total, scanBatch+37)
	}
	// start-after 把第一批整个跳过
	res, _ = e.ListObjects(ctx, "data", "", "", fmtKey(scanBatch+10), "", 5)
	if join(keys(res.Objects)) != join([]string{fmtKey(scanBatch + 11), fmtKey(scanBatch + 12), fmtKey(scanBatch + 13), fmtKey(scanBatch + 14), fmtKey(scanBatch + 15)}) || !res.Truncated {
		t.Errorf("start-after 跨批不对: %q", keys(res.Objects))
	}
}

func fmtKey(i int) string {
	return fmt.Sprintf("k%06d", i)
}

func TestDeletePrefixAndBatch(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()
	mustBucket(t, e, "data")
	for _, k := range []string{"a/1", "a/2", "a/3", "b/1", "c"} {
		put(t, e, "data", k, "x")
	}
	n, err := e.DeletePrefix(ctx, "data", "a/")
	if err != nil || n != 3 {
		t.Fatalf("DeletePrefix = %d, %v", n, err)
	}
	res, _ := e.ListObjects(ctx, "data", "", "", "", "", 100)
	if join(keys(res.Objects)) != "b/1,c" {
		t.Errorf("删前缀后剩余不对: %q", keys(res.Objects))
	}
	n, err = e.DeleteObjects(ctx, "data", []string{"b/1", "c", "missing"})
	if err != nil || n != 2 {
		t.Errorf("DeleteObjects = %d, %v", n, err)
	}
	if n, _ := e.Meta.CountObjects(ctx, "data", ""); n != 0 {
		t.Errorf("应为空: %d", n)
	}
}

// 一批超过单次提交的上限（deleteBatch）时分成几次提交，个数要累加对；重复的名字只算一次。
func TestDeleteObjectsLargeBatch(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()
	mustBucket(t, e, "data")
	names := make([]string, 0, 450)
	for i := range 450 {
		name := fmt.Sprintf("k/%04d", i)
		names = append(names, name)
		put(t, e, "data", name, "x")
	}
	names = append(names, names[0], names[1], "not-there")
	n, err := e.DeleteObjects(ctx, "data", names)
	if err != nil || n != 450 {
		t.Fatalf("DeleteObjects = %d, %v", n, err)
	}
	if n, _ := e.Meta.CountObjects(ctx, "data", ""); n != 0 {
		t.Errorf("应为空: %d", n)
	}
}

func TestChecksums(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()
	mustBucket(t, e, "data")
	body := "hello world"
	sum := md5.Sum([]byte(body))
	sha := sha256.Sum256([]byte(body))

	if _, err := e.PutObject(ctx, "data", "ok", strings.NewReader(body), -1, Object{}, &Checksum{MD5: sum[:], SHA256: hex.EncodeToString(sha[:])}); err != nil {
		t.Errorf("校验和匹配应成功: %v", err)
	}
	if _, err := e.PutObject(ctx, "data", "md5", strings.NewReader(body), -1, Object{}, &Checksum{MD5: sum[:], SHA256: hex.EncodeToString(sha[:])[:64]}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutObject(ctx, "data", "bad", strings.NewReader(body), -1, Object{}, &Checksum{MD5: []byte{1, 2, 3}}); err != ErrBadDigest {
		t.Errorf("MD5 不符应报 ErrBadDigest: %v", err)
	}
	bad := strings.Repeat("0", 64)
	if _, err := e.PutObject(ctx, "data", "bad", strings.NewReader(body), -1, Object{}, &Checksum{SHA256: bad}); err != ErrContentSHA256Mismatch {
		t.Errorf("SHA256 不符应报 ErrContentSHA256Mismatch: %v", err)
	}
	if _, err := e.PutObject(ctx, "data", "bad", strings.NewReader(body), int64(len(body)+1), Object{}, nil); err != ErrIncompleteBody {
		t.Errorf("长度不符应报 ErrIncompleteBody: %v", err)
	}
	if _, _, err := e.GetObject(ctx, "data", "bad"); err != ErrNoSuchKey {
		t.Errorf("失败的写入不应留下对象: %v", err)
	}
	if ents, _ := os.ReadDir(e.tmp); len(ents) != 0 {
		t.Errorf("失败的写入不应留下临时文件: %d", len(ents))
	}
}

func TestMultipart(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()
	mustBucket(t, e, "data")

	part := func(seed byte) []byte {
		b := make([]byte, MinPartSize+int(seed))
		for i := range b {
			b[i] = byte(i) + seed
		}
		return b
	}
	p1, p2, p3 := part(0), part(1), []byte("tail")
	want := string(p1) + string(p2) + string(p3)

	id, err := e.NewMultipartUpload(ctx, "data", "big.bin", "application/octet-stream", map[string]string{"x-amz-meta-a": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.NewMultipartUpload(ctx, "nope", "k", "", nil); err != ErrNoSuchBucket {
		t.Errorf("不存在的桶应报错: %v", err)
	}
	if _, err := e.PutPart(ctx, id, 0, strings.NewReader("x"), 1, nil); err == nil {
		t.Error("片号 0 应被拒绝")
	}
	if _, err := e.PutPart(ctx, "00000000000000000000000000000000", 1, strings.NewReader("x"), 1, nil); err != ErrNoSuchUpload {
		t.Errorf("不存在的上传应报错: %v", err)
	}
	if _, err := e.PutPart(ctx, id, 2, bytes.NewReader(p2), int64(len(p2)), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutPart(ctx, id, 1, bytes.NewReader(p1), int64(len(p1)), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutPart(ctx, id, 3, bytes.NewReader(p3), int64(len(p3)), nil); err != nil {
		t.Fatal(err)
	}
	parts, err := e.ListParts(ctx, id)
	if err != nil || len(parts) != 3 || parts[0].PartNumber != 1 || parts[2].ETag == "" || parts[2].Size != 4 {
		t.Fatalf("ListParts 不对: %+v %v", parts, err)
	}
	if _, err := e.CompleteMultipartUpload(ctx, id, []int{2, 1, 3}); err != ErrInvalidPartOrder {
		t.Errorf("乱序应报 ErrInvalidPartOrder: %v", err)
	}
	if _, err := e.CompleteMultipartUpload(ctx, id, []int{1, 9}); err != ErrInvalidPart {
		t.Errorf("缺片应报 ErrInvalidPart: %v", err)
	}
	if _, err := e.CompleteMultipartUpload(ctx, id, []int{1, 3, 2}); err != ErrEntityTooSmall {
		t.Errorf("中间小片应报 ErrEntityTooSmall: %v", err)
	}
	if _, err := e.CompleteMultipartUpload(ctx, id, nil); err == nil {
		t.Error("空片列表应报错")
	}
	o, err := e.CompleteMultipartUpload(ctx, id, []int{1, 2, 3})
	if err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	if o.Size != int64(len(want)) || o.ContentType != "application/octet-stream" || o.Meta["x-amz-meta-a"] != "1" || o.Key != "big.bin" {
		t.Errorf("合并出的对象不对: %+v", o)
	}
	// S3 多片 ETag = md5(各片 md5 原始值拼接) + "-N"
	var cat []byte
	for _, p := range parts {
		raw, _ := hex.DecodeString(p.ETag)
		cat = append(cat, raw...)
	}
	catSum := md5.Sum(cat)
	if want := hex.EncodeToString(catSum[:]) + "-3"; o.ETag != want {
		t.Errorf("多片 ETag = %s, want %s", o.ETag, want)
	}
	if _, body := get(t, e, "data", "big.bin"); body != want {
		t.Errorf("合并内容不对: len=%d", len(body))
	}
	if _, err := e.Meta.GetUpload(ctx, id); err != ErrNoSuchUpload {
		t.Errorf("完成后上传应消失: %v", err)
	}
	if parts, _ := e.Meta.ListParts(ctx, id); len(parts) != 0 {
		t.Errorf("完成后分片记录应清掉: %+v", parts)
	}

	// 放弃上传
	id2, _ := e.NewMultipartUpload(ctx, "data", "another", "", nil)
	if _, err := e.PutPart(ctx, id2, 1, bytes.NewReader(p1), int64(len(p1)), nil); err != nil {
		t.Fatal(err)
	}
	us, err := e.Meta.ListUploads(ctx, "data", "an")
	if err != nil || len(us) != 1 || us[0].ID != id2 {
		t.Fatalf("ListUploads 不对: %+v %v", us, err)
	}
	if err := e.AbortMultipartUpload(ctx, id2); err != nil {
		t.Fatal(err)
	}
	if err := e.AbortMultipartUpload(ctx, id2); err != nil {
		t.Errorf("重复放弃应幂等: %v", err)
	}
	if err := e.AbortMultipartUpload(ctx, "../../etc"); err != nil {
		t.Errorf("奇怪的 id 不应出事: %v", err)
	}
	if parts, _ := e.Meta.ListParts(ctx, id2); len(parts) != 0 {
		t.Errorf("放弃后分片记录应清掉: %+v", parts)
	}
}

func TestCopy(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()
	mustBucket(t, e, "src")
	mustBucket(t, e, "dst")
	src := put(t, e, "src", "a.txt", "content")

	c, err := e.CopyObject(ctx, "src", "a.txt", "dst", "b/c.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	// 复制不搬数据：两个对象指向同一份内容
	if c.ETag != src.ETag || c.Size != src.Size || c.ID != src.ID {
		t.Errorf("复制出的对象不对: %+v", c)
	}
	if _, body := get(t, e, "dst", "b/c.txt"); body != "content" {
		t.Errorf("复制内容不对: %q", body)
	}
	// 覆盖已有对象
	if _, err := e.CopyObject(ctx, "src", "a.txt", "dst", "b/c.txt", &Object{ContentType: "x-custom", Meta: map[string]string{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	o, _ := get(t, e, "dst", "b/c.txt")
	if o.ContentType != "x-custom" || o.Meta["k"] != "v" {
		t.Errorf("REPLACE 没生效: %+v", o)
	}
	// 同桶同键只改元数据
	o, err = e.CopyObject(ctx, "dst", "b/c.txt", "dst", "b/c.txt", &Object{ContentType: "text/html"})
	if err != nil || o.ContentType != "text/html" || o.ID == "" {
		t.Errorf("原地改元数据不对: %+v %v", o, err)
	}
	if _, body := get(t, e, "dst", "b/c.txt"); body != "content" {
		t.Errorf("原地改元数据后内容应不变: %q", body)
	}
	if _, err := e.CopyObject(ctx, "src", "missing", "dst", "x", nil); err != ErrNoSuchKey {
		t.Errorf("源不存在应报 ErrNoSuchKey: %v", err)
	}
	if _, err := e.CopyObject(ctx, "src", "a.txt", "nope", "x", nil); err != ErrNoSuchBucket {
		t.Errorf("目标桶不存在应报错: %v", err)
	}
	usage, err := e.Meta.BucketUsage(ctx)
	if err != nil || usage["dst"].Objects != 1 || usage["dst"].Size != 7 || usage["src"].Objects != 1 {
		t.Errorf("BucketUsage 不对: %+v %v", usage, err)
	}
	// 前缀之间有重叠（b/ 包住了 b/c）时同一个对象只算一次；没有前缀可查时不带条件，直接是 0。
	if u, err := e.Meta.PrefixUsage(ctx, "dst", []string{"b/", "b/c", "nope/"}); err != nil || u.Objects != 1 || u.Size != 7 {
		t.Errorf("PrefixUsage 不对: %+v %v", u, err)
	}
	if u, err := e.Meta.PrefixUsage(ctx, "dst", []string{""}); err != nil || u.Objects != 0 || u.Size != 0 {
		t.Errorf("没有可用的前缀时应为 0: %+v %v", u, err)
	}
}

func TestDirLockAndCleanup(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	e, err := Open(dir, Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mustBucket(t, e, "data")
	id, _ := e.NewMultipartUpload(context.Background(), "data", "k", "", nil)
	junk := filepath.Join(e.tmp, "junk")
	if err := os.WriteFile(junk, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(dir, Options{}, nil); err == nil {
		t.Fatal("同一目录第二次 Open 应被目录锁拒绝")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	// 关掉之后能重新打开；残留的 tmp 文件被清掉，有记录的上传保留
	e, err = Open(dir, Options{}, nil)
	if err != nil {
		t.Fatalf("Close 后重新 Open: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	if _, err := e.Meta.GetBucket(ctx, "data"); err != nil {
		t.Errorf("重新打开后桶应还在: %v", err)
	}
	if _, err := e.Meta.GetUpload(ctx, id); err != nil {
		t.Errorf("重新打开后未完成的上传应还在: %v", err)
	}
	if _, err := os.Stat(junk); !os.IsNotExist(err) {
		t.Errorf("tmp 残留应被清掉: %v", err)
	}
}

func TestAdminsSessionsKeys(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()

	a := &Admin{UserName: "root", PasswordHash: "h1", Status: 1}
	if err := e.Meta.InsertAdmin(ctx, a); err != nil || a.ID == 0 {
		t.Fatalf("InsertAdmin: %v id=%d", err, a.ID)
	}
	if err := e.Meta.InsertAdmin(ctx, &Admin{UserName: "root", PasswordHash: "h2"}); err != ErrNameTaken {
		t.Errorf("重名应报 ErrNameTaken: %v", err)
	}
	b := &Admin{UserName: "ops", PasswordHash: "h3"}
	if err := e.Meta.InsertAdmin(ctx, b); err != nil {
		t.Fatal(err)
	}
	got, err := e.Meta.GetAdminByName(ctx, "root")
	if err != nil || got.UserName != "root" || got.TokenVersion != 1 || got.PasswordHash != "h1" {
		t.Errorf("GetAdminByName 不对: %+v %v", got, err)
	}
	if _, err := e.Meta.GetAdmin(ctx, 99); err != ErrNotFound {
		t.Errorf("不存在的管理员应报 ErrNotFound: %v", err)
	}
	if n, _ := e.Meta.CountAdmins(ctx); n != 2 {
		t.Errorf("CountAdmins = %d", n)
	}
	s := Session{ID: "s1", AdminID: a.ID, TokenHash: "t1", IP: "127.0.0.1", UserAgent: "ua", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	s2 := Session{ID: "s2", AdminID: a.ID, TokenHash: "t2", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	if err := e.Meta.InsertSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := e.Meta.InsertSession(ctx, s2); err != nil {
		t.Fatal(err)
	}
	if err := e.Meta.RotateSession(ctx, s.ID, "t1b", s.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	if rs, err := e.Meta.GetSession(ctx, s.ID); err != nil || rs.TokenHash != "t1b" || rs.AdminID != a.ID {
		t.Errorf("GetSession 不对: %+v %v", rs, err)
	}
	if err := e.Meta.UpdateAdminPassword(ctx, a.ID, "h9", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.Meta.GetAdmin(ctx, a.ID); got.PasswordHash != "h9" || !got.MustChangePwd || got.TokenVersion != 2 {
		t.Errorf("改密后状态不对: %+v", got)
	}
	if _, err := e.Meta.GetSession(ctx, s.ID); err != ErrNotFound {
		t.Errorf("改密后会话应被清掉: %v", err)
	}
	now := time.Now()
	if err := e.Meta.SetAdminLastLogin(ctx, a.ID, now); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.Meta.GetAdmin(ctx, a.ID); got.LastLoginAt == nil || !got.LastLoginAt.Equal(now) {
		t.Errorf("最后登录时间不对: %+v", got.LastLoginAt)
	}
	if err := e.Meta.DeleteAdmin(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Meta.GetAdmin(ctx, b.ID); err != ErrNotFound {
		t.Errorf("删除后应报 ErrNotFound: %v", err)
	}
	all, err := e.Meta.ListAdmins(ctx)
	if err != nil || len(all) != 1 || all[0].UserName != "root" {
		t.Errorf("ListAdmins 不对: %+v %v", all, err)
	}

	k := &AccessKey{AccessKey: "AK1", SecretKey: "SK1", Name: "app", Grants: []Grant{{Bucket: "*", Prefix: "", Perm: "readwrite"}, {Bucket: "b", Prefix: "p/", Perm: "readonly"}}, Enabled: true, CreatedBy: "root"}
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	k.ExpiresAt = &exp
	if err := e.Meta.InsertKey(ctx, k); err != nil {
		t.Fatal(err)
	}
	k2, err := e.Meta.GetKey(ctx, "AK1")
	if err != nil || len(k2.Grants) != 2 || k2.Grants[1].Bucket != "b" || k2.Grants[1].Perm != "readonly" || !k2.Enabled || k2.ExpiresAt == nil || !k2.ExpiresAt.Equal(exp) || k2.SecretKey != "SK1" {
		t.Errorf("GetKey 不对: %+v %v", k2, err)
	}
	k2.Name, k2.Enabled, k2.ExpiresAt = "renamed", false, nil
	if err := e.Meta.UpdateKey(ctx, &k2); err != nil {
		t.Fatal(err)
	}
	if k3, _ := e.Meta.GetKey(ctx, "AK1"); k3.Name != "renamed" || k3.Enabled || k3.ExpiresAt != nil {
		t.Errorf("UpdateKey 不对: %+v", k3)
	}
	if err := e.Meta.TouchKey(ctx, "AK1", now); err != nil {
		t.Fatal(err)
	}
	// 「最近使用时间」是攒着批量提交的：这里手动提交一次再查
	e.Meta.(*clusterMeta).flush(ctx)
	if k3, _ := e.Meta.GetKey(ctx, "AK1"); k3.LastUsedAt == nil || !k3.LastUsedAt.Equal(now) {
		t.Errorf("TouchKey 不对: %+v", k3.LastUsedAt)
	}
	if ks, err := e.Meta.ListKeys(ctx); err != nil || len(ks) != 1 {
		t.Errorf("ListKeys 不对: %+v %v", ks, err)
	}
	if err := e.Meta.DeleteKey(ctx, "AK1"); err != nil {
		t.Fatal(err)
	}
	if err := e.Meta.DeleteKey(ctx, "AK1"); err != ErrNotFound {
		t.Errorf("重复删除应报 ErrNotFound: %v", err)
	}
	if err := e.Meta.UpdateKey(ctx, &k2); err != ErrNotFound {
		t.Errorf("更新不存在的密钥应报 ErrNotFound: %v", err)
	}
}

func TestLogsAndSettings(t *testing.T) {
	e := testEngine(t)
	ctx := context.Background()
	old, _ := time.Parse(time.RFC3339, "2020-01-01T00:00:00Z")
	for i := 0; i < 25; i++ {
		if err := e.Meta.InsertLoginLog(ctx, LoginLog{AdminID: 1, UserName: "root", IP: "10.0.0.1", Status: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Meta.InsertLoginLog(ctx, LoginLog{AdminID: 2, UserName: "ops", IP: "10.0.0.2", Status: 0, ErrorMsg: "密码错误", CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	p, err := e.Meta.ListLoginLogs(ctx, 0, 2, 10)
	if err != nil || p.Total != 26 || p.Pages != 3 || len(p.Rows) != 10 || p.Rows[0].ID != 15 || p.Rows[9].ID != 6 {
		t.Errorf("ListLoginLogs 不对: total=%d pages=%d rows=%d first=%d err=%v", p.Total, p.Pages, len(p.Rows), p.Rows[0].ID, err)
	}
	if p, _ := e.Meta.ListLoginLogs(ctx, 2, 1, 10); p.Total != 1 || len(p.Rows) != 1 || p.Rows[0].Status != 0 || p.Rows[0].ErrorMsg != "密码错误" {
		t.Errorf("按管理员过滤不对: %+v", p)
	}
	if p, _ = e.Meta.ListLoginLogs(ctx, 2, 1, 10); p.Rows[0].CreatedAt.IsZero() {
		t.Error("登录日志时间丢失")
	}
	for i := 0; i < 3; i++ {
		if err := e.Meta.InsertOpLog(ctx, OpLog{AdminID: 1, UserName: "root", Action: "建桶", Target: "b" + strings.Repeat("", i), IP: "10.0.0.1"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Meta.InsertOpLog(ctx, OpLog{AdminID: 1, UserName: "root", Action: "旧操作", CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	op, err := e.Meta.ListOpLogs(ctx, 1, 10)
	if err != nil || op.Total != 4 || len(op.Rows) != 4 || op.Rows[0].Action != "建桶" || op.Pages != 1 {
		t.Errorf("ListOpLogs 不对: %+v %v", op, err)
	}
	// 只清一小时以前的：两条 2020 年的旧记录被清掉，刚写的保留
	n, err := e.Meta.PruneLogs(ctx, time.Now().Add(-time.Hour))
	if err != nil || n != 2 {
		t.Errorf("PruneLogs = %d, %v", n, err)
	}
	if p, _ := e.Meta.ListLoginLogs(ctx, 0, 1, 10); p.Total != 25 {
		t.Errorf("清理后登录日志 = %d", p.Total)
	}
	if n, err := e.Meta.DeleteExpiredSessions(ctx, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Errorf("DeleteExpiredSessions = %d, %v", n, err)
	}

	if _, err := e.Meta.GetSetting(ctx, "nope"); err != ErrSettingNotFound {
		t.Errorf("不存在的设置应报 ErrSettingNotFound: %v", err)
	}
	if err := e.Meta.SetSetting(ctx, "jwt", "a"); err != nil {
		t.Fatal(err)
	}
	if err := e.Meta.SetSetting(ctx, "jwt", "b"); err != nil {
		t.Fatal(err)
	}
	if v, err := e.Meta.GetSetting(ctx, "jwt"); err != nil || v != "b" {
		t.Errorf("SetSetting/GetSetting 不对: %q %v", v, err)
	}
}
