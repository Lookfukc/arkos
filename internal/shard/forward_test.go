package shard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
)

// 一条命令被节点转手的次数有上限。以前「转来的」只分是与不是：本机自己发起的命令发往加入地址时
// 不带标记，对方再往下转时又当成新命令——主节点还没选出来的那一小会儿，两台会把它互相推来推去，
// 每一手都是一条新的 TCP 连接，十秒钟能拨出上万条。
func TestACommandIsPassedOnOnlyToTheLeaderAndOnlyTwice(t *testing.T) {
	r := newRoster()
	a1, a2 := freeAddr(t), freeAddr(t)
	peers := []InitialPeer{{ID: "n1", Addr: a1}, {ID: "n2", Addr: a2}}
	n1 := newNode(t, r, "n1", a1, t.TempDir(), peers, true)
	n2 := newNode(t, r, "n2", a2, t.TempDir(), peers, true)
	defer n1.close()
	defer n2.close()

	// 数一数两台节点自己的 HTTP 客户端一共拨了多少条 TCP。
	var dials atomic.Int64
	for _, n := range []*node{n1, n2} {
		tr := n.m.client.Transport.(*http.Transport)
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			return new(net.Dialer).DialContext(ctx, network, addr)
		}
	}

	// 建群之后马上写：新分区的选举要一点时间，这几条命令多半在还没有主节点的时候到。
	// 等主节点的时候每条命令最多十次一秒地问一遍，问的又总是同一台，连接该留着复用。
	openShard(t, letters, n1, n2)
	base := dials.Load()
	for i := 0; i < 5; i++ {
		put(t, n2.m, letters.ID, "peach", "yes")
		put(t, n1.m, letters.ID, "peach", "yes")
	}
	if n := dials.Load() - base; n > 100 {
		t.Fatalf("主节点还没选出来的时候，十次写一共拨了 %d 条 TCP：命令在节点之间被互相转来转去，或者连接没留着复用", n)
	}
	if v, ok := readValue(t, n2.m, letters.ID, "peach"); !ok || v != "yes" {
		t.Fatalf("写进去的是 yes，从 n2 读出来是 %q（有=%v）", v, ok)
	}

	// 转手到了顶的命令：只回「现在不行」，不再往外发。
	waitUntil(t, "选出主节点", func() bool {
		return n1.m.Group(letters.ID).isLeader() || n2.m.Group(letters.ID).isLeader()
	})
	follower := n1
	if n1.m.Group(letters.ID).isLeader() {
		follower = n2
	}
	cmd := model.Command{Op: opPut, Head: []byte("plum"), Data: []byte("yes")}
	cmd.At = time.Now()
	raw := cmd.Encode()

	base = dials.Load()
	if _, err := follower.m.Group(letters.ID).forward(context.Background(), raw, maxHops); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("转手到了顶的命令应当回「现在不行」，得到 %v", err)
	}
	if n := dials.Load() - base; n != 0 {
		t.Fatalf("到了顶的命令不该再往外发，却拨了 %d 条 TCP", n)
	}

	// 从 HTTP 口进来、带着满转手次数的命令也一样：回 503，除了这次请求本身不再拨别的连接。
	base = dials.Load()
	path := fmt.Sprintf("/v1/shard/%d/apply", letters.ID)
	var res model.Outcome
	st, err := follower.m.post(context.Background(), follower.addr, path, raw, maxHops, &res)
	if err == nil || st != http.StatusServiceUnavailable {
		t.Fatalf("带满转手次数的命令应当回 503，得到状态 %d、%v", st, err)
	}
	if n := dials.Load() - base; n > 1 {
		t.Fatalf("除了这次请求本身不该再拨连接，却拨了 %d 条", n)
	}
}
