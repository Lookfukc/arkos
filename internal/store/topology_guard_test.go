package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
)

// waitNode 等到名册里节点 id 满足 cond，把它返回。
func waitNode(t *testing.T, e *Engine, id string, cond func(model.Node) bool) model.Node {
	t.Helper()
	var got model.Node
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		n, err := e.Meta.GetNode(ctx, id)
		cancel()
		if err == nil {
			got = n
			if cond(n) {
				return n
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("节点 %s 半分钟内没有变成要的样子，现在是 %+v", id, got)
	return got
}

// 三台的集群：取消一个节点的投票权、移出一个节点，之后只剩两台有投票权的节点，默认都不做
// （回 ErrTwoVotersLeft，集群照旧），带着确认才做。两台的集群再少一台不经过「只剩两台」，所以不拦。
func TestLeavingTwoVotersNeedsConfirmation(t *testing.T) {
	n1 := startNode(t, "n1", "", 2)
	n2 := startNode(t, "n2", n1.addr, 2)
	n3 := startNode(t, "n3", n1.addr, 2)
	waitCluster(t, n1, 3)
	ctx := t.Context()
	e := n1.e
	a, b := n2.id, n3.id
	// 头三个节点都有投票权：新入群的那两台是根分区的主节点在巡检里一台一台提上去的，名册里跟着记上，
	// 两台都提完要等两轮巡检。
	deadline := time.Now().Add(90 * time.Second)
	for {
		ok := true
		for _, id := range []string{a, b} {
			n, err := e.Meta.GetNode(ctx, id)
			if err != nil {
				t.Fatalf("读节点 %s：%v", id, err)
			}
			ok = ok && n.Voter
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("一分半之内 %s 和 %s 没有都记上有投票权；根分区里有投票权的是 %v", a, b, e.rootVoters())
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(e.rootVoters()) != 3 {
		t.Fatalf("三台的集群里根分区应该有三个有投票权的节点，现在是 %v", e.rootVoters())
	}
	voter := func(id string) bool {
		n, err := e.Meta.GetNode(ctx, id)
		if err != nil {
			t.Fatalf("读节点 %s：%v", id, err)
		}
		return n.Voter
	}

	if err := e.SetNodeVoter(ctx, b, false); !errors.Is(err, ErrTwoVotersLeft) {
		t.Fatalf("取消投票权之后只剩两台，应该回 ErrTwoVotersLeft，实际是 %v", err)
	}
	if !voter(b) {
		t.Fatal("被拦下之后投票权不该变")
	}
	if err := e.SetNodeVoterAnyway(ctx, b, false); err != nil {
		t.Fatalf("带着确认取消投票权：%v", err)
	}
	waitNode(t, e, b, func(n model.Node) bool { return !n.Voter })

	// 把投票权给回去：现在是两台，多一台不拦。
	if err := e.SetNodeVoter(ctx, b, true); err != nil {
		t.Fatalf("把投票权给回去：%v", err)
	}
	waitNode(t, e, b, func(n model.Node) bool { return n.Voter })

	if err := e.RemoveNode(ctx, b); !errors.Is(err, ErrTwoVotersLeft) {
		t.Fatalf("移出之后只剩两台，应该回 ErrTwoVotersLeft，实际是 %v", err)
	}
	if n, _ := e.Meta.GetNode(ctx, b); n.Status != model.NodeOnline {
		t.Fatalf("被拦下之后节点照旧在线，实际是 %q", n.Status)
	}
	if err := e.RemoveNodeAnyway(ctx, b); err != nil {
		t.Fatalf("带着确认移出：%v", err)
	}
	waitNode(t, e, b, func(n model.Node) bool { return n.Status != model.NodeOnline })

	// 只剩两台了：从两台再少一台，不经过「只剩两台」，不拦。
	if err := e.RemoveNode(ctx, a); err != nil {
		t.Fatalf("两台的集群移出一台不该拦：%v", err)
	}
	waitNode(t, e, a, func(n model.Node) bool { return n.Status != model.NodeOnline })
}
