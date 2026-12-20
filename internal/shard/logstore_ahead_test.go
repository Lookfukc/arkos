package shard

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

func openTestLogStore(t *testing.T) *logStore {
	t.Helper()
	s, err := openLogStore(filepath.Join(t.TempDir(), "raft.db"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// 带预读的日志库交出去的，要和一条一条查出来的完全一样；读到头之后不能把缓冲里剩下的交出去。
func TestReadAheadServesTheSameEntriesAsSingleLookups(t *testing.T) {
	s := openTestLogStore(t)
	defer s.Close()
	storeLogEntries(t, s, 7, 1, 700, 64)

	v := shardLogStore{s: s, id: 7, ahead: &readAhead{}}
	plain := shardLogStore{s: s, id: 7}
	for i := uint64(1); i <= 700; i++ {
		var got, want raft.Log
		if err := v.GetLog(i, &got); err != nil {
			t.Fatalf("entry %d with read-ahead: %v", i, err)
		}
		if err := plain.GetLog(i, &want); err != nil {
			t.Fatalf("entry %d without read-ahead: %v", i, err)
		}
		if got.Index != want.Index || got.Term != want.Term || got.Type != want.Type ||
			!bytes.Equal(got.Data, want.Data) || !got.AppendedAt.Equal(want.AppendedAt) {
			t.Fatalf("entry %d differs: index %d/%d term %d/%d type %d/%d data %d/%d bytes",
				i, got.Index, want.Index, got.Term, want.Term, got.Type, want.Type, len(got.Data), len(want.Data))
		}
	}
	if err := v.GetLog(701, &raft.Log{}); err != raft.ErrLogNotFound {
		t.Fatalf("entry 701 past the end: %v, want ErrLogNotFound", err)
	}
	// 预读读到哪条为止：后面没有日志了，缓冲里一条都不该多
	if n := len(v.ahead.buf); n != 0 {
		t.Fatalf("%d entries are still buffered past the end of the log", n)
	}
	// 隔着读也拿得对
	var l raft.Log
	if err := v.GetLog(650, &l); err != nil || l.Index != 650 {
		t.Fatalf("entry 650 after a jump: %v index=%d", err, l.Index)
	}
	if err := v.GetLog(2, &l); err != nil || l.Index != 2 || len(l.Data) != 64 {
		t.Fatalf("entry 2 after a jump backwards: %v index=%d", err, l.Index)
	}
}

// 预读出来、还没交出去的日志，中间有过写或删就不能再交出去：冲突时被换掉的那些序号正是这样来的。
func TestReadAheadDropsWhatItReadBeforeAWriteOrADelete(t *testing.T) {
	s := openTestLogStore(t)
	defer s.Close()
	storeLogEntries(t, s, 7, 1, 600, 64)
	v := shardLogStore{s: s, id: 7, ahead: &readAhead{}}

	var l raft.Log
	if err := v.GetLog(1, &l); err != nil {
		t.Fatal(err)
	}
	if len(v.ahead.buf) == 0 {
		t.Fatal("reading entry 1 read nothing ahead")
	}
	replaced := &raft.Log{Index: 100, Term: 2, Type: raft.LogCommand, Data: []byte("replaced")}
	if err := v.StoreLogs([]*raft.Log{replaced}); err != nil {
		t.Fatal(err)
	}
	if err := v.GetLog(100, &l); err != nil || l.Term != 2 || string(l.Data) != "replaced" {
		t.Fatalf("entry 100 after it was replaced: %v term=%d data=%q", err, l.Term, l.Data)
	}

	for _, i := range []uint64{400, 401} {
		if err := v.GetLog(i, &l); err != nil {
			t.Fatal(err)
		}
	}
	if len(v.ahead.buf) == 0 {
		t.Fatal("reading 400 and 401 in a row read nothing ahead")
	}
	if err := v.DeleteRange(500, 600); err != nil {
		t.Fatal(err)
	}
	if err := v.GetLog(500, &l); err != raft.ErrLogNotFound {
		t.Fatalf("entry 500 after it was deleted: %v index=%d, want ErrLogNotFound", err, l.Index)
	}
	if err := v.GetLog(499, &l); err != nil || l.Index != 499 {
		t.Fatalf("entry 499 should still be there: %v index=%d", err, l.Index)
	}
}

// TestTimingReadAhead 量一下「从头到尾读十万条日志」带预读和不带预读各要多久。只在设了 ARKOS_TIMING_TEST 的时候跑。
// 2026-12-20 在开发机上（Windows）：十万条 × 1 KiB，一条一条查 5.27 秒（53 微秒一条），带预读 1.23 秒（12 微秒一条）。
// 容器里「打开一个分区很慢 … logs=N inRaft=…」那条日志是同一件事在真环境里的样子。
func TestTimingReadAhead(t *testing.T) {
	if os.Getenv("ARKOS_TIMING_TEST") == "" {
		t.Skip("set ARKOS_TIMING_TEST=1 to run")
	}
	s := openTestLogStore(t)
	defer s.Close()
	const first, last, size = uint64(1), uint64(100000), 1024
	start := time.Now()
	for f := first; f <= last; f += 500 {
		storeLogEntries(t, s, 7, f, f+499, size)
	}
	t.Logf("inserted %d entries of %d bytes in %v", last-first+1, size, time.Since(start))

	read := func(v shardLogStore) time.Duration {
		start := time.Now()
		var n int
		for i := first; i <= last; i++ {
			var l raft.Log
			if err := v.GetLog(i, &l); err != nil || len(l.Data) != size {
				t.Fatalf("entry %d: %v", i, err)
			}
			n += len(l.Data)
		}
		t.Logf("%d bytes read", n)
		return time.Since(start)
	}
	plain := read(shardLogStore{s: s, id: 7})
	ahead := read(shardLogStore{s: s, id: 7, ahead: &readAhead{}})
	t.Logf("reading %d entries one by one took %v, with read-ahead %v", last-first+1, plain, ahead)
}
