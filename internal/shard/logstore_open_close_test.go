package shard

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

// 节点刚收到一条日志、还没来得及应用就重启了：重新起来之后 Raft 会把「日志里已经有、状态机还没做」的那几条
// 重新交给状态机，状态机要等它们落盘（见 groupFSM.Apply）。它们本来就在盘上，所以重新打开日志库之后这一等
// 要马上过去——不然这个分区里没有新日志要写，就一直等不到。
func TestLogStoreReopenKnowsWhatIsOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "raft.db")
	s, err := openLogStore(path)
	if err != nil {
		t.Fatal(err)
	}
	var logs []*raft.Log
	for i := 1; i <= 5; i++ {
		logs = append(logs, &raft.Log{Index: uint64(i), Term: 1, Type: raft.LogCommand, Data: []byte("x")})
	}
	s.enqueue(1, logs)
	if err := s.drain(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = openLogStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.waitDurable(ctx, 1, 5); err != nil {
		t.Fatalf("重新打开之后等盘上已有的第 5 条日志: %v", err)
	}
	short, cancelShort := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelShort()
	if err := s.waitDurable(short, 2, 1); err == nil {
		t.Fatal("2 号分区在盘上一条日志都没有，不该当成已经落盘")
	}
}

// 停机的时候别的节点发来的心跳还在路上，进来要改任期。Raft 把稳定存储报的错当成致命错误（直接崩），
// 所以关库开始之后这一下不写、也不报错：反正任期记不记下都不相干了。
func TestStableWriteIsQuietOnceClosing(t *testing.T) {
	s, err := openLogStore(filepath.Join(t.TempDir(), "raft.db"))
	if err != nil {
		t.Fatal(err)
	}
	v := shardLogStore{s: s, id: 1}
	if err := v.SetUint64([]byte("Term"), 1); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := v.SetUint64([]byte("Term"), 2); err != nil {
		t.Fatalf("关库之后写任期不该报错: %v", err)
	}
}
