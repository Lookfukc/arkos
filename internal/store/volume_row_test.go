package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/root"
)

// 卷表的整行提交和分区表一样，只收带着最新版本号的：换副本的、封口的、压实的、退场的都会改这一行。
// 拿着读出来的旧行写回来会被拒绝，已经有的行不能当新行盖掉，已经退场删掉的行也不会被写回来。
func TestAVolumeRowWrittenBackStaleIsRefused(t *testing.T) {
	n := startNode(t, "n1", "", 1)
	waitReady(t, n)
	ctx := context.Background()
	const id = "vol-row-test"

	// 登记一个新卷：版本号从 0 起，记上之后是 1。
	row := model.Volume{ID: id, Primary: n.id, Replicas: []string{n.id}, State: model.VolOpen, Created: time.Now()}
	if err := n.e.putVolumeRow(ctx, &row); err != nil {
		t.Fatalf("登记新卷: %v", err)
	}
	if row.Rev != 1 {
		t.Fatalf("记上之后本机这份的版本号应当是 1，实际 %d", row.Rev)
	}
	cur, ok, err := n.e.volumeInfo(ctx, id)
	if err != nil || !ok || cur.Rev != 1 || cur.State != model.VolOpen {
		t.Fatalf("读回来应当是版本 1 的「在写」：%v %v %+v", ok, err, cur)
	}

	// 另一处拿着这之前读出来的那一行（比如要把它改回「封口」）整行写回来：拒绝，那一行不变。
	stale := cur
	stale.Rev, stale.State = 0, model.VolSealed
	if err := proposeRoot(ctx, n.e, root.OpPutVolume, root.VolumeHead{V: stale}, nil); !errors.Is(err, model.ErrStale) {
		t.Fatalf("拿旧行写回来应该被拒绝，得到 %v", err)
	}
	fresh := model.Volume{ID: id, Primary: "n9", Replicas: []string{"n9"}, State: model.VolOpen, Created: time.Now()}
	if err := proposeRoot(ctx, n.e, root.OpPutVolume, root.VolumeHead{V: fresh}, nil); !errors.Is(err, model.ErrStale) {
		t.Fatalf("把已有的行当新行盖掉应该被拒绝，得到 %v", err)
	}
	if after, _, err := n.e.volumeInfo(ctx, id); err != nil || after.Rev != cur.Rev || after.State != cur.State || after.Primary != cur.Primary || !slices.Equal(after.Replicas, cur.Replicas) {
		t.Fatalf("被拒绝的两次写入之后这一行变了：(%v) %+v", err, after)
	}

	// 按最新的那一行改就没事：记上之后本机这份的版本号跟着往上加，接着改这一行还能记上。
	v := cur
	v.State, v.SealedAt = model.VolSealed, time.Now()
	if err := n.e.putVolumeRow(ctx, &v); err != nil || v.Rev != 2 {
		t.Fatalf("按最新的一行封口: %v，版本号 %d", err, v.Rev)
	}
	v.State = model.VolCompacting
	if err := n.e.putVolumeRow(ctx, &v); err != nil || v.Rev != 3 {
		t.Fatalf("接着改成「压实中」: %v，版本号 %d", err, v.Rev)
	}

	// 这一行退场删掉之后，拿着删之前读出来的那一行写回来：找不到，那一行不会回来。
	if err := proposeRoot(ctx, n.e, root.OpDeleteVolume, root.NameHead{Name: id}, nil); err != nil {
		t.Fatalf("删卷的记录: %v", err)
	}
	if err := proposeRoot(ctx, n.e, root.OpPutVolume, root.VolumeHead{V: v}, nil); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("写一行已经不在的，应该说找不到，得到 %v", err)
	}
	if _, ok, err := n.e.volumeInfo(ctx, id); err != nil || ok {
		t.Fatalf("退场删掉的行被写回来了：在不在=%v %v", ok, err)
	}
}
