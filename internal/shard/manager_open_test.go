package shard

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// 打开一个分区很慢、而且最后失败了的时候，分区的信息取不到，那一条慢日志照样要记出来，不能空指针。
func TestSlowOpenLogSurvivesAFailedOpen(t *testing.T) {
	var buf bytes.Buffer
	m := &Manager{log: slog.New(slog.NewTextHandler(&buf, nil))}

	// 打开失败：没有分区对象。
	m.noteSlowOpen(Range{ID: 7}, nil, 2*time.Second, errors.New("disk on fire"))
	out := buf.String()
	if !strings.Contains(out, "打开一个分区很慢") || !strings.Contains(out, "shard=7") || !strings.Contains(out, "disk on fire") {
		t.Fatalf("打开失败也要记下这一条: %q", out)
	}

	// 打开成功：写上 Raft 要从头读的日志条数和起 Raft 花的时间。
	buf.Reset()
	m.noteSlowOpen(Range{ID: 8}, &Group{openLogs: 1200, openRaft: 1500 * time.Millisecond}, 3*time.Second, nil)
	out = buf.String()
	for _, want := range []string{"shard=8", "took=3s", "logs=1200", "inRaft=1.5s"} {
		if !strings.Contains(out, want) {
			t.Fatalf("慢日志里应当有 %s: %q", want, out)
		}
	}

	// 不慢的不记。
	buf.Reset()
	m.noteSlowOpen(Range{ID: 9}, nil, 10*time.Millisecond, nil)
	if buf.Len() != 0 {
		t.Fatalf("不慢的时候不该记: %q", buf.String())
	}
}
