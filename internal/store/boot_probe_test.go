package store

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/root"
)

func volumeRows(t *testing.T, e *Engine) map[string]model.Volume {
	t.Helper()
	vols, err := localRoot(e, root.ListVolumes)
	if err != nil {
		t.Fatalf("读卷表: %v", err)
	}
	out := make(map[string]model.Volume, len(vols))
	for _, v := range vols {
		out[v.ID] = v
	}
	return out
}

// 起来的时候探别的节点：连得上内部口的算在，连不上的算不在，稍后才启动的也算在。
func TestProbeTellsTheReachableNodesFromTheRest(t *testing.T) {
	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	// 稍后启动的节点：先连不上，过一会儿才连得上。
	late := freeAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() {
		time.Sleep(probeRetry + 500*time.Millisecond)
		for {
			l, err := net.Listen("tcp", late)
			if err == nil {
				defer l.Close()
				<-ctx.Done()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	started := time.Now()
	reach := probeAddrs(ctx, map[string]string{"up": up.Addr().String(), "down": "127.0.0.1:1", "late": late})
	took := time.Since(started)
	if !reach["up"] || reach["down"] || !reach["late"] {
		t.Fatalf("探出来的结果不对: %v", reach)
	}
	// 有一台一直探不到时，探到给定的时间为止才交出结果。
	if ctx.Err() == nil || took < 3*time.Second {
		t.Errorf("探了 %s 就交了结果，应当探到给定的时间", took)
	}
}

// 名册里的心跳是旧的时候：本机刚起来、探得到的节点算在线，探不到的不算；起来满了 offlineAfter 之后只看心跳。
func TestStaleHeartbeatIsNotOfflineRightAfterStart(t *testing.T) {
	e := &Engine{started: time.Now()}
	stale := model.Node{ID: "n2", Status: model.NodeOnline, LastSeen: time.Now().Add(-time.Hour)}
	fresh := model.Node{ID: "n3", Status: model.NodeOnline, LastSeen: time.Now()}
	gone := model.Node{ID: "n4", Status: model.NodeOffline, LastSeen: time.Now()}

	// 还没探过：心跳是旧的算不在，根分区的主节点这时候先不判离线。
	if e.alive(stale) || e.peersKnown() {
		t.Fatal("还没探过的时候不该有把握")
	}
	if !e.alive(fresh) {
		t.Fatal("刚发过心跳的节点要算在")
	}
	if e.alive(gone) {
		t.Fatal("已经是离线状态的节点不算在")
	}

	// 探过了：探得到的算在，探不到的不算。
	e.lmu.Lock()
	e.reach, e.probed = map[string]bool{"n2": true}, true
	e.lmu.Unlock()
	if !e.peersKnown() {
		t.Fatal("探过之后该有把握了")
	}
	if !e.alive(stale) {
		t.Fatal("探得到的节点要算在")
	}
	if e.alive(model.Node{ID: "n9", Status: model.NodeOnline, LastSeen: stale.LastSeen}) {
		t.Fatal("探不到的节点要算不在")
	}

	// 起来满了 offlineAfter：探过的结果不再算数，只看心跳。
	e.started = time.Now().Add(-offlineAfter - time.Second)
	if e.alive(stale) {
		t.Fatal("起来满了 offlineAfter 之后心跳还是旧的，就算离线")
	}
	if !e.alive(fresh) {
		t.Fatal("心跳是新的就一直算在")
	}
}

// 三个节点一起重启之后，谁都不会被当成离线：名册里一直是「在线」，正在写的卷不会被封口。
func TestNodesThatStartTogetherAreNotTakenForOffline(t *testing.T) {
	n1 := startNode(t, "n1", "", 2)
	n2 := startNode(t, "n2", n1.addr, 2)
	n3 := startNode(t, "n3", n1.addr, 2)
	nodes := []*testNode{n1, n2, n3}
	waitCluster(t, n1, 3)
	waitReady(t, n1)
	objectShardReady(t, n1.e)
	mkBucket(t, n1.e, "books")
	// 每个节点都写过，手上都有一个正在写的卷。
	for _, n := range nodes {
		putObj(t, n.e, "books", n.id+".bin", pattern(1<<20), "application/octet-stream")
	}
	before := volumeRows(t, n1.e)
	opened := 0
	for _, v := range before {
		if v.State == model.VolOpen {
			opened++
		}
	}
	if opened == 0 {
		t.Fatal("写完之后该有正在写的卷")
	}

	// 名册里的心跳时间是停机之前留下的，要旧到超过 offlineAfter。
	for _, n := range nodes {
		n.close()
	}
	time.Sleep(offlineAfter + 2*time.Second)
	for _, n := range nodes {
		n.restart(t, 2)
	}
	waitCluster(t, n1, 3)

	// 接下来 offlineAfter 之内盯着名册：三个节点都得一直是「在线」。
	deadline := time.Now().Add(offlineAfter)
	for time.Now().Before(deadline) {
		for _, n := range nodes {
			for _, id := range []string{"n1", "n2", "n3"} {
				if row := rosterRow(t, n.e, id); row.Status == model.NodeOffline {
					t.Fatalf("%s 把刚一起启动的 %s 当成了离线", n.id, id)
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	after := volumeRows(t, n1.e)
	for id, v := range before {
		if v.State != model.VolOpen {
			continue
		}
		if got := after[id]; got.State != model.VolOpen {
			t.Fatalf("卷 %s 重启前正在写，重启后变成了 %s", id, got.State)
		}
	}
	for _, n := range nodes {
		readObj(t, n3.e, "books", n.id+".bin")
	}
}
