package store

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
)

// 节点之间内部端口的连接是 TLS，证书由集群口令算出来。口令和集群不一样的节点进不了群：
// 连不上任何一台，日志里说明是口令不一致，名册里也不会有它。
func TestANodeWithADifferentSecretCannotJoin(t *testing.T) {
	n1 := startNode(t, "n1", "", 1)
	waitReady(t, n1)

	// 日志是节点的各个协程往里写的，读的时候要和它们错开。
	var logs lockedBuffer
	stranger, err := Open(t.TempDir(), Options{
		NodeID: "n9", Listen: freeAddr(t), Advertise: "127.0.0.1:1", Secret: "not-the-cluster-secret",
		Join: n1.addr, Replicas: 1, Version: "test",
	}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()

	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(logs.String(), "ARKOS_CLUSTER_SECRET") {
		if time.Now().After(deadline) {
			t.Fatalf("入群 30 秒之后日志里还没有说明口令不一致，日志是：\n%s", logs.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
	known, err := localRoot(n1.e, func(r *shard.Reader) (bool, error) {
		_, ok, err := root.GetNode(r, "n9")
		return ok, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if known {
		t.Fatal("口令不一样的节点不该被登记进名册")
	}
}

// lockedBuffer 是带锁的日志缓冲：节点在自己的协程里写，测试在另一个协程里读。
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
