package shard

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/hashicorp/raft"
)

func storeLogEntries(t *testing.T, s *logStore, id, first, last uint64, size int) {
	t.Helper()
	logs := make([]*raft.Log, 0, last-first+1)
	for i := first; i <= last; i++ {
		logs = append(logs, &raft.Log{Index: i, Term: 1, Type: raft.LogCommand, Data: bytes.Repeat([]byte("d"), size)})
	}
	s.enqueue(id, logs)
	if err := s.drain(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

func countLogs(t *testing.T, s *logStore, id uint64) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM logs WHERE shard = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestDeleteRangeRemovesExactlyTheRangeAndLeavesOtherShardsAlone(t *testing.T) {
	s, err := openLogStore(filepath.Join(t.TempDir(), "raft.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	storeLogEntries(t, s, 7, 1, 2500, 64)
	storeLogEntries(t, s, 8, 1, 5, 64)

	if err = (shardLogStore{s: s, id: 7}).DeleteRange(1, 2000); err != nil {
		t.Fatal(err)
	}
	if n := countLogs(t, s, 7); n != 500 {
		t.Fatalf("shard 7 kept %d entries, want 500", n)
	}
	if n := countLogs(t, s, 8); n != 5 {
		t.Fatalf("shard 8 has %d entries, want 5", n)
	}
	v := shardLogStore{s: s, id: 7}
	if first, err := v.FirstIndex(); err != nil || first != 2001 {
		t.Fatalf("first entry of shard 7 is %d (%v), want 2001", first, err)
	}
	if last, err := v.LastIndex(); err != nil || last != 2500 {
		t.Fatalf("last entry of shard 7 is %d (%v), want 2500", last, err)
	}
	if err = v.GetLog(1500, &raft.Log{}); err != raft.ErrLogNotFound {
		t.Fatalf("entry 1500 is still there (%v)", err)
	}
	if err = v.GetLog(2001, &raft.Log{}); err != nil {
		t.Fatalf("entry 2001 should have survived: %v", err)
	}
	// 删一段空的也不出错
	if err = v.DeleteRange(1, 2000); err != nil {
		t.Fatalf("deleting an empty range: %v", err)
	}
}

// 删日志不能被一直排着的日志饿死，写日志的一批也不能没有上限。
func TestLogStoreYieldsToDeletesAndCapsEachBatch(t *testing.T) {
	s := &logStore{}
	seg := func(id, n uint64) shardLogs {
		logs := make([]*raft.Log, 0, n)
		for i := uint64(0); i < n; i++ {
			logs = append(logs, &raft.Log{Index: i + 1, Term: 1, Type: raft.LogCommand, Data: bytes.Repeat([]byte("d"), 100)})
		}
		return shardLogs{id: id, logs: logs}
	}
	s.q = []shardLogs{seg(1, 300), seg(2, 300), seg(3, 300)}
	job := deleteJob{id: 1, min: 1, max: 1, done: make(chan error, 1)}
	s.jobs = []deleteJob{job}

	// 刚开始先写日志，一批不超过 maxBatchEntries 条（至少一整段）
	batch, got := s.next()
	if got.done != nil || len(batch) != 2 || len(s.q) != 1 {
		t.Fatalf("first batch took %d segments and left %d (job returned: %v), want 2 taken and 1 left", len(batch), len(s.q), got.done != nil)
	}
	// 还没写够 chunksEvery 批：接着写，队列里有日志就先写日志
	for n := 1; n < chunksEvery; n++ {
		s.q = []shardLogs{seg(1, 10)}
		if batch, got = s.next(); got.done != nil || len(batch) != 1 {
			t.Fatalf("batch %d of %d: the queued delete ran too early (batch=%d segments)", n+1, chunksEvery, len(batch))
		}
	}
	if s.batches != chunksEvery {
		t.Fatalf("batch counter is %d, want %d", s.batches, chunksEvery)
	}
	s.q = []shardLogs{seg(1, 10)} // 队列里一直有日志
	batch, got = s.next()
	if got.done == nil || len(batch) != 0 || len(s.jobs) != 0 {
		t.Fatalf("after %d batches the queued delete should run first (batch=%d jobs left=%d)", chunksEvery, len(batch), len(s.jobs))
	}
	if s.batches != 0 {
		t.Fatalf("batch counter is %d after yielding, want 0", s.batches)
	}
	if batch, got = s.next(); got.done != nil || len(batch) != 1 {
		t.Fatalf("after the delete the queued logs should be written (batch=%d job=%v)", len(batch), got.done != nil)
	}
	if batch, got = s.next(); got.done != nil || len(batch) != 0 {
		t.Fatalf("nothing left: batch=%d job=%v", len(batch), got.done != nil)
	}
}

func TestLogStoreBatchIsCappedByBytesToo(t *testing.T) {
	s := &logStore{}
	s.q = []shardLogs{
		{id: 1, logs: []*raft.Log{{Index: 1, Data: bytes.Repeat([]byte("d"), maxBatchBytes+1)}}},
		{id: 1, logs: []*raft.Log{{Index: 2, Data: []byte("x")}}},
	}
	batch, _ := s.next()
	if len(batch) != 1 || len(s.q) != 1 {
		t.Fatalf("an entry over maxBatchBytes should fill the batch on its own: took %d segments", len(batch))
	}
}

// 分区拍完快照要删掉成千上万条日志。删的中间不能把整个库占住：排队的日志要先写进去。
func TestDeletingLogsInChunksLetsQueuedLogsGoFirst(t *testing.T) {
	old := deleteChunk
	deleteChunk = 100
	defer func() { deleteChunk = old }()

	s, err := openLogStore(filepath.Join(t.TempDir(), "raft.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	storeLogEntries(t, s, 7, 1, 2500, 64)
	storeLogEntries(t, s, 8, 1, 5, 64)

	// 每删完一段就给 8 号分区排一条新日志；下一段删之前，上一条必须已经写进去了。
	calls := 0
	s.afterChunk = func() {
		if calls > 0 {
			var n int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM logs WHERE shard = 8 AND idx = ?`, uint64(5+calls)).Scan(&n); err != nil || n != 1 {
				t.Errorf("before chunk %d: the entry queued after chunk %d was not stored yet (count=%d, err=%v)", calls+1, calls, n, err)
				return
			}
		}
		calls++
		s.enqueue(8, []*raft.Log{{Index: uint64(5 + calls), Term: 1, Type: raft.LogCommand, Data: []byte("late")}})
	}

	if err = (shardLogStore{s: s, id: 7}).DeleteRange(1, 2000); err != nil {
		t.Fatal(err)
	}
	s.afterChunk = nil
	if calls != 20 {
		t.Fatalf("deleted in %d chunks, want 20", calls)
	}
	if err = s.drain(context.Background(), 8); err != nil {
		t.Fatal(err)
	}
	if n := countLogs(t, s, 7); n != 500 {
		t.Fatalf("shard 7 kept %d entries, want 500", n)
	}
	if last, err := (shardLogStore{s: s, id: 8}).LastIndex(); err != nil || last != 25 {
		t.Fatalf("last entry of shard 8 is %d (%v), want 25", last, err)
	}
}
