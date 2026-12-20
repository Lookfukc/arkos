package shard

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

// TestTimingDeleteRange 量一下「删掉一大批带 20 KiB 负载的日志」要多久——分区拍完快照之后就要做这件事。
// 只在设了 ARKOS_TIMING_TEST 的时候跑。2026-12-20 在开发机上量的：两万条写进去 5.2 秒（100 个事务），
// 删 19900 条占着库 1.1 秒。这就是 DeleteRange 要拆成小段的原因（见 deleteChunk）。
func TestTimingDeleteRange(t *testing.T) {
	if os.Getenv("ARKOS_TIMING_TEST") == "" {
		t.Skip("set ARKOS_TIMING_TEST=1 to run")
	}
	dir := t.TempDir()
	s, err := openLogStore(filepath.Join(dir, "raft.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const n, size = 20000, 20 << 10
	payload := bytes.Repeat([]byte("x"), size)
	wal := func() int64 {
		fi, _ := os.Stat(filepath.Join(dir, "raft.db-wal"))
		if fi == nil {
			return 0
		}
		return fi.Size()
	}
	start := time.Now()
	for b := 0; b < n; b += 200 {
		logs := make([]*raft.Log, 0, 200)
		for i := 0; i < 200 && b+i < n; i++ {
			logs = append(logs, &raft.Log{Index: uint64(b + i + 1), Term: 1, Type: raft.LogCommand, Data: payload})
		}
		s.enqueue(7, logs)
		if err = s.drain(context.Background(), 7); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("inserted %d entries of %d bytes in %v, wal=%d bytes", n, size, time.Since(start), wal())
	v := shardLogStore{s: s, id: 7}
	start = time.Now()
	if err = v.DeleteRange(1, uint64(n-100)); err != nil {
		t.Fatal(err)
	}
	t.Logf("DeleteRange of %d entries took %v, wal=%d bytes", n-100, time.Since(start), wal())
	start = time.Now()
	logs := []*raft.Log{{Index: uint64(n + 1), Term: 1, Type: raft.LogCommand, Data: payload}}
	s.enqueue(7, logs)
	if err = s.drain(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	t.Logf("the next write took %v", time.Since(start))
}
