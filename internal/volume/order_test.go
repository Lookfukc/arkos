package volume

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
)

// 一台连不上的副本：读数据时先问别的节点，过一会儿才再试它。
func TestUnreachableReplicaIsTriedLastForAWhile(t *testing.T) {
	s := &Store{unreachable: map[string]time.Time{}}
	s.noteUnreachable("10.0.0.3:9002", &net.OpError{Op: "dial", Err: errors.New("connection refused")})
	if got := s.readOrder([]string{"10.0.0.3:9002", "10.0.0.1:9002"}); got[0] != "10.0.0.1:9002" || got[1] != "10.0.0.3:9002" {
		t.Fatalf("连不上的地址该排到最后：%v", got)
	}

	// 不是连接错误（比如读的时候断线）不记
	s2 := &Store{unreachable: map[string]time.Time{}}
	s2.noteUnreachable("10.0.0.3:9002", errors.New("read: connection reset"))
	if got := s2.readOrder([]string{"10.0.0.3:9002", "10.0.0.1:9002"}); got[0] != "10.0.0.3:9002" {
		t.Fatalf("不该被记下来：%v", got)
	}

	// 过了这段时间就回到原来的次序
	s.unreachable["10.0.0.3:9002"] = time.Now().Add(-unreachableFor)
	if got := s.readOrder([]string{"10.0.0.3:9002", "10.0.0.1:9002"}); got[0] != "10.0.0.3:9002" {
		t.Fatalf("过了 %v 之后该恢复原来的次序：%v", unreachableFor, got)
	}
	if len(s.unreachable) != 0 {
		t.Fatalf("过期的记录该清掉：%v", s.unreachable)
	}
}

// rawRecords 把几条数据编成一串记录（记录头 + 数据），第一条的记录头在 pos。
func rawRecords(pos int64, datas ...[]byte) []byte {
	var out []byte
	h := make([]byte, HeaderSize)
	for _, d := range datas {
		putHeader(h, pos+HeaderSize, int64(len(d)), Crc(d))
		out = append(out, h...)
		out = append(out, d...)
		pos += HeaderSize + int64(len(d))
	}
	return out
}

func runAt(vol string, off int64, data []byte) model.Run {
	return model.Run{Vol: vol, Off: off, Len: int64(len(data)), Crc: Crc(data)}
}

func total(t *testing.T, p *peer, vol string) int64 {
	t.Helper()
	st, ok := p.s.StatsOf(vol)
	if !ok {
		t.Fatalf("%s 上没有卷 %s", p.s.node, vol)
	}
	return st.Total
}

// push 是 pushRaw 的简写：只关心回了什么状态码。
func push(t *testing.T, p *peer, vol string, body []byte) int {
	t.Helper()
	st, _ := pushRaw(t, p, vol, body)
	return st
}

// 主副本不收别处推来的记录：两边都往同一个卷里写、还互相推，两边这份都会对不上。
func TestPrimaryRefusesRecordsPushedByAnotherNode(t *testing.T) {
	ctx := context.Background()
	a, b, vol := pair(t, nil)
	one := []byte("written by a, pushed to b")
	if _, failed, err := a.s.Append(ctx, vol, []string{b.addr}, one); err != nil || len(failed) != 0 {
		t.Fatalf("a 写第一条没写好：err=%v failed=%v", err, failed)
	}
	before := total(t, a, vol)

	// b 把自己当成主副本，往 a 推一条
	if st := push(t, a, vol, rawRecords(before, []byte("pushed by b"))); st != http.StatusLocked {
		t.Fatalf("a 是主副本，却收下了别处推来的记录：回 %d", st)
	}
	if got := total(t, a, vol); got != before {
		t.Fatalf("a 的卷被改长了：%d → %d", before, got)
	}
	if a.s.Behind(vol) {
		t.Fatal("a 被拒了一次，却被记成「缺了一段」")
	}

	// b 自己也在往这个卷里写，再推给 a 就会被拒：拒了之后 b 不再往这个卷里写，a 那份不变
	if _, _, err := b.s.Append(ctx, vol, nil, []byte("b's own record")); err != nil {
		t.Fatal(err)
	}
	_, _, err := b.s.Append(ctx, vol, []string{a.addr}, []byte("b pushes this to a"))
	if !errors.Is(err, ErrNotPrimary) {
		t.Fatalf("b 该知道 a 才是这个卷的主副本，得到：%v", err)
	}
	if _, _, err = b.s.Append(ctx, vol, nil, []byte("b writes once more")); !errors.Is(err, ErrNotPrimary) {
		t.Fatalf("b 该停止往这个卷里写，得到：%v", err)
	}
	if got := total(t, a, vol); got != before {
		t.Fatalf("a 的卷变了：%d → %d", before, got)
	}
	// b 当副本那会儿收下的那条还在
	mustRead(t, b, runAt(vol, HeaderSize, one), one)
}

// 本机那一份上，同一个位置换成了别的记录（记录头完好、校验也对，只是不是元数据说的那一条）：
// 读的时候要发现，换另一份读，不能把错的内容当成对的交出去。
func TestReadSkipsACopyWhoseContentIsNotTheRecord(t *testing.T) {
	ctx := context.Background()
	a, b, vol := pair(t, nil)
	good := bytes.Repeat([]byte("good"), 2000)
	run, failed, err := a.s.Append(ctx, vol, []string{b.addr}, good)
	if err != nil || len(failed) != 0 {
		t.Fatalf("写第一条没写好：err=%v failed=%v", err, failed)
	}
	mustRead(t, b, run, good)

	// 另一处把自己当主副本，在同一个位置放了一条不同的记录（长度一样）
	other := bytes.Repeat([]byte("evil"), 2000)
	if st := push(t, b, vol, rawRecords(0, other)); st != http.StatusOK {
		t.Fatalf("换掉 b 那一份上的记录没成功：回 %d", st)
	}
	mustRead(t, b, runAt(vol, HeaderSize, other), other) // 现在那里是另一条
	if _, err = b.s.Read(ctx, run, nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("b 本机这一份已经不是这条记录了，只读本机该报内容对不上，得到：%v", err)
	}
	mustRead(t, b, run, good, a.addr) // 给出 a 的地址：换 a 那一份读
}

// 主副本把自己尾巴上的记录改了、又从中间重新推一遍：前面那些条位置对得上、内容不一样，
// 不能当成「早就有了」跳过，要从第一条不一样的那里起把本机的尾巴截掉重写。
func TestResentRecordThatDiffersReplacesTheLocalTail(t *testing.T) {
	ctx := context.Background()
	_, b, vol := pair(t, nil)
	one, two := []byte("record one"), []byte("record two")
	// off 是第 n 条记录里数据的位置（前面各条的长度按 datas 算）
	off := func(n int, datas ...[]byte) int64 {
		o := int64(HeaderSize)
		for i, d := range datas {
			if i == n {
				return o
			}
			o += HeaderSize + int64(len(d))
		}
		return o
	}

	first := rawRecords(0, one, two)
	if st := push(t, b, vol, first); st != http.StatusOK {
		t.Fatalf("头一回推没推成：回 %d", st)
	}
	mustRead(t, b, runAt(vol, off(1, one, two), two), two)

	// 一模一样的再推一遍：都在，跳过，卷不长
	if st := push(t, b, vol, first); st != http.StatusOK {
		t.Fatalf("重推一遍没推成：回 %d", st)
	}
	if got, want := total(t, b, vol), int64(len(first)); got != want {
		t.Fatalf("重推同样的记录不该让卷变长：%d → %d", want, got)
	}

	// 第一条换了个头、第二条照旧，从头重推
	ONE := []byte("record ONE")
	second := rawRecords(0, ONE, two)
	if st := push(t, b, vol, second); st != http.StatusOK {
		t.Fatalf("重推改过的记录没推成：回 %d", st)
	}
	if got, want := total(t, b, vol), int64(len(second)); got != want {
		t.Fatalf("重推之后卷的长度不对：%d，应当是 %d", got, want)
	}
	mustRead(t, b, runAt(vol, off(0, ONE, two), ONE), ONE)
	mustRead(t, b, runAt(vol, off(1, ONE, two), two), two)
	if _, err := b.s.Read(ctx, runAt(vol, off(0, one, two), one), nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("原来那条第一记录不该还在，得到：%v", err)
	}

	// 往后接着推第三条：接在重写的尾巴后面
	three := []byte("record three")
	if st := push(t, b, vol, rawRecords(int64(len(second)), three)); st != http.StatusOK {
		t.Fatalf("接着推没推成：回 %d", st)
	}
	mustRead(t, b, runAt(vol, off(2, ONE, two, three), three), three)
	if b.s.Behind(vol) {
		t.Fatal("补齐之后不该还记着「缺了一段」")
	}
}
