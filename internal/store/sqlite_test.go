package store

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 检查点不许放在提交里做：放在提交里就是某一笔写入替所有人等回填和刷盘，各节点还会同时撞上同一个门槛。
// 这条测试盯两件事：自动检查点是关着的；后台检查点确实在把 WAL 回填进主库文件。
func TestCheckpointsRunInBackground(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	m, err := openMeta(path, false)
	if err != nil {
		t.Fatalf("openMeta: %v", err)
	}
	defer m.Close()
	var auto int
	if err := m.db.QueryRow("PRAGMA wal_autocheckpoint").Scan(&auto); err != nil || auto != 0 {
		t.Fatalf("自动检查点应该关掉，实际 %d（%v）", auto, err)
	}

	before := fileSize64(t, path)
	// 键各不相同：每次都是往表里添新行，主库文件才会长出新页，看文件大小就知道回填了没有。
	seq := 0
	write := func(n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			seq++
			err := m.write(context.Background(), func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`, fmt.Sprintf("k%08d", seq), "一段不算太短的值，多写几条好让主库文件长出新的页")
				return err
			})
			if err != nil {
				t.Fatalf("写第 %d 条: %v", seq, err)
			}
		}
	}
	write(400)
	// 自动检查点关着：这 400 条都还在 WAL 里，主库文件一格没长。
	if size := fileSize64(t, path); size > before {
		t.Fatalf("还没开始后台检查点，主库文件就从 %d 长到了 %d", before, size)
	}

	old := walCheckpointEvery
	walCheckpointEvery = 20 * time.Millisecond
	t.Cleanup(func() { walCheckpointEvery = old })
	m.startCheckpoints(slog.New(slog.NewTextHandler(io.Discard, nil)))

	// 不停地写，等后台把前面的回填掉。只写不动的话一次读事务都没有，看不出「有读事务挡着也能回填」。
	deadline := time.Now().Add(5 * time.Second)
	for fileSize64(t, path) <= before {
		if time.Now().After(deadline) {
			t.Fatalf("等了 5 秒，主库文件还是 %d，后台检查点没有回填", before)
		}
		write(5)
		time.Sleep(5 * time.Millisecond)
	}

	// 光回填还不够：一直有人在读的时候 WAL 不会自己变短，要靠后台让它从头开始用，不然文件没有上限。
	// 门槛调低，旁边放一个不停地读的协程，一边写一边看 WAL 有多长。
	oldFrames := walRestartFrames
	walRestartFrames = 60
	t.Cleanup(func() { walRestartFrames = oldFrames })
	stopRead := make(chan struct{})
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		var n int
		for {
			select {
			case <-stopRead:
				return
			default:
			}
			if err := m.db.QueryRow(`SELECT count(*) FROM settings`).Scan(&n); err != nil {
				return
			}
		}
	}()
	restarted := false
	var last, longest int
	for i := 0; i < 800; i++ {
		write(2)
		var busy, frames, done int
		if err := m.db.QueryRow(`PRAGMA wal_checkpoint(PASSIVE)`).Scan(&busy, &frames, &done); err != nil {
			t.Fatalf("看 WAL 有多长: %v", err)
		}
		if frames < last {
			restarted = true // 帧数回落，就是从头开始用了
		}
		last = frames
		if restarted && frames > longest {
			longest = frames
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(stopRead)
	<-readDone
	if !restarted {
		t.Fatalf("写了 %d 条，门槛 %d 帧，WAL 一次都没有从头开始用（最长看到 %d 帧）", seq, walRestartFrames, last)
	}
	if longest > 10*walRestartFrames {
		t.Fatalf("从头开始用之后 WAL 还长到 %d 帧（门槛 %d）", longest, walRestartFrames)
	}
	// 关掉以后连接照样能用，再关一次也不出事。
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := m.Close(); err == nil {
		t.Log("第二次 Close 没有报错（可以接受）")
	}
}

func fileSize64(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return st.Size()
}

// 状态机的连接不许依赖机器上的临时目录。
// 应用合并日志时事务里带着保存点，SQLite 会给里面的语句开语句日志，攒过 64 KiB 就要落成临时文件；
// 运行镜像是 FROM scratch，没有 /tmp，落不了就是 disk I/O error (6410)，整条日志被回滚。
// 所以可写连接上临时对象一律放内存；这条测试就是防止以后有人把这个设置拿掉。
func TestStateMachineKeepsTempObjectsInMemory(t *testing.T) {
	m, err := openMeta(filepath.Join(t.TempDir(), "meta.db"), false)
	if err != nil {
		t.Fatalf("openMeta: %v", err)
	}
	defer m.Close()
	var tempStore int
	if err := m.db.QueryRow("PRAGMA temp_store").Scan(&tempStore); err != nil {
		t.Fatalf("读 temp_store: %v", err)
	}
	if tempStore != 2 { // 0 = 默认，1 = 文件，2 = 内存
		t.Fatalf("可写连接的 temp_store 是 %d，应为 2（内存）：合并日志一大会去找临时目录，运行镜像里没有", tempStore)
	}

	rs, err := openRaftStore(filepath.Join(t.TempDir(), "raft.db"))
	if err != nil {
		t.Fatalf("openRaftStore: %v", err)
	}
	defer rs.Close()
	if err := rs.db.QueryRow("PRAGMA temp_store").Scan(&tempStore); err != nil {
		t.Fatalf("读 raft 库的 temp_store: %v", err)
	}
	if tempStore != 2 {
		t.Fatalf("raft 库的 temp_store 是 %d，应为 2（内存）", tempStore)
	}
}
