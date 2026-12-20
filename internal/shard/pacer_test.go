package shard

import (
	"bytes"
	"testing"
	"time"
)

func TestPacerLetsABurstThroughThenSlowsToTheRate(t *testing.T) {
	oldBPS, oldBurst := snapshotBPS, snapshotBurst
	snapshotBPS, snapshotBurst = 256<<10, 64<<10 // 每秒 256 KiB，开头先放 64 KiB
	defer func() { snapshotBPS, snapshotBurst = oldBPS, oldBurst }()

	var buf bytes.Buffer
	p := &pacer{w: &buf}
	chunk := make([]byte, 32<<10)

	start := time.Now()
	for i := 0; i < 2; i++ { // 正好一桶：不用等
		if _, err := p.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	burst := time.Since(start)
	for i := 0; i < 4; i++ { // 再写 128 KiB：按每秒 256 KiB 要半秒
		if _, err := p.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	total := time.Since(start)

	if burst > 200*time.Millisecond {
		t.Fatalf("the first bucket took %v, it should go straight through", burst)
	}
	if total < 450*time.Millisecond || total > 3*time.Second {
		t.Fatalf("192 KiB at 256 KiB/s with a 64 KiB head start took %v, want about half a second", total)
	}
	if buf.Len() != 6*32<<10 {
		t.Fatalf("wrote %d bytes, want %d", buf.Len(), 6*32<<10)
	}
}

func TestPacerRefillsUpToTheBurst(t *testing.T) {
	oldBPS, oldBurst := snapshotBPS, snapshotBurst
	snapshotBPS, snapshotBurst = 1<<20, 64<<10
	defer func() { snapshotBPS, snapshotBurst = oldBPS, oldBurst }()

	p := &pacer{w: &bytes.Buffer{}}
	// 用光一桶，再让时间过去一秒：只补回到一桶，不会越攒越多
	p.left = -4096
	p.last = time.Now().Add(-time.Second)
	if _, err := p.Write(make([]byte, 32<<10)); err != nil {
		t.Fatal(err)
	}
	if p.left != 32<<10 {
		t.Fatalf("after a second of rest the bucket holds %d tokens, want %d", p.left, 32<<10)
	}
}
