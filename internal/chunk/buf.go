package chunk

import "sync"

// pool 是块缓冲区池。读一块要占一整块 MaxSize 大小的内存，并发下载多了靠它复用，少让垃圾回收干重活。
var pool = sync.Pool{New: func() any {
	b := make([]byte, MaxSize)
	return &b
}}

// Get 借一块 MaxSize 大小的缓冲区，用完必须 Put 回去。
func Get() []byte {
	b := pool.Get().(*[]byte)
	return (*b)[:MaxSize]
}

// get 借一块能装下 n 个字节的缓冲区。不满一块的按实际大小现分配（大多数对象都远小于一块，
// 借固定大小的话几十个并发下载就要白占上 GB 内存），用完交给垃圾回收；满块的走池子。
func get(n int) []byte {
	if n < MaxSize {
		return make([]byte, n)
	}
	return Get()
}

// Put 归还借来的缓冲区。
func Put(b []byte) {
	if cap(b) < MaxSize {
		return
	}
	b = b[:MaxSize:MaxSize]
	pool.Put(&b)
}
