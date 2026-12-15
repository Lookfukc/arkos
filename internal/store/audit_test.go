package store

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// fakeRelinker 只记得 PlaceChunk 该回什么：巡检重新登记时元数据那头会有的三种答复。
type fakeRelinker struct {
	placeErr error
	placed   []string
}

func (f *fakeRelinker) ChunkSize(context.Context, string) (int64, error) { return 1 << 20, nil }

func (f *fakeRelinker) PlaceChunk(_ context.Context, id, _ string) error {
	if f.placeErr != nil {
		return f.placeErr
	}
	f.placed = append(f.placed, id)
	return nil
}

// 巡检重新登记一块时，这块正好被删了（查引用时还在，登记时没了）：不算错、不记告警，也不算补回来了一块。
// 以前这种情况会记一条「巡检重新登记数据块失败」，删一次对象就刷一屏。
func TestAuditRelink(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		placeErr error
		wantOK   bool
		wantLog  string
	}{
		{name: "登记上", placeErr: nil, wantOK: true},
		{name: "正好被删", placeErr: ErrNotFound},
		{name: "真的出错", placeErr: errors.New("disk I/O error"), wantLog: "巡检重新登记数据块失败"},
	}
	for _, c := range cases {
		var logs bytes.Buffer
		m := &fakeRelinker{placeErr: c.placeErr}
		if got := relink(ctx, m, "c1", "n1", slog.New(slog.NewTextHandler(&logs, nil))); got != c.wantOK {
			t.Errorf("%s：relink = %v，应为 %v", c.name, got, c.wantOK)
		}
		if has := strings.Contains(logs.String(), "巡检重新登记数据块失败"); has != (c.wantLog != "") {
			t.Errorf("%s：记下的告警是 %q，%s告警", c.name, logs.String(), map[bool]string{true: "不应该有", false: "应该有"}[c.wantLog == ""])
		}
		if c.wantOK && (len(m.placed) != 1 || m.placed[0] != "c1") {
			t.Errorf("%s：没有登记到元数据里: %v", c.name, m.placed)
		}
	}
}
