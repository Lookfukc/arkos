package store

import (
	"context"
	"testing"
	"time"
)

// 太旧的流量记录会被删掉：按小时的合计和明细一起删，新一些的原样留着。
func TestOldTrafficIsPruned(t *testing.T) {
	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	now := time.Now().UTC().Truncate(time.Hour)
	old := now.AddDate(0, 0, -450)
	fresh := now.AddDate(0, 0, -10)
	for _, at := range []time.Time{old, old.Add(time.Hour), fresh} {
		if err := n.e.Meta.RecordTraffic(ctx, at, "books", "GetObject", 100, 200); err != nil {
			t.Fatalf("记流量: %v", err)
		}
	}
	// 攒下的统计是隔几秒一起提交的，这里直接提交。
	n.e.flush(ctx)

	before := now.AddDate(0, 0, -400)
	// 两个旧小时的合计两条、明细两条。
	if n, err := n.e.Meta.PruneTraffic(ctx, before); err != nil || n != 4 {
		t.Fatalf("第一次清应该删 4 条，实际删了 %d 条（%v）", n, err)
	}
	got, err := n.e.Meta.QueryTraffic(ctx, time.Time{})
	if err != nil {
		t.Fatalf("读流量合计: %v", err)
	}
	if len(got) != 1 || got[0].Hour != fresh.Format(trafficHourLayout) || got[0].Requests != 1 {
		t.Fatalf("清完之后合计里应该只剩新的那一个小时，实际是 %+v", got)
	}
	details, err := n.e.Meta.QueryTrafficDetail(ctx, time.Time{})
	if err != nil {
		t.Fatalf("读流量明细: %v", err)
	}
	if len(details) != 1 || details[0].Hour != fresh.Format(trafficHourLayout) || details[0].Bucket != "books" || details[0].Op != "GetObject" {
		t.Fatalf("清完之后明细里应该只剩新的那一条，实际是 %+v", details)
	}

	// 再清一次：已经没有比这更旧的，什么都不删。
	if n2, err := n.e.Meta.PruneTraffic(ctx, before); err != nil || n2 != 0 {
		t.Fatalf("第二次清应该删 0 条，实际删了 %d 条（%v）", n2, err)
	}
}
