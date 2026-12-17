package shard

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"time"
)

// Raft 日志库的检查点放在提交之外，由一条专用连接在后台做：放在提交里做，就是某一批日志的落盘替所有人等。
const walCheckpointEvery = time.Second

// walRestartFrames 是预写日志长到多少帧（一帧 4 KiB）时让它重头开始用，约 16 MiB。
// 日志库里除了追加，还有频繁的「删掉旧日志」，不做这一步预写日志会一直变长。
var walRestartFrames = 4000

// openCheckpointConn 打开一条只做检查点的连接。和写日志的连接互不等待：检查点正在回填的时候，新日志照样能追加。
func openCheckpointConn(path string) (*sql.DB, error) {
	dsn := filepath.ToSlash(path) + "?_pragma=busy_timeout(200)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=wal_autocheckpoint(0)&_pragma=temp_store(MEMORY)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	return db, nil
}

type checkpointer struct {
	db    *sql.DB
	every time.Duration
	log   *slog.Logger
	stop  chan struct{}
	done  chan struct{}
}

func startCheckpointer(db *sql.DB, every time.Duration, log *slog.Logger) *checkpointer {
	if every <= 0 {
		every = walCheckpointEvery
	}
	c := &checkpointer{db: db, every: every, log: log, stop: make(chan struct{}), done: make(chan struct{})}
	go c.run()
	return c
}

func (c *checkpointer) run() {
	defer close(c.done)
	t := time.NewTicker(c.every)
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
			c.once()
		}
	}
}

// once 做一轮：先尽量把预写日志回填进库文件（有读事务挡着就回填到哪算哪）；
// 回填完了、日志还是长，就让它重头开始用——这一步要等读事务让开，可能慢，所以单独记。
func (c *checkpointer) once() {
	busy, frames, _, err := c.checkpoint("PASSIVE")
	if err != nil {
		c.log.Warn("WAL 检查点失败", "err", err)
		return
	}
	if busy != 0 || frames < walRestartFrames {
		return
	}
	t0 := time.Now()
	if _, _, _, err := c.checkpoint("RESTART"); err != nil {
		c.log.Warn("WAL 重头开始用失败", "err", err)
		return
	}
	if d := time.Since(t0); d > slowOp {
		c.log.Warn("WAL 重头开始用很慢", "ms", d.Milliseconds(), "帧", frames)
	}
}

// checkpoint 返回「忙」标记、这次回填的帧数、回填之后检查点所在的帧数；出错时都是 -1。
func (c *checkpointer) checkpoint(kind string) (busy, frames, total int, err error) {
	err = c.db.QueryRowContext(context.Background(), "PRAGMA wal_checkpoint("+kind+")").Scan(&busy, &frames, &total)
	if err != nil {
		return -1, -1, -1, err
	}
	return busy, frames, total, nil
}

func (c *checkpointer) Close() {
	select {
	case <-c.stop:
	default:
		close(c.stop)
	}
	<-c.done
}
