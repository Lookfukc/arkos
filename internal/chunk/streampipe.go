package chunk

import (
	"context"
	"errors"
	"io"
	"sync"
)

// streamBuffer 是一条流在内存里最多攒着多少数据还没送出去。够放四个读缓冲，对端偶尔慢一下不用收数据的一边等它。
const streamBuffer = 1 << 20

var errStreamClosed = errors.New("这条流已经结束")

// streamBuf 是推流用的带缓冲的管道：一边 Write（收数据的那边），一边 Read（往连接上送的那边）。
//
// 不用 io.Pipe，是因为它一点缓冲都没有：写进去多少，要等读的那边读走多少，写的才返回。推流时读的
// 一边在往对端送，对端一次只从连接上读走四千字节左右，一次上传要来回几百趟，并发一高全耗在
// 「等对方来读」上。这里让收数据的一边写进内存就走，送的协程自己往后送；对端真慢了，才靠缓冲区满
// 拖住收数据的一边。
//
// Read 在数据送完、写的一边正常关闭之后回 io.EOF；写的一边放弃这条流（CloseWithError）时，
// Read 回那个错误，往对端送的请求跟着作废。
type streamBuf struct {
	ctx      context.Context // 整次上传的上下文：结束之后卡在读、写上的都要醒过来
	mu       sync.Mutex
	data     []byte        // 环形缓冲，第一次写的时候才分配
	r, n     int           // 读到哪里了、现在攒着多少字节
	closed   bool          // 不会再有数据写进来了
	err      error         // 放弃这条流的原因；正常关闭时是 nil
	started  chan struct{} // 读的一边第一次来读时关上，见 Stream.Finish
	start    sync.Once
	readable chan struct{}
	writable chan struct{}
}

func newStreamBuf(ctx context.Context) *streamBuf {
	return &streamBuf{ctx: ctx, started: make(chan struct{}), readable: make(chan struct{}), writable: make(chan struct{})}
}

// wake 叫醒在这个条件上等的所有人：把当前的通道关掉，再换一个新的给后面来的人等。
// 要在拿住 mu 之后调。
func wake(ch *chan struct{}) {
	close(*ch)
	*ch = make(chan struct{})
}

// Write 把 p 全部放进缓冲区，放不下就等读走一些。这条流被放弃或者整次上传结束了，回已经放进去的字节数和原因。
func (b *streamBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.data == nil {
		b.data = make([]byte, streamBuffer)
	}
	done := 0
	for done < len(p) {
		if b.err != nil {
			return done, b.err
		}
		if b.closed {
			return done, errStreamClosed
		}
		free := len(b.data) - b.n
		if free > 0 {
			c := min(free, len(p)-done)
			b.fill(p[done : done+c])
			done += c
			wake(&b.readable)
			continue
		}
		wait := b.writable
		b.mu.Unlock()
		select {
		case <-wait:
		case <-b.ctx.Done():
			b.mu.Lock()
			return done, b.ctx.Err()
		}
		b.mu.Lock()
	}
	return done, nil
}

// Read 取走缓冲区里的数据，最多填满 p。写的一边正常关闭之后回 io.EOF。
func (b *streamBuf) Read(p []byte) (int, error) {
	b.start.Do(func() { close(b.started) })
	b.mu.Lock()
	defer b.mu.Unlock()
	for {
		if b.n > 0 {
			c := min(len(p), b.n)
			b.drain(p[:c])
			wake(&b.writable)
			return c, nil
		}
		if b.err != nil {
			return 0, b.err
		}
		if b.closed {
			return 0, io.EOF
		}
		wait := b.readable
		b.mu.Unlock()
		select {
		case <-wait:
		case <-b.ctx.Done():
			b.mu.Lock()
			return 0, b.ctx.Err()
		}
		b.mu.Lock()
	}
}

// Close 表示数据写完了。之后 Read 把剩下的送完就回 io.EOF。
func (b *streamBuf) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	wake(&b.readable)
	wake(&b.writable)
	return nil
}

// CloseWithError 放弃这条流：缓冲区里剩的不要了，卡在读、写上的都带着原因返回。
func (b *streamBuf) CloseWithError(err error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		b.err = err
	}
	b.closed = true
	b.n = 0
	wake(&b.readable)
	wake(&b.writable)
	return nil
}

// fill 把 c 接到缓冲区末尾。要在拿住 mu、并且确认放得下之后调。
func (b *streamBuf) fill(c []byte) {
	end := b.r + b.n
	n := copy(b.data[end%len(b.data):], c)
	copy(b.data, c[n:])
	b.n += len(c)
}

// drain 从缓冲区开头取最多 len(p) 个字节。要在拿住 mu 之后调。
func (b *streamBuf) drain(p []byte) {
	n := copy(p, b.data[b.r:])
	n += copy(p[n:], b.data[:])
	b.r = (b.r + n) % len(b.data)
	b.n -= n
}
