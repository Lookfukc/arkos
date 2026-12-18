package volume

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

// 很多写入同时到一个卷上、副本那边还没有这个卷：几批是并行落的（见 flushOne），也是并行推的。
// 不能有记录被标成「副本没收到」，最后两个节点上的卷要一模一样。
func TestConcurrentBatchesToFreshReplica(t *testing.T) {
	var mu sync.Mutex
	var bads []string
	a, b, vol := pair(t, func(_, addr string) {
		mu.Lock()
		bads = append(bads, addr)
		mu.Unlock()
	})
	const writers, each, size = 12, 40, 256 << 10
	var wg sync.WaitGroup
	var failed atomic.Int32
	for w := range writers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			buf := make([]byte, size)
			for i := range each {
				binary.BigEndian.PutUint32(buf, uint32(w*each+i))
				_, miss, err := a.s.Append(context.Background(), vol, []string{b.addr}, buf)
				if err != nil {
					t.Errorf("写第 %d 条：%v", w*each+i, err)
					return
				}
				if len(miss) > 0 {
					failed.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()
	if n := failed.Load(); n > 0 {
		t.Errorf("有 %d 条记录被告知副本没收到", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bads) > 0 {
		t.Errorf("副本被标成跟不上了 %d 次", len(bads))
	}
	fa, err := os.ReadFile(a.s.path(vol))
	if err != nil {
		t.Fatal(err)
	}
	fb, err := os.ReadFile(b.s.path(vol))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fa, fb) {
		n := min(len(fa), len(fb))
		i := 0
		for i < n && fa[i] == fb[i] {
			i++
		}
		t.Fatalf("两个节点上的卷不一样：主副本 %d 字节，副本 %d 字节，从第 %d 字节起不同", len(fa), len(fb), i)
	}
}
