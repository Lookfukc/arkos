package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

// 条件写入：条件在提交的那一步判断。同一个位置上并发的「必须没有对象」只放进去一个，其余的都回「已经有了」。
func TestConditionalPutAdmitsOneConcurrentWriter(t *testing.T) {
	n := startNode(t, "cond", "", 1)
	waitReady(t, n)
	objectShardReady(t, n.e)
	ctx := context.Background()
	mkBucket(t, n.e, "books")
	claim := &WriteCond{IfNoneMatch: "*"}

	var wg sync.WaitGroup
	var mu sync.Mutex
	won, refused := 0, 0
	for i := range 12 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := n.e.PutObjectIf(ctx, "books", "claim", bytes.NewReader([]byte(fmt.Sprintf("writer %02d", i))), 9,
				Object{ContentType: "text/plain"}, nil, claim)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case errors.Is(err, ErrConditionalRequestConflict):
				refused++
			default:
				t.Errorf("第 %d 个写入的错误不该是 %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	if won != 1 || refused != 11 {
		t.Fatalf("12 个并发的条件写入应当只成功 1 个，实际成功 %d、被拒 %d", won, refused)
	}
	usage, err := n.e.Meta.BucketUsage(ctx)
	if err != nil || usage["books"].Objects != 1 || usage["books"].Size != 9 {
		t.Fatalf("成功的写入只有一份，用量应当是 1 个对象 9 字节，实际 %+v（%v）", usage["books"], err)
	}
}

// 条件写入的四种条件：用 ETag 要求「是它」「不是它」，用 * 要求「有对象」「没有对象」。
// 条件不成立时什么都不写，同名的旧对象原样留着；超过内联上限的对象刚写进卷的那几段也要作废。
func TestConditionalWriteChecksTheObjectNowAtThatKey(t *testing.T) {
	n := startNode(t, "cond2", "", 1)
	waitReady(t, n)
	objectShardReady(t, n.e)
	ctx := context.Background()
	mkBucket(t, n.e, "books")
	put := func(key string, data []byte, cond *WriteCond) (Object, error) {
		t.Helper()
		return n.e.PutObjectIf(ctx, "books", key, bytes.NewReader(data), int64(len(data)), Object{ContentType: "application/octet-stream"}, nil, cond)
	}
	space := func() BucketStat {
		t.Helper()
		usage, err := n.e.Meta.BucketUsage(ctx)
		if err != nil {
			t.Fatalf("读用量失败: %v", err)
		}
		return usage["books"]
	}
	want := func(err, target error) {
		t.Helper()
		if !errors.Is(err, target) {
			t.Fatalf("想要 %v，实际 %v", target, err)
		}
	}
	data := pattern(int(MaxInlineSize) + 1<<20)

	// 位置上还没有对象：要求「有对象」的条件都不成立。
	want(putError(put("doc", data, &WriteCond{IfMatch: "*"})), ErrPreconditionFailed)
	want(putError(put("doc", data, &WriteCond{IfMatch: `"deadbeef"`})), ErrPreconditionFailed)
	want(putError(put("doc", data, &WriteCond{IfMatch: "*", IfNoneMatch: "*"})), ErrPreconditionFailed)
	if u := space(); u.Objects != 0 || u.Size != 0 {
		t.Fatalf("条件不成立的写入不该留下东西，用量是 %+v", u)
	}

	// 要求「没有对象」成立，写进去。
	first, err := put("doc", data, &WriteCond{IfNoneMatch: "*"})
	if err != nil {
		t.Fatalf("位置上没有对象时 If-None-Match: * 成立，应当写进去: %v", err)
	}
	before := space()
	other := append(append([]byte{}, data...), 1, 2, 3)

	// 位置上有对象：要求「没有对象」、或者 ETag 对不上的，都不成立。
	want(putError(put("doc", other, &WriteCond{IfNoneMatch: "*"})), ErrConditionalRequestConflict)
	want(putError(put("doc", other, &WriteCond{IfNoneMatch: `"abc", W/` + first.ETag + `"`})), ErrPreconditionFailed)
	want(putError(put("doc", other, &WriteCond{IfMatch: `"abc"`})), ErrPreconditionFailed)
	want(putError(put("doc", other, &WriteCond{IfMatch: first.ETag, IfNoneMatch: "*"})), ErrConditionalRequestConflict)
	if u := space(); u != before {
		t.Fatalf("条件不成立的写入不该动用量：原来是 %+v，现在是 %+v", before, u)
	}
	if cur, _, _, ok, err := n.e.Meta.GetObject(ctx, "books", "doc"); err != nil || !ok || cur.ETag != first.ETag {
		t.Fatalf("条件不成立的写入之后旧对象要原样留着: %+v %v %v", cur, ok, err)
	}

	// 两个条件都成立：是刚才那一份，并且不是列表里的任何一个。
	second, err := put("doc", other, &WriteCond{IfMatch: `"` + first.ETag + `"`, IfNoneMatch: `"other", "abc"`})
	if err != nil || second.ETag == first.ETag {
		t.Fatalf("两个条件都成立时应当写进去: %+v %v", second, err)
	}
	if u := space(); u.Objects != 1 || u.Size != int64(len(other)) {
		t.Fatalf("替换之后用量应当是 1 个对象 %d 字节，实际 %+v", len(other), u)
	}
}

func putError(_ Object, err error) error { return err }
