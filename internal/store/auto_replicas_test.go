package store

import (
	"context"
	"testing"
	"time"
)

// 没指定目标副本数（不设 ARKOS_REPLICAS）时：单机存 1 份，不报「副本不足」；加了节点之后变成 2 份，缺的副本补上；
// 在控制台设过的（这里直接调 SetReplicas）就按设的来，不再跟着节点数变。
func TestReplicasFollowTheClusterSizeWhenNotSet(t *testing.T) {
	n1 := startNode(t, "n1", "", 0)
	mkBucket(t, n1.e, "books")
	putObj(t, n1.e, "books", "k", pattern(200<<10), "application/octet-stream")
	var wantTotal int64
	var wantReplicas int
	settled := func(h ClusterHealth) bool {
		// 总数对得上、目标副本数对得上、什么都不缺
		return h.Total == wantTotal && h.Replicas == wantReplicas && h.UnderReplicated == 0 && h.VolumesUnderReplicated == 0
	}

	waitHealth(t, n1.e, "单机有一个分区和一个卷", func(h ClusterHealth) bool { return h.Shards == 1 && h.Volumes == 1 })
	h := health(t, n1.e)
	if h.Total != 1 || h.Replicas != 1 {
		t.Fatalf("单机没指定目标副本数：应该是 1 台节点、目标副本数 1，实际是 %d 台、目标 %d", h.Total, h.Replicas)
	}

	// 加到两台：两台算出来的目标都是 2，第二份副本补上之后仍然什么都不缺。
	n2 := startNode(t, "n2", n1.addr, 0)
	waitCluster(t, n1, 2)
	wantTotal, wantReplicas = 2, 2
	for _, n := range []*testNode{n1, n2} {
		waitHealth(t, n.e, "两台：目标副本数 2、什么都不缺", settled)
	}

	// 控制台设成 1 之后再加节点：目标还是 1。
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := n1.e.SetReplicas(ctx, 1); err != nil {
		t.Fatalf("把目标副本数设成 1: %v", err)
	}
	n3 := startNode(t, "n3", n1.addr, 0)
	waitCluster(t, n1, 3)
	wantTotal, wantReplicas = 3, 1
	for _, n := range []*testNode{n1, n2, n3} {
		waitHealth(t, n.e, "设过之后加到三台：目标副本数还是 1", settled)
	}
}
