package store

import (
	"bytes"
	"encoding/json"
	"slices"
	"sync"
	"testing"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/objmeta"
)

// 所有对象分区共用一个状态机对象，各在自己的应用线程上跑。分裂之后右半的范围取自命令本身：
// 两个分区同时切开也各拿各的，状态机里不留任何随命令变的状态。
func TestSplitCallbackTakesTheRangeFromTheCommand(t *testing.T) {
	a := objmeta.NewApplier(nil)
	heads := []objmeta.SplitHead{
		{NewID: 7, At: []byte("m"), End: []byte("z")},
		{NewID: 2, At: []byte("b"), End: []byte("m")},
		{NewID: 3, At: []byte("m")}, // 到头的那个分区：上界是空的
	}
	var mu sync.Mutex
	var got []objmeta.SplitHead
	a.Split = func(newID uint64, at, end []byte) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, objmeta.SplitHead{NewID: newID, At: bytes.Clone(at), End: bytes.Clone(end)})
	}

	var wg sync.WaitGroup
	for _, h := range heads {
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.AfterCommit(1, 0, model.Command{Op: objmeta.OpSplit, Head: raw})
		}()
	}
	wg.Wait()
	// 不是分裂的命令不触发。
	a.AfterCommit(1, 0, model.Command{Op: objmeta.OpCreateBucket, Head: []byte("{}")})
	// 认不出的命令头也不触发。
	a.AfterCommit(1, 0, model.Command{Op: objmeta.OpSplit, Head: []byte("not json")})

	byID := func(x, y objmeta.SplitHead) int { return int(x.NewID) - int(y.NewID) }
	slices.SortFunc(got, byID)
	want := slices.Clone(heads)
	slices.SortFunc(want, byID)
	if len(got) != len(want) {
		t.Fatalf("回调要调 %d 次，实际 %d 次：%v", len(want), len(got), got)
	}
	for i := range want {
		if got[i].NewID != want[i].NewID || !bytes.Equal(got[i].At, want[i].At) || !bytes.Equal(got[i].End, want[i].End) {
			t.Fatalf("第 %d 次：新的分区 %d、范围 [%s, %s)，应该是 %d、[%s, %s)", i,
				got[i].NewID, got[i].At, got[i].End, want[i].NewID, want[i].At, want[i].End)
		}
	}
}
