package shard

import (
	"bytes"
	"context"
	"fmt"
	mrand "math/rand"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
)

// 大分区的快照会把整个分区导出一遍（内联对象多的分区有好几个 GB）。这个测试盯着的是导出期间提交有没有被卡住：
// 导出之前、期间、之后各记一个最慢的提交，导出开始满三秒、十秒各打一次协程栈，看卡在哪一行。
// 断言只有一条：导出期间最慢的一次提交不能比导出之前慢十倍以上、还超过两秒。盘的速度决定绝对值，这里看的是倍数。
func TestCommitsKeepFlowingWhileABigShardIsDumped(t *testing.T) {
	if testing.Short() {
		t.Skip("要写半 GB，短模式不跑")
	}
	n := newNode(t, newRoster(), "a", freeAddr(t), t.TempDir(), nil, true)
	openShard(t, letters, n)
	g := n.m.Group(letters.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	val := make([]byte, 40<<10)
	_, _ = mrand.Read(val)
	// 门槛是 snapshotMinEntries（16384 条）和 snapshotBytes（512 MiB）：40 KiB 一条要写到 13108 条才够。
	const total = 15000
	worst := map[string]time.Duration{"before": 0, "during": 0, "after": 0}
	count := map[string]int{}
	var (
		dumpStart time.Time
		shots     int
		dumped    bool
	)
	write := func(from, to int) {
		t.Helper()
		for i := from; i < to; i++ {
			phase := "before"
			if g.dumping.Load() {
				if dumpStart.IsZero() {
					dumpStart = time.Now()
					t.Logf("第 %d 条之前快照开始导出", i)
				}
				phase = "during"
				// 导出进行到第三秒、第十秒各打一次协程栈：卡着的那几行只在导出期间看得到。
				if shots < 2 && time.Since(dumpStart) > time.Duration(3+7*shots)*time.Second {
					shots++
					t.Logf("导出进行到第 %s，第 %d 条之前，协程栈：\n%s", time.Since(dumpStart).Round(time.Second), i, stacks())
				}
			} else if !dumpStart.IsZero() {
				if !dumped {
					dumped = true
					t.Logf("第 %d 条之前快照导出结束，用了 %s", i, time.Since(dumpStart).Round(time.Millisecond))
				}
				phase = "after"
			}
			key := fmt.Sprintf("p%07d", i)
			t0 := time.Now()
			if _, err := n.m.Propose(ctx, letters.ID, model.Command{Op: opPut, Head: []byte(key), Data: val}); err != nil {
				t.Fatalf("写第 %d 条失败: %v", i, err)
			}
			d := time.Since(t0)
			if d > worst[phase] {
				worst[phase] = d
			}
			count[phase]++
		}
	}
	write(0, total)
	for i := 0; i < 6 && !dumped; i++ {
		write(total+i*5000, total+(i+1)*5000)
	}
	if !dumped {
		t.Fatalf("又写了 30000 条快照还没导出完：snapIndex=%d", g.snapIndex.Load())
	}
	write(total+30000, total+33000)
	t.Logf("最慢的一次提交：之前 %s（%d 条），期间 %s（%d 条），之后 %s（%d 条）",
		worst["before"], count["before"], worst["during"], count["during"], worst["after"], count["after"])
	if worst["during"] > 10*worst["before"] && worst["during"] > 2*time.Second {
		t.Errorf("导出快照期间提交被卡住：期间最慢 %s，之前最慢 %s", worst["during"], worst["before"])
	}
}

// stacks 只留和分区、引擎有关的协程，别的（测试框架、计时器）太多，淹掉要看的。
func stacks() string {
	var b bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&b, 2); err != nil {
		return err.Error()
	}
	var keep []string
	for _, g := range strings.Split(b.String(), "\n\n") {
		if strings.Contains(g, "gitee.com/xie-fanlei/arkos/internal/shard.") || strings.Contains(g, "pebble.") {
			keep = append(keep, g)
		}
	}
	out := strings.Join(keep, "\n\n")
	if len(out) > 16000 {
		out = out[:16000] + "\n...(截断)"
	}
	return out
}
