package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
)

// 每台节点每一轮对每张卷做什么，只看卷表那一行、本机是不是它的副本、本机有没有这一份这几样。
func TestVolumeDutyFor(t *testing.T) {
	const me = "n1"
	fresh, old := time.Now(), time.Now().Add(-2*time.Hour)
	mine := []string{"n2", me}
	notMine := []string{"n2", "n3"}
	cases := []struct {
		name          string
		v             model.Volume
		have, leaving bool
		behind        bool
		want          volumeDuty
	}{
		{"主副本在写的卷", model.Volume{Primary: me, Replicas: []string{me, "n2"}, State: model.VolOpen, Created: fresh}, true, false, false, dutyNone},
		{"主副本封了口的卷", model.Volume{Primary: me, Replicas: []string{me, "n2"}, State: model.VolSealed, Created: old}, true, false, false, dutyNone},
		{"主副本被记成缺了一段", model.Volume{Primary: me, Replicas: []string{me, "n2"}, State: model.VolOpen, Created: old}, true, false, true, dutyNone},
		{"副本有这一份", model.Volume{Primary: "n2", Replicas: mine, State: model.VolOpen, Created: old}, true, false, false, dutyCheckTail},
		{"副本缺了一段", model.Volume{Primary: "n2", Replicas: mine, State: model.VolOpen, Created: old}, true, false, true, dutyResync},
		{"副本没有这一份，卷刚建", model.Volume{Primary: "n2", Replicas: mine, State: model.VolOpen, Created: fresh}, false, false, false, dutyWaitCopy},
		{"副本没有这一份，卷建了有一阵了", model.Volume{Primary: "n2", Replicas: mine, State: model.VolOpen, Created: old}, false, false, false, dutyResync},
		{"副本没有这一份，卷封了口", model.Volume{Primary: "n2", Replicas: mine, State: model.VolSealed, Created: fresh}, false, false, false, dutyResync},
		{"本机正在被移出", model.Volume{Primary: "n2", Replicas: mine, State: model.VolOpen, Created: old}, false, true, false, dutyNone},
		{"名单里没有本机，可本机有这一份", model.Volume{Primary: "n2", Replicas: notMine, State: model.VolOpen, Created: old}, true, false, false, dutyDropLater},
		{"名单里没有本机，本机也没有这一份", model.Volume{Primary: "n2", Replicas: notMine, State: model.VolOpen, Created: old}, false, false, false, dutyNone},
		{"退场中的卷，本机是副本", model.Volume{Primary: "n2", Replicas: mine, State: model.VolRetiring, Created: old}, true, false, false, dutyRetire},
		{"退场中的卷，本机不是副本却有这一份", model.Volume{Primary: "n2", Replicas: notMine, State: model.VolRetiring, Created: old}, true, false, false, dutyDrop},
		{"退场中的卷，本机没有这一份", model.Volume{Primary: "n2", Replicas: notMine, State: model.VolRetiring, Created: old}, false, false, false, dutyNone},
	}
	for _, c := range cases {
		if got := volumeDutyFor(c.v, me, c.have, c.leaving, c.behind); got != c.want {
			t.Errorf("%s：得到 %d，应当是 %d", c.name, got, c.want)
		}
	}
}

// 主副本这一份就是基准。以前主副本也会被当成落后的副本去「补尾巴」「整卷重拷」，结果把自己的文件换成了
// 副本那一份，还没推出去的尾巴跟着丢了。主副本的卷：不能重拷，「落后」也不往上报。
func TestPrimaryVolumeIsNeverReplacedByACopy(t *testing.T) {
	ctx := context.Background()
	a := startNode(t, "n1", "", 2)
	waitReady(t, a)
	b := startNode(t, "n2", a.addr, 2)
	waitCluster(t, a, 2)
	objectShardReady(t, a.e)
	if err := a.e.Meta.InsertBucket(ctx, Bucket{Name: "own", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("建桶: %v", err)
	}
	putObj(t, a.e, "own", "one.bin", pattern(300<<10), "")

	var row model.Volume
	for _, v := range volumesOf(t, a.e) {
		if v.Primary == a.id {
			row = v
		}
	}
	if row.ID == "" || !slices.Contains(row.Replicas, b.id) {
		t.Fatalf("n1 没有自己当主副本、n2 当副本的卷：%+v", row)
	}
	before, ok := a.e.vols.Get(row.ID)
	if !ok || !a.e.vols.Owns(row.ID) {
		t.Fatalf("n1 手上没有自己写的卷，或者不认它是自己写的：ok=%v", ok)
	}
	size := before.Length()
	row.Created = time.Now().Add(-2 * time.Hour) // 看起来像建了有一阵的卷

	a.e.resyncVolume(ctx, row, true)
	a.e.resyncVolume(ctx, row, false)
	a.e.noteLag(row.ID, 3)
	a.e.checkTail(ctx, row)
	time.Sleep(3 * passEvery / 2) // 重拷是在后台起的，给它一点时间

	after, ok := a.e.vols.Get(row.ID)
	if !ok || after != before {
		t.Fatalf("n1 主副本的卷被换掉了（换过之后就不是原来那个了）：ok=%v", ok)
	}
	if after.Length() != size {
		t.Fatalf("n1 主副本的卷长度变了：%d → %d", size, after.Length())
	}
	if a.e.lagging() != 0 {
		t.Fatalf("主副本的卷被报成落后了：%d", a.e.lagging())
	}
	if _, got := readObj(t, a.e, "own", "one.bin"); len(got) != 300<<10 {
		t.Fatalf("从 n1 读回来的内容不对：长度 %d", len(got))
	}
}
