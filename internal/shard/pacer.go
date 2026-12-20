package shard

import (
	"io"
	"time"
)

// 快照导出限速。几个副本常常同时拍快照，不限速就是几路一起往盘上写一两 GB，盘被占满之后日志落盘
// 跟着卡（三节点实测：导出的那十几秒里写入和读取停了 5～14 秒）。开头先放一整桶，之后按匀速写。
var (
	snapshotBPS   = 64 << 20 // 每秒最多写多少
	snapshotBurst = 64 << 20 // 攒起来一次最多能写多少
)

// pacer 是一个限速的写入器：令牌桶，一个字节一个令牌。
type pacer struct {
	w    io.Writer
	last time.Time // 上次取令牌的时刻；零值表示还没取过
	left int       // 桶里还剩多少令牌
}

func (p *pacer) Write(b []byte) (int, error) {
	now := time.Now()
	if p.last.IsZero() {
		p.left = snapshotBurst
	} else {
		p.left += int(float64(now.Sub(p.last)) / float64(time.Second) * float64(snapshotBPS))
		if p.left > snapshotBurst {
			p.left = snapshotBurst
		}
	}
	p.last = now
	p.left -= len(b)
	if p.left < 0 {
		// 桶空了：等桶里攒够这一笔再写。写完那一刻桶是空的。
		time.Sleep(time.Duration(float64(-p.left) / float64(snapshotBPS) * float64(time.Second)))
		p.last, p.left = time.Now(), 0
	}
	return p.w.Write(b)
}
