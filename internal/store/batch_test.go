package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// 并发写入时主节点把同一时刻排着的命令合成一条日志。这里确认三件事：合并真的发生了；每条命令拿回的是它自己的结果
// （成功、预期内的失败、回填的编号都不会串到别的命令上）；每个节点读到的内容一致。
func TestBatchedWrites(t *testing.T) {
	engines, _, _ := startCluster(t, 3, 2)
	ctx := context.Background()
	mustBucket(t, engines[0], "batch")

	workers, per := 24, 30
	if testing.Short() {
		workers, per = 6, 8
	}
	body := func(w, i int) string {
		return fmt.Sprintf("g%02d-%03d-", w, i) + strings.Repeat(string(rune('a'+w%26)), 3000+w*997+i%7)
	}
	key := func(w, i int) string { return fmt.Sprintf("w%02d/%03d.txt", w, i) }

	var wg sync.WaitGroup
	errs := make(chan error, workers*per)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				// 轮流走三个节点：经主节点提交的和从从节点转过去的都进同一个提交队列
				e := engines[(w+i)%len(engines)]
				b := body(w, i)
				if _, err := e.PutObject(ctx, "batch", key(w, i), strings.NewReader(b), int64(len(b)), Object{}, nil); err != nil {
					errs <- fmt.Errorf("第 %d 个写入方第 %d 个对象（经第 %d 个节点）：%w", w, i, (w+i)%len(engines), err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := leaderOf(engines).g.batched.Load(); n == 0 {
		t.Errorf("%d 个并发写入没有一条进了合并日志", workers*per)
	} else {
		t.Logf("%d 个并发写入里有 %d 条是合并提交的", workers*per, n)
	}

	for w := 0; w < workers; w++ {
		for i := 0; i < per; i++ {
			want := body(w, i)
			for n, e := range engines {
				o, got := get(t, e, "batch", key(w, i))
				if got != want || o.Size != int64(len(want)) {
					t.Fatalf("第 %d 个节点上 %s 的内容不对：长度 %d（应为 %d）", n+1, key(w, i), len(got), len(want))
				}
			}
		}
	}

	// 同一批里有成功也有预期内的失败：拿回来的必须是每条命令自己的结果。
	leader := leaderOf(engines)
	mustBucket(t, leader, "mixed")
	const keys, racers = 12, 30
	for i := range keys {
		put(t, leader, "mixed", fmt.Sprintf("k%02d", i), "x")
	}
	var mu sync.Mutex
	var deleted, bucketOK, dupOK int
	ids := map[int64]string{} // 建出来的管理员编号 → 名字
	var dupID int64
	for r := 0; r < racers; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			// 同一个对象有几个人同时删：只能有一个人成功，别的人拿到「找不到」
			e := engines[r%len(engines)]
			if _, ok, err := e.Meta.DeleteObject(ctx, "mixed", fmt.Sprintf("k%02d", r%keys)); err == nil && ok {
				mu.Lock()
				deleted++
				mu.Unlock()
			} else if err != nil && !errors.Is(err, ErrNoSuchKey) {
				t.Errorf("删除 k%02d：%v", r%keys, err)
			}
			// 同名存储桶、同名管理员都只能建出一个
			if err := e.Meta.InsertBucket(ctx, Bucket{Name: "same-bucket"}); err == nil {
				mu.Lock()
				bucketOK++
				mu.Unlock()
			} else if !errors.Is(err, ErrBucketAlreadyOwned) {
				t.Errorf("建同名存储桶：%v", err)
			}
			a := &Admin{UserName: fmt.Sprintf("adm%02d", r), PasswordHash: "h", Status: 1}
			if err := e.Meta.InsertAdmin(ctx, a); err != nil || a.ID == 0 {
				t.Errorf("建管理员 adm%02d：%v（编号 %d）", r, err, a.ID)
				return
			}
			mu.Lock()
			ids[a.ID] = a.UserName
			mu.Unlock()
			d := &Admin{UserName: "dupadm", PasswordHash: "h", Status: 1}
			if err := e.Meta.InsertAdmin(ctx, d); err == nil {
				mu.Lock()
				dupOK++
				dupID = d.ID
				mu.Unlock()
			} else if !errors.Is(err, ErrNameTaken) {
				t.Errorf("建同名管理员：%v", err)
			}
		}(r)
	}
	wg.Wait()

	if deleted != keys {
		t.Errorf("%d 个对象被删成功了 %d 次，应该恰好各一次", keys, deleted)
	}
	if bucketOK != 1 {
		t.Errorf("同名存储桶建成功了 %d 次，应该只有 1 次", bucketOK)
	}
	if dupOK != 1 || dupID == 0 {
		t.Errorf("同名管理员建成功了 %d 次，应该只有 1 次（编号 %d）", dupOK, dupID)
	}
	if len(ids) != racers {
		t.Errorf("%d 个管理员只拿到 %d 个不同的编号", racers, len(ids))
	}
	e := leader
	e.Barrier(ctx)
	for i := range keys {
		if _, err := e.Meta.GetObject(ctx, "mixed", fmt.Sprintf("k%02d", i)); !errors.Is(err, ErrNoSuchKey) {
			t.Errorf("k%02d 应该已经被删掉了：%v", i, err)
		}
	}
	for id, name := range ids {
		if a, err := e.Meta.GetAdminByName(ctx, name); err != nil || a.ID != id {
			t.Errorf("管理员 %s 的编号对不上：拿回来的是 %d，查到的是 %+v %v", name, id, a, err)
		}
	}
	if a, err := e.Meta.GetAdminByName(ctx, "dupadm"); err != nil || a.ID != dupID {
		t.Errorf("同名管理员里成功的那一个编号对不上：拿回来的是 %d，查到的是 %+v %v", dupID, a, err)
	}
}

// 合并日志落盘之后重启：回放时整条一起跳过，桶用量和累计流量都不能多做一遍，对象都还在。
func TestBatchedWritesSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	opts := Options{NodeID: "n1", Listen: freeAddr(t), Secret: "restart-secret-0123456789", Replicas: 1}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := func() (*Engine, context.CancelFunc) {
		t.Helper()
		e, err := Open(dir, opts, log)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		cctx, cancel := context.WithCancel(context.Background())
		go e.Run(cctx)
		deadline := time.Now().Add(15 * time.Second)
		for !e.g.isLeader() {
			if time.Now().After(deadline) {
				t.Fatal("单节点 15 秒内没有就绪")
			}
			time.Sleep(50 * time.Millisecond)
		}
		e.Barrier(context.Background())
		return e, cancel
	}
	stop := func(e *Engine, cancel context.CancelFunc) {
		cancel()
		_ = e.Close()
	}

	const workers, per = 16, 25
	body := func(w, i int) string { return fmt.Sprintf("r%02d-%03d-", w, i) + strings.Repeat("z", 2000+w*13+i) }
	hour := time.Now().UTC().Truncate(time.Hour)
	var wantBytes int64
	check := func(e *Engine, phase string) {
		t.Helper()
		ctx := context.Background()
		e.Barrier(ctx)
		usage, err := e.Meta.BucketUsage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if u := usage["batch"]; u.Objects != workers*per || u.Size != wantBytes {
			t.Errorf("%s：桶用量应该是 %d 个对象、%d 字节，现在是 %+v（旧日志被重做会翻倍）", phase, workers*per, wantBytes, u)
		}
		if bs, err := e.Meta.QueryTraffic(ctx, hour.Add(-time.Second)); err != nil || len(bs) != 1 || bs[0].IngressBytes != workers*per*3 || bs[0].Requests != workers*per {
			t.Errorf("%s：流量应该是累计 %d 字节、%d 次请求（重做会多算）：%+v %v", phase, workers*per*3, workers*per, bs, err)
		}
		for w := 0; w < workers; w++ {
			for i := 0; i < per; i++ {
				if _, got := get(t, e, "batch", fmt.Sprintf("w%02d/%03d", w, i)); got != body(w, i) {
					t.Fatalf("%s：w%02d/%03d 读回不对", phase, w, i)
				}
			}
		}
	}

	e, cancel := start()
	ctx := context.Background()
	mustBucket(t, e, "batch")
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(2)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				b := body(w, i)
				if _, err := e.PutObject(ctx, "batch", fmt.Sprintf("w%02d/%03d", w, i), strings.NewReader(b), int64(len(b)), Object{}, nil); err != nil {
					t.Errorf("写 w%02d/%03d：%v", w, i, err)
					return
				}
			}
		}(w)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				if err := e.Meta.RecordTraffic(ctx, hour, 3, 0, 1); err != nil {
					t.Errorf("记流量：%v", err)
					return
				}
			}
		}(w)
	}
	for w := 0; w < workers; w++ {
		for i := 0; i < per; i++ {
			wantBytes += int64(len(body(w, i)))
		}
	}
	wg.Wait()
	e.Meta.(*clusterMeta).flush(ctx)
	if n := e.g.batched.Load(); n == 0 {
		t.Errorf("没有一条命令进了合并日志")
	}
	check(e, "写入之后还没重启")
	stop(e, cancel)

	e, cancel = start()
	defer stop(e, cancel)
	check(e, "重启之后")
}
