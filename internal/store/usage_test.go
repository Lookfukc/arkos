package store

import (
	"context"
	"testing"
	"time"
)

// TestBucketUsageCountsObjects 桶的用量（个数、字节数）要跟着上传走：控制台的桶详情、概览、配额都看它。
// 按前缀统计的用量和个数是现数出来的，也要对。
func TestBucketUsageCountsObjects(t *testing.T) {
	n := startNode(t, "n1", "", 1)
	e := n.e
	waitReady(t, n)
	ctx := context.Background()

	for _, name := range []string{"mixed", "open"} {
		if err := e.Meta.InsertBucket(ctx, Bucket{Name: name, CreatedAt: time.Now()}); err != nil {
			t.Fatalf("建桶 %s: %v", name, err)
		}
	}
	putObj(t, e, "mixed", "docs/a.txt", []byte("aaaaa"), "text/plain")
	putObj(t, e, "mixed", "docs/2026/b.txt", []byte("bbbbb"), "text/plain")
	putObj(t, e, "mixed", "private/secret.bin", pattern(100), "application/octet-stream")
	putObj(t, e, "open", "readme.txt", []byte("hello"), "text/plain")

	usage, err := e.Meta.BucketUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u := usage["mixed"]; u.Objects != 3 || u.Size != 110 {
		t.Errorf("mixed 的用量应当是 3 个共 110 字节，得到 %+v", u)
	}
	if u := usage["open"]; u.Objects != 1 || u.Size != 5 {
		t.Errorf("open 的用量应当是 1 个共 5 字节，得到 %+v", u)
	}
	if cnt, err := e.Meta.CountObjects(ctx, "mixed", "docs/"); err != nil || cnt != 2 {
		t.Errorf("docs/ 下应当有 2 个对象，得到 %d %v", cnt, err)
	}
	if u, err := e.Meta.PrefixUsage(ctx, "mixed", []string{"docs/"}); err != nil || u.Objects != 2 || u.Size != 10 {
		t.Errorf("docs/ 的用量应当是 2 个共 10 字节，得到 %+v %v", u, err)
	}

	// 覆盖写同一个对象：个数不加，字节数按差额走。删掉之后数字跟着退。
	putObj(t, e, "open", "readme.txt", []byte("hello, world"), "text/plain")
	if usage, err = e.Meta.BucketUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if u := usage["open"]; u.Objects != 1 || u.Size != 12 {
		t.Errorf("覆盖之后应当是 1 个共 12 字节，得到 %+v", u)
	}
	if err := e.DeleteObject(ctx, "mixed", "private/secret.bin"); err != nil {
		t.Fatal(err)
	}
	if usage, err = e.Meta.BucketUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if u := usage["mixed"]; u.Objects != 2 || u.Size != 10 {
		t.Errorf("删除之后应当是 2 个共 10 字节，得到 %+v", u)
	}
}

// 批量删除的清单里同一个对象名写了两遍：只删一次，用量也只扣一次（每个对象名在这一次提交里都还在）。
func TestDeletingTheSameKeyTwiceInOneBatchCountsOnce(t *testing.T) {
	n := startNode(t, "n1", "", 1)
	e := n.e
	waitReady(t, n)
	ctx := context.Background()
	if err := e.Meta.InsertBucket(ctx, Bucket{Name: "books", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	putObj(t, e, "books", "a", []byte("aaaa"), "text/plain")
	putObj(t, e, "books", "b", []byte("bbbb"), "text/plain")
	putObj(t, e, "books", "c", []byte("cccc"), "text/plain")

	deleted, err := e.DeleteObjects(ctx, "books", []string{"a", "a", "b", "b", "a", "missing", "missing"})
	if err != nil || deleted != 2 {
		t.Fatalf("a、b 各删一次，应当删掉 2 个，实际 %d %v", deleted, err)
	}
	usage, err := e.Meta.BucketUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u := usage["books"]; u.Objects != 1 || u.Size != 4 {
		t.Errorf("删完应当剩 1 个共 4 字节，得到 %+v", u)
	}
	if err := e.DeleteObject(ctx, "books", "c"); err != nil {
		t.Fatal(err)
	}
	if usage, err = e.Meta.BucketUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if u := usage["books"]; u.Objects != 0 || u.Size != 0 {
		t.Errorf("最后一个删完应当是 0 个 0 字节，得到 %+v", u)
	}
}
