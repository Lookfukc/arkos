package volume

import (
	"errors"
	"net"
	"testing"
	"time"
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
