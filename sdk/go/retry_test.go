package arkos_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/sdk/go"
)

// flaky 是一个可编程的假服务端：每个路径有自己的应答脚本，按请求先后依次执行，用完最后一条就一直用它。
type flaky struct {
	calls  map[string]*int32
	plan   map[string][]step
	bodies map[string][]string
}

type step struct {
	status  int    // 0 表示不回应答，直接把连接断掉
	body    string // 应答体
	wait    time.Duration
	retryIn string // Retry-After 头
}

func newFlaky() *flaky {
	return &flaky{calls: map[string]*int32{}, plan: map[string][]step{}, bodies: map[string][]string{}}
}

func (f *flaky) on(path string, steps ...step) *int32 {
	n := new(int32)
	f.calls[path], f.plan[path], f.bodies[path] = n, steps, nil
	return n
}

func (f *flaky) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	steps, ok := f.plan[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	n := int(atomic.AddInt32(f.calls[r.URL.Path], 1)) - 1
	if n >= len(steps) {
		n = len(steps) - 1
	}
	s := steps[n]
	if r.URL.Path == "/books/put" || r.URL.Path == "/books/init" {
		f.bodies[r.URL.Path] = append(f.bodies[r.URL.Path], string(b))
	}
	if s.wait > 0 {
		time.Sleep(s.wait)
	}
	if s.status == 0 {
		// 不回应答就把连接断掉：客户端读到 EOF。
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if s.retryIn != "" {
		w.Header().Set("Retry-After", s.retryIn)
	}
	w.WriteHeader(s.status)
	_, _ = io.WriteString(w, s.body)
}

func newClient(t *testing.T, f *flaky, tune func(*arkos.Options)) *arkos.Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	opt := arkos.Options{RetryDelay: 5 * time.Millisecond}
	if tune != nil {
		tune(&opt)
	}
	c, err := arkos.New(srv.URL, "AK", "SK", opt)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// 服务器回「暂时不可用」之后重试：读、写、列举都等到它恢复，写的时候请求体原样再发一遍。
func TestATemporarilyUnavailableAnswerIsRetried(t *testing.T) {
	f := newFlaky()
	gets := f.on("/books/a.txt", step{status: 503}, step{status: 503}, step{status: 200, body: "hello"})
	puts := f.on("/books/b.txt", step{status: 503}, step{status: 200})
	list := f.on("/books", step{status: 503}, step{status: 200, body: `<?xml version="1.0"?><ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`})
	c := newClient(t, f, nil)
	ctx := context.Background()

	rc, _, err := c.Get(ctx, "books", "a.txt")
	if err != nil {
		t.Fatalf("前两次 503，第三次应当成功: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "hello" || atomic.LoadInt32(gets) != 3 {
		t.Fatalf("读取应当在第 3 次成功，实际读了 %q、发了 %d 次", data, *gets)
	}

	big := bytes.Repeat([]byte("0123456789abcdef"), 64<<10) // 1 MiB
	if _, err := c.Put(ctx, "books", "b.txt", big); err != nil {
		t.Fatalf("写入遇到一次 503 之后应当重试成功: %v", err)
	}
	for i, got := range f.bodies["/books/b.txt"] {
		if len(got) != len(big) || got[:32] != string(big[:32]) || got[len(got)-32:] != string(big[len(big)-32:]) {
			t.Fatalf("第 %d 次写入的请求体不完整：%d 字节", i+1, len(got))
		}
	}
	if *puts != 2 {
		t.Fatalf("写入应当发 2 次，实际 %d 次", *puts)
	}

	if _, err := c.List(ctx, "books", ""); err != nil || *list != 2 {
		t.Fatalf("列举遇到一次 503 之后应当重试成功: %v（发了 %d 次）", err, *list)
	}
}

// 连接断了：不带请求体的读取重试；带请求体的写入不重试（那一次可能已经被执行了）。
func TestABrokenConnectionIsRetriedOnlyWhereItIsSafe(t *testing.T) {
	f := newFlaky()
	gets := f.on("/books/a.txt", step{}, step{status: 200, body: "hello"})
	puts := f.on("/books/b.txt", step{}, step{status: 200})
	c := newClient(t, f, nil)
	ctx := context.Background()

	rc, _, err := c.Get(ctx, "books", "a.txt")
	if err != nil {
		t.Fatalf("第一次连接被断开，第二次应当成功: %v", err)
	}
	rc.Close()
	if *gets != 2 {
		t.Fatalf("读取应当发 2 次，实际 %d 次", *gets)
	}
	if _, err := c.Put(ctx, "books", "b.txt", []byte("x")); err == nil {
		t.Fatal("写入时连接被断开，不知道服务器执行了没有，不该重试，应当把错误交给调用方")
	}
	if *puts != 1 {
		t.Fatalf("写入应当只发 1 次，实际 %d 次", *puts)
	}
}

// 重试有次数上限，每次等的时间加倍；不重试的设置下第一次失败就返回。
func TestRetriesStopAtTheLimit(t *testing.T) {
	f := newFlaky()
	f.on("/books/a.txt", step{status: 503})
	c := newClient(t, f, func(o *arkos.Options) { o.RetryDelay = 20 * time.Millisecond })
	ctx := context.Background()
	start := time.Now()
	_, _, err := c.Get(ctx, "books", "a.txt")
	if err == nil || !strings.Contains(err.Error(), "HTTP 503") || *f.calls["/books/a.txt"] != 4 {
		t.Fatalf("默认重试 3 次，一共发 4 次，最后把 503 交给调用方: %v（发了 %d 次）", err, *f.calls["/books/a.txt"])
	}
	// 等 20 + 40 + 80 毫秒。
	if d := time.Since(start); d < 130*time.Millisecond {
		t.Fatalf("重试之间应当等待，实际一共用了 %v", d)
	}

	f2 := newFlaky()
	f2.on("/books/a.txt", step{status: 503}, step{status: 200, body: "hello"})
	c2 := newClient(t, f2, func(o *arkos.Options) { o.MaxRetries = -1 })
	if _, _, err := c2.Get(ctx, "books", "a.txt"); err == nil || *f2.calls["/books/a.txt"] != 1 {
		t.Fatalf("MaxRetries 为 -1 时不该重试: %v（发了 %d 次）", err, *f2.calls["/books/a.txt"])
	}
}

// 服务器在 Retry-After 里说了等多久，就按它说的等。
func TestRetryAfterIsHonoured(t *testing.T) {
	f := newFlaky()
	f.on("/books/a.txt", step{status: 503, retryIn: "1"}, step{status: 200, body: "hello"})
	c := newClient(t, f, nil)
	start := time.Now()
	rc, _, err := c.Get(context.Background(), "books", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	if d := time.Since(start); d < time.Second {
		t.Fatalf("Retry-After 是 1 秒，实际 %v 之后就重试了", d)
	}
}

// 等服务器开始应答有时限；应答开始之后，读数据要多久不受这个时限限制。
func TestWaitingForTheAnswerHasALimitThatDoesNotCutTheData(t *testing.T) {
	f := newFlaky()
	f.on("/books/slow.txt", step{status: 200, wait: 400 * time.Millisecond})
	f.on("/books/trickle.txt", step{status: 200})
	c := newClient(t, f, func(o *arkos.Options) { o.ResponseHeaderTimeout = 100 * time.Millisecond })
	ctx := context.Background()

	start := time.Now()
	_, _, err := c.Get(ctx, "books", "slow.txt")
	if err == nil || !strings.Contains(err.Error(), "没有等到服务器的应答") || time.Since(start) > 350*time.Millisecond {
		t.Fatalf("400 毫秒才应答、时限 100 毫秒，应当在 100 毫秒左右报超时: %v（用了 %v）", err, time.Since(start))
	}

	// 头马上到，数据每 80 毫秒来一块，一共 400 毫秒：比时限长，也要完整读完。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		for i := 0; i < 5; i++ {
			_, _ = io.WriteString(w, "chunk")
			fl.Flush()
			if i < 4 {
				time.Sleep(80 * time.Millisecond)
			}
		}
	}))
	defer srv.Close()
	c2, err := arkos.New(srv.URL, "AK", "SK", arkos.Options{ResponseHeaderTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	rc, _, err := c2.Get(ctx, "books", "trickle.txt")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || string(data) != "chunkchunkchunkchunkchunk" {
		t.Fatalf("应答开始之后数据要能读完: %q, %v", data, err)
	}
}

// 管理口请求：暂时不可用时重试，整个请求有时间上限。
func TestAdminCallsRetryOnUnavailableAndHaveALimit(t *testing.T) {
	var logins, deletes int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/login" {
			atomic.AddInt32(&deletes, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":200}`)
			return
		}
		if atomic.AddInt32(&logins, 1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":200,"data":{"accessToken":"t1","refreshToken":"r1","expiresIn":3600}}`)
	}))
	defer srv.Close()
	c, err := arkos.New("", "AK", "SK", arkos.Options{AdminEndpoint: srv.URL, AdminUser: "admin", AdminPassword: "pw", RetryDelay: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteKey(context.Background(), "SOMEKEY"); err != nil {
		t.Fatalf("登录遇到两次 503 之后应当成功: %v", err)
	}
	if logins != 3 || deletes != 1 {
		t.Fatalf("登录应当发 3 次、删除发 1 次，实际 %d 次和 %d 次", logins, deletes)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	c2, _ := arkos.New("", "AK", "SK", arkos.Options{AdminEndpoint: slow.URL, AdminUser: "admin", AdminPassword: "pw", AdminTimeout: 100 * time.Millisecond})
	start := time.Now()
	err = c2.DeleteKey(context.Background(), "SOMEKEY")
	if err == nil || !strings.Contains(err.Error(), "超过了") || time.Since(start) > 350*time.Millisecond {
		t.Fatalf("管理口 400 毫秒才应答、上限 100 毫秒，应当报超时: %v（用了 %v）", err, time.Since(start))
	}
}

// 超时不重试：服务端只是慢，再发一次只会更慢。
func TestATimeoutIsNotRetried(t *testing.T) {
	var dials int32
	slow := &net.Dialer{Timeout: 50 * time.Millisecond}
	c, err := arkos.New("http://192.0.2.1:9000", "AK", "SK", arkos.Options{
		MaxRetries: 3, RetryDelay: time.Millisecond,
		HTTPClient: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			atomic.AddInt32(&dials, 1)
			return slow.DialContext(ctx, "tcp", "192.0.2.1:9000") // 文档里留着不做解析的地址，连不上
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.Get(context.Background(), "books", "a.txt")
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() || atomic.LoadInt32(&dials) != 1 {
		t.Fatalf("连接超时不该重试: %v（连了 %d 次）", err, dials)
	}
}

// 调用方取消请求之后不再重试。
func TestARetryStopsWhenTheCallerGivesUp(t *testing.T) {
	f := newFlaky()
	f.on("/books/a.txt", step{status: 503})
	c := newClient(t, f, func(o *arkos.Options) { o.RetryDelay = time.Second })
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	_, _, err := c.Get(ctx, "books", "a.txt")
	if !errors.Is(err, context.Canceled) || *f.calls["/books/a.txt"] != 1 {
		t.Fatalf("取消之后不该再发: %v（发了 %d 次）", err, *f.calls["/books/a.txt"])
	}
}
