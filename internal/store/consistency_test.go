package store

import (
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"
)

// TestReadYourWrites 读己之写：刚写完的对象紧接着读，必须读得到，读到的也必须是刚写的那一份。
// 同时放很多别的读请求在跑。读走的是只读连接，快照由 SQLite 给；读的人一多，它可能给一个比事务开始
// 还要早的快照，这里就是要把这种情况数出来。
func TestReadYourWrites(t *testing.T) {
	ctx := context.Background()
	e := testEngine(t)
	mustBucket(t, e, "ryw")
	const objects, readers, rounds = 2000, 8, 600
	for i := 0; i < objects; i++ {
		put(t, e, "ryw", fmt.Sprintf("old/%06d", i), "x")
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < readers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			n := 0
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, f, err := e.GetObject(ctx, "ryw", fmt.Sprintf("old/%06d", (g*977+n)%objects))
				n++
				if err == nil {
					_, _ = io.Copy(io.Discard, f)
					_ = f.Close()
				}
			}
		}(g)
	}
	defer func() {
		close(stop)
		wg.Wait()
	}()

	var missing, stale int
	var firstMissing, firstStale string
	start := time.Now()
	for i := 0; i < rounds; i++ {
		key := fmt.Sprintf("hot/%06d", i%50)
		body := fmt.Sprintf("version-%d", i)
		put(t, e, "ryw", key, body)
		_, f, err := e.GetObject(ctx, "ryw", key)
		if err != nil {
			missing++
			if firstMissing == "" {
				firstMissing = fmt.Sprintf("第 %d 轮 %s: %v", i, key, err)
			}
			continue
		}
		b, err := io.ReadAll(f)
		_ = f.Close()
		if err == nil && string(b) != body {
			stale++
			if firstStale == "" {
				firstStale = fmt.Sprintf("第 %d 轮 %s: 读到 %q", i, key, string(b))
			}
		}
	}
	t.Logf("%d 轮写后立刻读，用时 %s：读不到 %d 次，读到旧内容 %d 次", rounds, time.Since(start).Round(time.Millisecond), missing, stale)
	if missing > 0 || stale > 0 {
		t.Errorf("读不到 %d 次（%s）；读到旧内容 %d 次（%s）", missing, firstMissing, stale, firstStale)
	}
}
