package store

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

func logAt(index uint64) *raft.Log {
	return &raft.Log{Index: index, Term: 1, Type: raft.LogCommand, Data: []byte{byte(index)}}
}

// 日志库只有一个连接。把它借出来拿着，后台就写不进去，可以用来造「盘很慢」。
func holdDisk(t *testing.T, rs *raftStore) (release func()) {
	t.Helper()
	conn, err := rs.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("借出连接: %v", err)
	}
	return func() { _ = conn.Close() }
}

// resultWithin 等一个协程返回，最多等 d。返回它有没有返回、返回的是什么（没返回时值为空）。
func resultWithin(d time.Duration, ch <-chan error) (bool, error) {
	select {
	case err := <-ch:
		return true, err
	case <-time.After(d):
		return false, nil
	}
}

// 从节点等落盘：StoreLogs 返回时日志一定已经在盘上。
func TestRaftStoreFollowerWaitsForDisk(t *testing.T) {
	rs, err := openRaftStore(filepath.Join(t.TempDir(), "raft.db"))
	if err != nil {
		t.Fatalf("openRaftStore: %v", err)
	}
	defer rs.Close()

	release := holdDisk(t, rs)
	done := make(chan error, 1)
	go func() { done <- rs.StoreLogs([]*raft.Log{logAt(1), logAt(2)}) }()
	if back, _ := resultWithin(300*time.Millisecond, done); back {
		release()
		t.Fatal("盘还没写完 StoreLogs 就返回了：从节点回「收到」时日志必须已经落盘")
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("StoreLogs: %v", err)
	}
	if err := rs.waitDurable(2); err != nil {
		t.Fatalf("写完了 waitDurable 还在报错: %v", err)
	}
	var l raft.Log
	if err := rs.GetLog(1, &l); err != nil || l.Index != 1 {
		t.Fatalf("写完的日志读不到: %v %+v", err, l)
	}
}

// 主节点不等落盘：StoreLogs 排进队列就返回，应用日志之前再等（waitDurable）。
func TestRaftStoreLeaderQueuesLogs(t *testing.T) {
	rs, err := openRaftStore(filepath.Join(t.TempDir(), "raft.db"))
	if err != nil {
		t.Fatalf("openRaftStore: %v", err)
	}
	defer rs.Close()
	var leader atomic.Bool
	rs.isLeader = leader.Load

	// 还不是主节点：照旧等。
	if err := rs.StoreLogs([]*raft.Log{logAt(1)}); err != nil {
		t.Fatalf("从节点 StoreLogs: %v", err)
	}

	leader.Store(true)
	release := holdDisk(t, rs)
	done := make(chan error, 1)
	go func() { done <- rs.StoreLogs([]*raft.Log{logAt(2), logAt(3)}) }()
	back, err := resultWithin(2*time.Second, done)
	if !back {
		release()
		t.Fatal("主节点的 StoreLogs 在等落盘：它是在 Raft 的主循环里调的，等落盘会卡住整个循环")
	}
	if err != nil {
		t.Fatalf("主节点 StoreLogs: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- rs.waitDurable(3) }()
	if back, _ := resultWithin(300*time.Millisecond, waited); back {
		release()
		t.Fatal("日志还没落盘 waitDurable 就放行了")
	}
	// 读日志也要等写完，不然会把排队里的那几条漏掉。
	reading := make(chan error, 1)
	go func() {
		var l raft.Log
		reading <- rs.GetLog(3, &l)
	}()
	if back, _ := resultWithin(300*time.Millisecond, reading); back {
		release()
		t.Fatal("日志还没写进去 GetLog 就返回了")
	}
	release()
	if err := <-waited; err != nil {
		t.Fatalf("落盘之后 waitDurable 还在报错: %v", err)
	}
	if err := <-reading; err != nil {
		t.Fatalf("落盘之后 GetLog: %v", err)
	}
	if last, err := rs.LastIndex(); err != nil || last != 3 {
		t.Fatalf("LastIndex = %d, %v，应为 3", last, err)
	}

	// 换回从节点之后重新等落盘。
	leader.Store(false)
	release = holdDisk(t, rs)
	done = make(chan error, 1)
	go func() { done <- rs.StoreLogs([]*raft.Log{logAt(4)}) }()
	if back, _ := resultWithin(300*time.Millisecond, done); back {
		release()
		t.Fatal("不再是主节点之后 StoreLogs 还不等落盘")
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("StoreLogs: %v", err)
	}
}

// 落盘出错：停掉节点，等落盘的地方拿到错误，不能当成写成功了。
func TestRaftStoreFailsLoudly(t *testing.T) {
	rs, err := openRaftStore(filepath.Join(t.TempDir(), "raft.db"))
	if err != nil {
		t.Fatalf("openRaftStore: %v", err)
	}
	defer rs.Close()
	var leader atomic.Bool
	leader.Store(true)
	rs.isLeader = leader.Load
	var halted atomic.Bool
	rs.onFail = func(error) { halted.Store(true) }

	// 把库关掉，之后谁都写不进去。
	if err := rs.db.Close(); err != nil {
		t.Fatalf("关库: %v", err)
	}
	// 主节点这边排进队列就返回，错误在等落盘的时候才拿到。
	if err := rs.StoreLogs([]*raft.Log{logAt(1)}); err != nil {
		t.Fatalf("主节点 StoreLogs 就该只排队: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- rs.waitDurable(1) }()
	back, werr := resultWithin(5*time.Second, waited)
	if !back {
		t.Fatal("写不进去，waitDurable 却一直不放行也不报错")
	}
	if werr == nil {
		t.Fatal("日志没写进去，waitDurable 却放行了")
	}
	if !halted.Load() {
		t.Fatal("落盘出错没有停节点")
	}
	leader.Store(false)
	if err := rs.StoreLogs([]*raft.Log{logAt(2)}); err == nil {
		t.Fatal("落盘已经出错，后面的 StoreLogs 还报成功")
	}
}

// 关库的时候，排队里的日志要写完，不能丢。
func TestRaftStoreCloseFlushesQueue(t *testing.T) {
	dir := t.TempDir()
	rs, err := openRaftStore(filepath.Join(dir, "raft.db"))
	if err != nil {
		t.Fatalf("openRaftStore: %v", err)
	}
	var leader atomic.Bool
	leader.Store(true)
	rs.isLeader = leader.Load
	for i := uint64(1); i <= 50; i++ {
		if err := rs.StoreLogs([]*raft.Log{logAt(i)}); err != nil {
			t.Fatalf("StoreLogs: %v", err)
		}
	}
	if err := rs.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 关了的库再开一次看内容。
	rs2, err := openRaftStore(filepath.Join(dir, "raft.db"))
	if err != nil {
		t.Fatalf("重新打开: %v", err)
	}
	defer rs2.Close()
	if last, err := rs2.LastIndex(); err != nil || last != 50 {
		t.Fatalf("关库时把排队里的日志丢了：LastIndex = %d, %v", last, err)
	}
	if rs2.durable != 50 {
		t.Fatalf("重新打开之后「落到哪了」= %d，应为 50", rs2.durable)
	}
}
