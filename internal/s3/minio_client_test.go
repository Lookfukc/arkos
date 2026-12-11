package s3

// 用 minio-go 当真实客户端，对着我们的服务端走一遍。签名、分片、流式校验这些，自己写的客户端
// 和自己写的服务端对上了不算数，得让用得最多的那一个 SDK 也认。

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type e2e struct {
	t    *testing.T
	srv  *httptest.Server
	cli  *minio.Client
	core *minio.Core
}

// newE2E 起一个真实监听的服务端，再建一个管理密钥的 minio 客户端。
func newE2E(t *testing.T, ak, sk, region string) *e2e {
	t.Helper()
	h := newTestHandler(t)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cli, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{
		Creds:  credentials.NewStaticV4(ak, sk, ""),
		Secure: false,
		Region: region,
	})
	if err != nil {
		t.Fatalf("建 minio 客户端失败：%v", err)
	}
	return &e2e{t: t, srv: srv, cli: cli, core: &minio.Core{Client: cli}}
}

func (e *e2e) ok(err error, what string) {
	e.t.Helper()
	if err != nil {
		e.t.Fatalf("%s 失败：%+v", what, err)
	}
}

func (e *e2e) code(err error) string {
	return minio.ToErrorResponse(err).Code
}

func unquote(etag string) string { return strings.Trim(etag, `"`) }

// lowerMeta 把元数据的键统一成小写再比：服务端存的是小写，客户端拿到的是 Go 规范化过的头名（Owner）。
func lowerMeta(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[strings.ToLower(k)] = v
	}
	return out
}

// pseudoRandom 造一段可复现的伪随机数据：不要全零，免得分片、偏移算错了也看不出来。
func pseudoRandom(n int) []byte {
	out := make([]byte, n)
	r := rand.New(rand.NewPCG(7, 11))
	for i := range out {
		out[i] = byte(r.IntN(256))
	}
	return out
}

func TestMinioBucketAndObject(t *testing.T) {
	e := newE2E(t, adminAK, adminSK, testRegion)
	ctx := context.Background()
	bucket := "e2e-bucket"

	e.ok(e.cli.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: testRegion}), "建桶")
	ok, err := e.cli.BucketExists(ctx, bucket)
	e.ok(err, "查桶")
	if !ok {
		t.Fatal("刚建的桶查不到")
	}
	ok, err = e.cli.BucketExists(ctx, "no-such-bucket")
	e.ok(err, "查不存在的桶")
	if ok {
		t.Fatal("不存在的桶说存在")
	}

	data := pseudoRandom(300 * 1024)
	info, err := e.cli.PutObject(ctx, bucket, "dir/中文 文件.bin", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{
		ContentType:  "application/octet-stream",
		UserMetadata: map[string]string{"Owner": "arkos", "Note": "第一版"},
	})
	e.ok(err, "上传")
	sum := md5.Sum(data)
	if want := hex.EncodeToString(sum[:]); unquote(info.ETag) != want || info.Size != int64(len(data)) {
		t.Fatalf("上传回执不对：ETag=%s Size=%d，想要 %s %d", info.ETag, info.Size, want, len(data))
	}

	st, err := e.cli.StatObject(ctx, bucket, "dir/中文 文件.bin", minio.StatObjectOptions{})
	e.ok(err, "取对象属性")
	if unquote(st.ETag) != unquote(info.ETag) || st.Size != int64(len(data)) || st.ContentType != "application/octet-stream" {
		t.Fatalf("对象属性不对：%+v", st)
	}
	if meta := lowerMeta(st.UserMetadata); meta["owner"] != "arkos" || meta["note"] != "第一版" || st.LastModified.IsZero() {
		t.Fatalf("对象的自定义元数据不对：%+v", st.UserMetadata)
	}

	obj, err := e.cli.GetObject(ctx, bucket, "dir/中文 文件.bin", minio.GetObjectOptions{})
	e.ok(err, "取对象")
	got, err := io.ReadAll(obj)
	e.ok(err, "读对象")
	e.ok(obj.Close(), "关对象")
	if !bytes.Equal(got, data) {
		t.Fatalf("读回的内容不一样：长度 %d，想要 %d", len(got), len(data))
	}
	// 只取中间一段（Range 请求）。
	var rangeOpts minio.GetObjectOptions
	e.ok(rangeOpts.SetRange(1000, 1000+4096-1), "设范围")
	obj, err = e.cli.GetObject(ctx, bucket, "dir/中文 文件.bin", rangeOpts)
	e.ok(err, "按范围取对象")
	got, err = io.ReadAll(obj)
	e.ok(err, "按范围读")
	e.ok(obj.Close(), "关对象")
	if !bytes.Equal(got, data[1000:1000+4096]) {
		t.Fatalf("按范围读回的内容不对：长度 %d", len(got))
	}
	// 读到一半就关：服务端不能因此记成错误，更不能挂。
	obj, err = e.cli.GetObject(ctx, bucket, "dir/中文 文件.bin", minio.GetObjectOptions{})
	e.ok(err, "取对象")
	buf := make([]byte, 16)
	_, err = io.ReadFull(obj, buf)
	e.ok(err, "读开头")
	e.ok(obj.Close(), "关对象")

	_, err = e.cli.StatObject(ctx, bucket, "missing.txt", minio.StatObjectOptions{})
	if err == nil || e.code(err) != "NoSuchKey" {
		t.Fatalf("取不存在的对象应当报 NoSuchKey：%v（%s）", err, e.code(err))
	}

	// 复制：带新的元数据（要显式声明 REPLACE，否则按原样复制，客户端给的 Content-Type 也不算数）。
	_, err = e.cli.CopyObject(ctx,
		minio.CopyDestOptions{Bucket: bucket, Object: "copy/副本.bin", ContentType: "text/plain", UserMetadata: map[string]string{"Note": "副本"}, ReplaceMetadata: true},
		minio.CopySrcOptions{Bucket: bucket, Object: "dir/中文 文件.bin"})
	e.ok(err, "复制")
	st, err = e.cli.StatObject(ctx, bucket, "copy/副本.bin", minio.StatObjectOptions{})
	e.ok(err, "取副本属性")
	if meta := lowerMeta(st.UserMetadata); unquote(st.ETag) != unquote(info.ETag) || st.ContentType != "text/plain" || meta["note"] != "副本" {
		t.Fatalf("副本的属性不对：%+v", st)
	}
	if _, has := lowerMeta(st.UserMetadata)["owner"]; has {
		t.Fatalf("换了元数据就不该带上旧的了：%+v", st.UserMetadata)
	}
	// 不换元数据的复制。
	_, err = e.cli.CopyObject(ctx,
		minio.CopyDestOptions{Bucket: bucket, Object: "copy/原样.bin"},
		minio.CopySrcOptions{Bucket: bucket, Object: "dir/中文 文件.bin"})
	e.ok(err, "原样复制")
	st, err = e.cli.StatObject(ctx, bucket, "copy/原样.bin", minio.StatObjectOptions{})
	e.ok(err, "取原样副本属性")
	if meta := lowerMeta(st.UserMetadata); meta["owner"] != "arkos" || st.ContentType != "application/octet-stream" {
		t.Fatalf("原样复制应当带上源的元数据：%+v", st)
	}

	// 列举。顺序是对象名的字节序（UTF-8），「副本」排在「原样」前面。
	list := func(opts minio.ListObjectsOptions) []string {
		var keys []string
		for o := range e.cli.ListObjects(ctx, bucket, opts) {
			e.ok(o.Err, "列举")
			keys = append(keys, o.Key)
		}
		return keys
	}
	if got := list(minio.ListObjectsOptions{Recursive: true}); strings.Join(got, "|") != "copy/副本.bin|copy/原样.bin|dir/中文 文件.bin" {
		t.Fatalf("递归列举不对：%q", got)
	}
	if got := list(minio.ListObjectsOptions{Recursive: false}); strings.Join(got, "|") != "copy/|dir/" {
		t.Fatalf("带分隔符的列举不对：%q", got)
	}
	if got := list(minio.ListObjectsOptions{Recursive: true, Prefix: "copy/"}); strings.Join(got, "|") != "copy/副本.bin|copy/原样.bin" {
		t.Fatalf("按前缀列举不对：%q", got)
	}
	// 每页 1 条，逼着它翻页。
	if got := list(minio.ListObjectsOptions{Recursive: true, MaxKeys: 1}); len(got) != 3 {
		t.Fatalf("翻页列举不对：%q", got)
	}
	buckets, err := e.cli.ListBuckets(ctx)
	e.ok(err, "列桶")
	if len(buckets) != 1 || buckets[0].Name != bucket || buckets[0].CreationDate.IsZero() {
		t.Fatalf("列桶不对：%+v", buckets)
	}

	// 预签名地址：不带任何签名头，浏览器直接打开。
	pu, err := e.cli.PresignedGetObject(ctx, bucket, "dir/中文 文件.bin", 10*time.Minute, nil)
	e.ok(err, "生成预签名的下载地址")
	resp, err := http.Get(pu.String())
	e.ok(err, "按预签名地址下载")
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
		t.Fatalf("预签名下载不对：%d 长度 %d", resp.StatusCode, len(body))
	}
	pu, err = e.cli.PresignedPutObject(ctx, bucket, "presigned.txt", 10*time.Minute)
	e.ok(err, "生成预签名的上传地址")
	putReq, err := http.NewRequest(http.MethodPut, pu.String(), strings.NewReader("by presigned url"))
	e.ok(err, "构造预签名上传请求")
	putReq.Header.Set("Content-Type", "text/plain")
	resp, err = http.DefaultClient.Do(putReq)
	e.ok(err, "按预签名地址上传")
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("预签名上传不对：%d", resp.StatusCode)
	}
	st, err = e.cli.StatObject(ctx, bucket, "presigned.txt", minio.StatObjectOptions{})
	e.ok(err, "取预签名上传的对象")
	if st.Size != int64(len("by presigned url")) {
		t.Fatalf("预签名上传的对象大小不对：%d", st.Size)
	}
	// 过期的地址要被拒。
	pu, err = e.cli.PresignedGetObject(ctx, bucket, "presigned.txt", time.Second, nil)
	e.ok(err, "生成很快过期的地址")
	time.Sleep(1100 * time.Millisecond)
	resp, err = http.Get(pu.String())
	e.ok(err, "用过期地址下载")
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("过期的预签名地址应当 403：%d", resp.StatusCode)
	}

	// 单个删、批量删。
	e.ok(e.cli.RemoveObject(ctx, bucket, "presigned.txt", minio.RemoveObjectOptions{}), "删对象")
	ch := make(chan minio.ObjectInfo, 2)
	ch <- minio.ObjectInfo{Key: "copy/原样.bin"}
	ch <- minio.ObjectInfo{Key: "copy/副本.bin"}
	close(ch)
	for r := range e.cli.RemoveObjects(ctx, bucket, ch, minio.RemoveObjectsOptions{}) {
		t.Fatalf("批量删除出错：%+v", r)
	}
	if got := list(minio.ListObjectsOptions{Recursive: true}); strings.Join(got, "|") != "dir/中文 文件.bin" {
		t.Fatalf("删除后列举不对：%q", got)
	}

	// 删桶：非空时不行，清空后可以。
	err = e.cli.RemoveBucket(ctx, bucket)
	if err == nil || e.code(err) != "BucketNotEmpty" {
		t.Fatalf("桶非空时删桶应当报 BucketNotEmpty：%v（%s）", err, e.code(err))
	}
	e.ok(e.cli.RemoveObject(ctx, bucket, "dir/中文 文件.bin", minio.RemoveObjectOptions{}), "删对象")
	e.ok(e.cli.RemoveBucket(ctx, bucket), "删桶")
	ok, err = e.cli.BucketExists(ctx, bucket)
	e.ok(err, "查桶")
	if ok {
		t.Fatal("删掉的桶还能查到")
	}
}

func TestMinioMultipartUpload(t *testing.T) {
	e := newE2E(t, adminAK, adminSK, testRegion)
	ctx := context.Background()
	const bucket = "e2e-multipart"
	e.ok(e.cli.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: testRegion}), "建桶")

	// 17 MiB：超过单片下限，客户端自动分片。分几片由客户端定，服务端只管把每片拼对。
	data := pseudoRandom(17 << 20)
	info, err := e.cli.PutObject(ctx, bucket, "big.bin", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{ContentType: "application/x-big"})
	e.ok(err, "分片上传")
	if _, n, ok := strings.Cut(info.ETag, "-"); !ok || n == "1" || n == "0" {
		t.Fatalf("应当走分片上传：%s", info.ETag)
	}
	st, err := e.cli.StatObject(ctx, bucket, "big.bin", minio.StatObjectOptions{})
	e.ok(err, "取属性")
	if st.Size != int64(len(data)) {
		t.Fatalf("大小不对：%d", st.Size)
	}
	obj, err := e.cli.GetObject(ctx, bucket, "big.bin", minio.GetObjectOptions{})
	e.ok(err, "取对象")
	got, err := io.ReadAll(obj)
	e.ok(err, "读对象")
	e.ok(obj.Close(), "关对象")
	if !bytes.Equal(got, data) {
		t.Fatalf("读回的内容不一样：长度 %d", len(got))
	}

	// 不知道大小：客户端边读边分片。
	info, err = e.cli.PutObject(ctx, bucket, "unknown-size.bin", io.LimitReader(bytes.NewReader(append(append([]byte{}, data...), data...)), 13<<20), -1, minio.PutObjectOptions{})
	e.ok(err, "未知大小的上传")
	if info.Size != 13<<20 {
		t.Fatalf("未知大小上传回的大小不对：%d", info.Size)
	}

	// 带尾部校验和的上传：每种算法都来一遍。
	for name, cs := range map[string]minio.ChecksumType{
		"crc32": minio.ChecksumCRC32, "crc32c": minio.ChecksumCRC32C, "crc64nvme": minio.ChecksumCRC64NVME, "sha256": minio.ChecksumSHA256, "sha1": minio.ChecksumSHA1,
	} {
		payload := data[:6<<20] // 超过一片，走分片
		_, err := e.cli.PutObject(ctx, bucket, "checksum-"+name+".bin", bytes.NewReader(payload), int64(len(payload)), minio.PutObjectOptions{AutoChecksum: cs})
		e.ok(err, "带 "+name+" 尾部校验和的上传")
		obj, err := e.cli.GetObject(ctx, bucket, "checksum-"+name+".bin", minio.GetObjectOptions{})
		e.ok(err, "取对象")
		got, err := io.ReadAll(obj)
		e.ok(err, "读对象")
		e.ok(obj.Close(), "关对象")
		if !bytes.Equal(got, payload) {
			t.Fatalf("%s 校验的上传读回的内容不对", name)
		}
	}
	// Content-MD5。
	_, err = e.cli.PutObject(ctx, bucket, "with-md5.bin", bytes.NewReader(data[:1<<20]), 1<<20, minio.PutObjectOptions{SendContentMd5: true})
	e.ok(err, "带 Content-MD5 的上传")
	// 关掉分片：整体一次传。
	_, err = e.cli.PutObject(ctx, bucket, "single.bin", bytes.NewReader(data[:7<<20]), 7<<20, minio.PutObjectOptions{DisableMultipart: true})
	e.ok(err, "不分片的上传")
	// 指定分片大小、并行上传。
	_, err = e.cli.PutObject(ctx, bucket, "parallel.bin", bytes.NewReader(data[:12<<20]), 12<<20, minio.PutObjectOptions{PartSize: 5 << 20, ConcurrentStreamParts: true})
	e.ok(err, "并行分片上传")

	// 用底层接口手动走一遍分片流程。三片的大小自己定，ETag 才能精确核对：
	// 它是「各片 MD5 拼起来再 MD5」加片数。
	uploadID, err := e.core.NewMultipartUpload(ctx, bucket, "manual.bin", minio.PutObjectOptions{ContentType: "text/x-manual"})
	e.ok(err, "发起分片上传")
	// 各片（最后一片除外）都得够 5 MiB，否则服务端会拒。
	sizes := []int{5 << 20, 5 << 20, 1 << 20}
	parts := make([]minio.CompletePart, 0, len(sizes))
	var concat []byte
	for n, size := range sizes {
		p := data[:size]
		pr, err := e.core.PutObjectPart(ctx, bucket, "manual.bin", uploadID, n+1, bytes.NewReader(p), int64(len(p)), minio.PutObjectPartOptions{})
		e.ok(err, "上传第 "+strconv.Itoa(n+1)+" 片")
		parts = append(parts, minio.CompletePart{PartNumber: pr.PartNumber, ETag: pr.ETag})
		sum := md5.Sum(p)
		concat = append(concat, sum[:]...)
	}
	lp, err := e.core.ListObjectParts(ctx, bucket, "manual.bin", uploadID, 0, 100)
	e.ok(err, "列分片")
	if len(lp.ObjectParts) != 3 || lp.ObjectParts[2].PartNumber != 3 || lp.Bucket != bucket || lp.Key != "manual.bin" || lp.UploadID != uploadID {
		t.Fatalf("列分片不对：%+v", lp)
	}
	lu, err := e.core.ListMultipartUploads(ctx, bucket, "", "", "", "", 100)
	e.ok(err, "列进行中的上传")
	if len(lu.Uploads) != 1 || lu.Uploads[0].UploadID != uploadID || lu.Uploads[0].Key != "manual.bin" || lu.Bucket != bucket {
		t.Fatalf("列进行中的上传不对：%+v", lu)
	}
	up, err := e.core.CompleteMultipartUpload(ctx, bucket, "manual.bin", uploadID, parts, minio.PutObjectOptions{})
	if err != nil {
		t.Fatalf("合并分片失败：%v", err)
	}
	all := md5.Sum(concat)
	if want := hex.EncodeToString(all[:]) + "-3"; up.ETag != want {
		t.Fatalf("合并后的 ETag 不对：%s，想要 %s", up.ETag, want)
	}
	st, err = e.cli.StatObject(ctx, bucket, "manual.bin", minio.StatObjectOptions{})
	e.ok(err, "取手动分片上传的对象")
	if st.Size != 11<<20 || unquote(st.ETag) != up.ETag {
		t.Fatalf("手动分片上传的对象不对：大小 %d ETag %s", st.Size, st.ETag)
	}
	// 中途放弃。
	uploadID, err = e.core.NewMultipartUpload(ctx, bucket, "aborted.bin", minio.PutObjectOptions{})
	e.ok(err, "发起分片上传")
	_, err = e.core.PutObjectPart(ctx, bucket, "aborted.bin", uploadID, 1, bytes.NewReader(data[:5<<20]), 5<<20, minio.PutObjectPartOptions{})
	e.ok(err, "上传分片")
	e.ok(e.core.AbortMultipartUpload(ctx, bucket, "aborted.bin", uploadID), "放弃分片上传")
	lu, err = e.core.ListMultipartUploads(ctx, bucket, "", "", "", "", 100)
	e.ok(err, "列进行中的上传")
	if len(lu.Uploads) != 0 {
		t.Fatalf("放弃后不该还有进行中的上传：%+v", lu.Uploads)
	}
}

// 客户端不指定区域时，minio-go 会先问服务端 bucket 在哪个区域，再按那个区域签名。
func TestMinioRegionDiscovery(t *testing.T) {
	e := newE2E(t, adminAK, adminSK, "")
	ctx := context.Background()
	const bucket = "e2e-region"
	e.ok(e.cli.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}), "建桶")
	_, err := e.cli.PutObject(ctx, bucket, "a.txt", strings.NewReader("region"), 6, minio.PutObjectOptions{})
	e.ok(err, "上传")
	obj, err := e.cli.GetObject(ctx, bucket, "a.txt", minio.GetObjectOptions{})
	e.ok(err, "取对象")
	got, err := io.ReadAll(obj)
	e.ok(err, "读对象")
	obj.Close()
	if string(got) != "region" {
		t.Fatalf("读回的内容不对：%q", got)
	}
}

// 只读密钥能读不能写；服务端拒绝时，客户端拿到的应当是 S3 规定的错误码。
func TestMinioPermissionErrors(t *testing.T) {
	e := newE2E(t, roAK, roSK, testRegion)
	ctx := context.Background()
	obj, err := e.cli.GetObject(ctx, "pub", "o.txt", minio.GetObjectOptions{})
	if err == nil {
		_, err = io.ReadAll(obj)
		obj.Close()
	}
	if err == nil || e.code(err) != "NoSuchBucket" {
		t.Fatalf("只读密钥读还没有的桶：%v（%s）", err, e.code(err))
	}
	_, err = e.cli.PutObject(ctx, "pub", "x.txt", strings.NewReader("x"), 1, minio.PutObjectOptions{})
	if err == nil || e.code(err) != "AccessDenied" {
		t.Fatalf("只读密钥上传应当报 AccessDenied：%v（%s）", err, e.code(err))
	}
	err = e.cli.RemoveObject(ctx, "pub", "x.txt", minio.RemoveObjectOptions{})
	if err == nil || e.code(err) != "AccessDenied" {
		t.Fatalf("只读密钥删除应当报 AccessDenied：%v（%s）", err, e.code(err))
	}
	// 密钥不对。
	bad := newE2E(t, adminAK, "wrong-secret", testRegion)
	if _, err := bad.cli.ListBuckets(ctx); err == nil || bad.code(err) != "SignatureDoesNotMatch" {
		t.Fatalf("密钥不对应当报 SignatureDoesNotMatch：%v（%s）", err, bad.code(err))
	}
}
