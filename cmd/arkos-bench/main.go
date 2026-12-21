// Command arkos-bench 是 arkos 的压测工具。
//
// 按给定的并发数不停地对数据口做上传、下载、查元信息，到时间为止，统计每种操作的吞吐和延迟分位。
// 多个节点地址用逗号隔开时，各并发协程轮着使用，相当于前面挂了个负载均衡。
//
//	arkos-bench -admin-endpoint http://127.0.0.1:9001 -password **** \
//	            -endpoints http://127.0.0.1:9000,http://127.0.0.1:9100 -concurrency 32 -duration 60s \
//	            -workload put=30,get=60,head=10 -size 1MiB -json result.json
//
// 不给密钥时用管理口的账号登录后临时建一把只对测试桶可读写的密钥，结束时删掉。
// 测试对象默认在结束后删除（-keep 保留）；上次中途断掉留下的对象用 -purge 清。
package main

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	mrand "math/rand"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	arkos "gitee.com/xie-fanlei/arkos/sdk/go"
)

type opKind int

const (
	opPut opKind = iota
	opGet
	opHead
	opCount
)

var opNames = [opCount]string{"put", "get", "head"}

// counters 是一个并发协程的累计数，中途汇报进度时取两次的差。
type counters struct {
	ops   [opCount]atomic.Int64
	errs  [opCount]atomic.Int64
	bytes [opCount]atomic.Int64
}

// keyPool 放已经上传成功的对象名和上传时拿到的校验值，下载和查元信息从这里取。
type keyPool struct {
	mu    sync.Mutex
	keys  []string
	etags []string // 和 keys 一一对应
	max   int
}

func (p *keyPool) add(key, etag string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.max > 0 && len(p.keys) >= p.max {
		return false
	}
	p.keys = append(p.keys, key)
	p.etags = append(p.etags, etag)
	return true
}

func (p *keyPool) hasRoom() bool {
	if p.max == 0 {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.keys) < p.max
}

func (p *keyPool) pick(r *mrand.Rand) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.keys) == 0 {
		return "", false
	}
	return p.keys[r.Intn(len(p.keys))], true
}

func (p *keyPool) snapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.keys...)
}

// manifest 是上传成功的对象清单：一行一个「对象名、校验值」，给之后的 -verify 用。
func (p *keyPool) manifest() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	for i, k := range p.keys {
		b.WriteString(k)
		b.WriteByte('\t')
		b.WriteString(p.etags[i])
		b.WriteByte('\n')
	}
	return b.String()
}

// errorLog 记每种错误出现了多少次，最多记 20 种，多的并进「其它」。
type errorLog struct {
	mu      sync.Mutex
	samples map[string]int64
}

func (l *errorLog) add(err error) {
	msg := err.Error()
	if len(msg) > 160 {
		msg = msg[:160]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.samples == nil {
		l.samples = make(map[string]int64)
	}
	if _, ok := l.samples[msg]; ok || len(l.samples) < 20 {
		l.samples[msg]++
	} else {
		l.samples["其它错误"]++
	}
}

func (l *errorLog) list() []errSample {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]errSample, 0, len(l.samples))
	for m, n := range l.samples {
		out = append(out, errSample{Message: m, Count: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out
}

func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	v, err := strconv.ParseFloat(s[:i], 64)
	if i == 0 || err != nil {
		return 0, fmt.Errorf("看不懂的大小 %q", s)
	}
	var mul float64 = 1
	switch strings.ToLower(strings.TrimSpace(s[i:])) {
	case "", "b":
	case "k", "kb", "kib":
		mul = 1 << 10
	case "m", "mb", "mib":
		mul = 1 << 20
	case "g", "gb", "gib":
		mul = 1 << 30
	default:
		return 0, fmt.Errorf("看不懂的大小 %q", s)
	}
	n := int64(v * mul)
	if n <= 0 {
		return 0, fmt.Errorf("大小必须大于 0：%q", s)
	}
	return n, nil
}

func human(n int64) string {
	switch {
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%dGiB", n>>30)
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%dMiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%dKiB", n>>10)
	}
	return fmt.Sprintf("%dB", n)
}

// parseWorkload 解析 "put=30,get=60,head=10"，返回每种操作的份数，按这个比例随机选。
func parseWorkload(s string) ([opCount]int, error) {
	var w [opCount]int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, vs, ok := strings.Cut(part, "=")
		if !ok {
			return w, fmt.Errorf("看不懂的负载配比 %q，应写成 put=30,get=60", part)
		}
		weight, err := strconv.Atoi(strings.TrimSpace(vs))
		if err != nil || weight < 0 {
			return w, fmt.Errorf("看不懂的负载配比 %q，应写成 put=30,get=60", part)
		}
		found := false
		for k, n := range opNames {
			if strings.TrimSpace(name) == n {
				w[k] += weight
				found = true
			}
		}
		if !found {
			return w, fmt.Errorf("不认识的操作 %q，可用：put、get、head", name)
		}
	}
	if w == [opCount]int{} {
		return w, errors.New("负载配比不能全是 0")
	}
	return w, nil
}

func workloadString(w [opCount]int) string {
	parts := make([]string, 0, opCount)
	for k, n := range opNames {
		parts = append(parts, fmt.Sprintf("%s=%d", n, w[k]))
	}
	return strings.Join(parts, ",")
}

type config struct {
	endpoints   []string
	accessKey   string
	secretKey   string
	adminAddr   string
	adminUser   string
	adminPass   string
	bucket      string
	duration    time.Duration
	concurrency int
	workload    [opCount]int
	size        int64
	multipart   bool
	partSize    int64
	maxObjects  int
	reportEvery time.Duration
	keep        bool
	keepKey     bool
	jsonPath    string
	reqTimeout  time.Duration
	runID       string
	purgeOnly   bool
	verifyFile  string // -verify：只按这份清单核对
	saveList    string // -save-list：结束后把对象清单写到这儿
}

// benchKey 认历次压测留下的对象名：时间戳/协程编号/序号。
var benchKey = regexp.MustCompile(`^\d{8}-\d{6}/`)

type opResult struct {
	Name      string  `json:"name"`
	Count     int64   `json:"count"`
	OpsPerSec float64 `json:"opsPerSec"`
	MiBPerSec float64 `json:"mibPerSec"`
	Errors    int64   `json:"errors"`
	AvgMs     float64 `json:"avgMs"`
	MinMs     float64 `json:"minMs"`
	P50Ms     float64 `json:"p50Ms"`
	P90Ms     float64 `json:"p90Ms"`
	P99Ms     float64 `json:"p99Ms"`
	P999Ms    float64 `json:"p999Ms"`
	MaxMs     float64 `json:"maxMs"`
}

type errSample struct {
	Message string `json:"message"`
	Count   int64  `json:"count"`
}

type result struct {
	StartedAt    time.Time   `json:"startedAt"`
	Endpoints    []string    `json:"endpoints"`
	DurationSec  float64     `json:"durationSec"`
	Concurrency  int         `json:"concurrency"`
	ObjectSize   int64       `json:"objectSize"`
	Workload     string      `json:"workload"`
	Multipart    bool        `json:"multipart"`
	MaxObjects   int         `json:"maxObjects"`
	Objects      int         `json:"objects"`
	TotalOps     int64       `json:"totalOps"`
	TotalErrors  int64       `json:"totalErrors"`
	OpsPerSec    float64     `json:"opsPerSec"`
	MiBPerSec    float64     `json:"mibPerSec"`
	Ops          []opResult  `json:"ops"`
	ErrorSamples []errSample `json:"errorSamples"`
}

func main() {
	var (
		endpointS   = flag.String("endpoints", "http://127.0.0.1:9000", "数据口地址，多个用逗号隔开，并发协程轮着用")
		accessKey   = flag.String("access-key", "", "访问密钥编号（不给就用管理口账号临时建一把）")
		secretKey   = flag.String("secret-key", "", "访问密钥密文")
		adminAddr   = flag.String("admin-endpoint", "", "管理口地址，用来登录后建密钥和桶，如 http://127.0.0.1:9001")
		adminUser   = flag.String("admin-user", "admin", "管理口用户名")
		adminPass   = flag.String("password", os.Getenv("ARKOS_BENCH_PASSWORD"), "管理口密码（也可以用环境变量 ARKOS_BENCH_PASSWORD）")
		bucket      = flag.String("bucket", "arkos-bench", "测试用的桶，不存在就建")
		duration    = flag.Duration("duration", 30*time.Second, "压测时长")
		concurrency = flag.Int("concurrency", 16, "并发数（同时发请求的协程）")
		workloadS   = flag.String("workload", "put=30,get=60,head=10", "操作配比，如 put=30,get=60,head=10")
		sizeS       = flag.String("size", "1MiB", "上传对象的大小，如 1KiB、1MiB、64MiB")
		multipart   = flag.Bool("multipart", false, "上传走分片上传（否则整个对象一次请求传完）")
		partSizeS   = flag.String("part-size", "8MiB", "分片上传时每片的大小")
		maxObjects  = flag.Int("max-objects", 0, "最多保留多少个对象，满了之后上传改成下载（0 不限）")
		reportEvery = flag.Duration("report", 5*time.Second, "每隔多久汇报一次进度，0 不汇报")
		keep        = flag.Bool("keep", false, "结束后不删除测试对象")
		keepKey     = flag.Bool("keep-key", false, "结束后不删除临时建的密钥")
		jsonPath    = flag.String("json", "", "把结果写成 JSON 到这个文件")
		reqTimeout  = flag.Duration("timeout", 2*time.Minute, "单个请求的超时")
		verifyList  = flag.String("verify", "", "只做核对：按这个文件里的清单把每个对象下载回来比对内容，之后退出")
		saveList    = flag.String("save-list", "", "压测结束后把上传成功的对象名和校验值写进这个文件（要配 -keep），之后用 -verify 核对")
		purge       = flag.Bool("purge", false, "只做清理：删掉测试桶里历次压测留下的对象（对象名是 时间戳/… 的）后退出")
	)
	flag.Parse()

	cfg := &config{
		accessKey: *accessKey, secretKey: *secretKey,
		adminAddr: strings.TrimRight(*adminAddr, "/"), adminUser: *adminUser, adminPass: *adminPass,
		bucket: *bucket, duration: *duration, concurrency: *concurrency,
		multipart: *multipart, maxObjects: *maxObjects, reportEvery: *reportEvery,
		keep: *keep, keepKey: *keepKey, jsonPath: *jsonPath, reqTimeout: *reqTimeout,
		purgeOnly:  *purge,
		verifyFile: *verifyList, saveList: *saveList,
		runID: time.Now().Format("20060102-150405"),
	}
	var err error
	for _, ep := range strings.Split(*endpointS, ",") {
		if ep = strings.TrimSpace(ep); ep != "" {
			cfg.endpoints = append(cfg.endpoints, ep)
		}
	}
	if len(cfg.endpoints) == 0 {
		fail(errors.New("至少给一个数据口地址"))
	}
	if cfg.concurrency < 1 {
		fail(errors.New("并发数至少是 1"))
	}
	if cfg.duration < time.Second {
		fail(errors.New("时长至少 1 秒"))
	}
	if cfg.size, err = parseSize(*sizeS); err != nil {
		fail(err)
	}
	if cfg.partSize, err = parseSize(*partSizeS); err != nil {
		fail(err)
	}
	if cfg.workload, err = parseWorkload(*workloadS); err != nil {
		fail(err)
	}
	if (cfg.accessKey == "") != (cfg.secretKey == "") {
		fail(errors.New("访问密钥编号和密文要一起给"))
	}
	if cfg.accessKey == "" && (cfg.adminAddr == "" || cfg.adminPass == "") {
		fail(errors.New("不给密钥时需要 -admin-endpoint 和管理口密码（-password 或环境变量 ARKOS_BENCH_PASSWORD）"))
	}
	if err := cfg.run(); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "arkos-bench:", err)
	os.Exit(1)
}

// newTransport 给压测用的连接池：不读环境变量里的代理，空闲连接留够并发数。
func newTransport(concurrency int) *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		MaxIdleConns:          0,
		MaxIdleConnsPerHost:   concurrency + 4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		WriteBufferSize:       64 << 10,
		ReadBufferSize:        64 << 10,
	}
}

// newDataClient 建一个对数据口发请求的客户端。开启分片上传时，把阈值定在对象大小上，上传就都走分片。
func (cfg *config) newDataClient(hc *http.Client, ep, ak, sk string) (*arkos.Client, error) {
	threshold := int64(math.MaxInt64)
	if cfg.multipart {
		threshold = cfg.size
	}
	c, err := arkos.New(ep, ak, sk, arkos.Options{HTTPClient: hc, MultipartThreshold: threshold, PartSize: cfg.partSize})
	if err != nil {
		return nil, fmt.Errorf("数据口地址 %s 不合法: %w", ep, err)
	}
	return c, nil
}

func (cfg *config) run() error {
	hc := &http.Client{Transport: newTransport(cfg.concurrency), Timeout: 0}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	clients := make([]*arkos.Client, len(cfg.endpoints))
	ak, sk := cfg.accessKey, cfg.secretKey
	if ak == "" {
		admin, err := arkos.New("", "", "", arkos.Options{HTTPClient: hc, AdminEndpoint: cfg.adminAddr, AdminUser: cfg.adminUser, AdminPassword: cfg.adminPass})
		if err != nil {
			return err
		}
		// 桶不存在时建桶加密钥一步完成；桶已经存在就只建密钥。
		req := arkos.CreateKeyRequest{
			Name:   "arkos-bench-" + cfg.runID,
			Grants: []arkos.Grant{{Bucket: cfg.bucket, Prefix: "", Perm: "readwrite"}},
		}
		key, err := admin.CreateBucketWithKey(ctx, cfg.bucket, req.Name, "readwrite", false, 0, 0)
		if err != nil {
			key, err = admin.CreateKey(ctx, req)
		}
		if err != nil {
			return fmt.Errorf("建临时密钥失败: %w", err)
		}
		ak, sk = key.AccessKey, key.SecretKey
		if !cfg.keepKey {
			defer func() {
				dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				_ = admin.DeleteKey(dctx, key.AccessKey)
				cancel()
			}()
		}
	}
	for i, ep := range cfg.endpoints {
		c, err := cfg.newDataClient(hc, ep, ak, sk)
		if err != nil {
			return err
		}
		clients[i] = c
	}
	if cfg.purgeOnly {
		return cfg.purge(ctx, clients[0])
	}
	if cfg.verifyFile != "" {
		return cfg.verify(ctx, clients, cfg.verifyFile)
	}

	pool := &keyPool{max: cfg.maxObjects}
	elog := &errorLog{}
	kind := "一次请求传完"
	if cfg.multipart {
		kind = "分片上传，每片 " + human(cfg.partSize)
	}
	fmt.Printf("节点 %d 个：%s\n", len(clients), strings.Join(cfg.endpoints, ", "))
	fmt.Printf("桶 %s，时长 %s，并发 %d，对象 %s（%s），负载 %s\n",
		cfg.bucket, cfg.duration, cfg.concurrency, human(cfg.size), kind, workloadString(cfg.workload))

	// 预热：先放一批对象进去，做下载的那部分协程才取得到对象名。几个协程一起传，免得预热本身拖很久。
	if cfg.workload[opGet] > 0 || cfg.workload[opHead] > 0 {
		seed := cfg.concurrency * 4
		if cfg.maxObjects > 0 && cfg.maxObjects < seed {
			seed = cfg.maxObjects
		}
		par := min(cfg.concurrency, 16)
		var swg sync.WaitGroup
		errs := make(chan error, par)
		for i := 0; i < par; i++ {
			// 预热的对象名用 900 以后的编号，不和正式压测的对象名撞。
			w := &worker{cfg: cfg, c: clients[i%len(clients)], pool: pool, id: 900 + i}
			w.prepare()
			per := seed / par
			if i < seed%par {
				per++
			}
			swg.Add(1)
			go func() {
				defer swg.Done()
				for j := 0; j < per && ctx.Err() == nil; j++ {
					if err := w.put(ctx); err != nil {
						errs <- err
						return
					}
				}
			}()
		}
		swg.Wait()
		close(errs)
		if err := <-errs; err != nil {
			return fmt.Errorf("预热上传失败: %w", err)
		}
	}

	workers := make([]*worker, cfg.concurrency)
	var wg sync.WaitGroup
	runCtx, cancel := context.WithTimeout(ctx, cfg.duration)
	defer cancel()
	start := time.Now()
	for i := range workers {
		w := &worker{cfg: cfg, c: clients[i%len(clients)], pool: pool, elog: elog, id: i}
		w.prepare()
		w.r = mrand.New(mrand.NewSource(start.UnixNano() + int64(i)))
		workers[i] = w
		wg.Add(1)
		go func() { defer wg.Done(); w.loop(runCtx) }()
	}
	done := make(chan struct{})
	if cfg.reportEvery > 0 {
		go cfg.reportLoop(start, done, workers)
	}
	wg.Wait()
	cancel()
	close(done)
	elapsed := time.Since(start)

	keys := pool.snapshot()
	res := cfg.summarize(start, elapsed, workers, len(keys))
	res.ErrorSamples = elog.list()
	printResult(res)
	if cfg.jsonPath != "" {
		b, err := json.MarshalIndent(res, "", "  ")
		if err == nil {
			err = os.WriteFile(cfg.jsonPath, b, 0o644)
		}
		if err != nil {
			return fmt.Errorf("写结果文件失败: %w", err)
		}
	}
	if cfg.saveList != "" {
		if err := os.WriteFile(cfg.saveList, []byte(pool.manifest()), 0o644); err != nil {
			return fmt.Errorf("写对象清单失败: %w", err)
		}
	}

	if !cfg.keep && len(keys) > 0 {
		fmt.Printf("正在清理 %d 个测试对象…\n", len(keys))
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Minute)
		batch := 500
		for i := 0; i < len(keys) && cctx.Err() == nil; i += batch {
			end := min(i+batch, len(keys))
			if err := clients[(i/batch)%len(clients)].DeleteObjects(cctx, cfg.bucket, keys[i:end]); err != nil {
				fmt.Fprintln(os.Stderr, "清理对象时出错:", err)
				break
			}
		}
		ccancel()
	}
	return nil
}

// verify 按 -save-list 写下的清单把每个对象下载回来，比大小、比内容：上传时拿到的校验值就是内容的
// MD5（分片上传的校验值带「-」，只比大小）。几个协程一起做，轮着用各个节点。
func (cfg *config) verify(ctx context.Context, clients []*arkos.Client, file string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("读对象清单失败: %w", err)
	}
	type entry struct{ key, etag string }
	var list []entry
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if key, etag, ok := strings.Cut(line, "\t"); ok && key != "" {
			list = append(list, entry{key, strings.Trim(etag, `"`)})
		}
	}
	if len(list) == 0 {
		return errors.New("对象清单是空的")
	}
	var bad, checked atomic.Int64
	var mu sync.Mutex
	var samples []string
	work := make(chan entry)
	par := min(cfg.concurrency, 16)
	var wg sync.WaitGroup
	for i := 0; i < par; i++ {
		wg.Add(1)
		go func(c *arkos.Client) {
			defer wg.Done()
			buf := make([]byte, 64<<10)
			for e := range work {
				opCtx, cancel := context.WithTimeout(ctx, cfg.reqTimeout)
				body, info, err := c.Get(opCtx, cfg.bucket, e.key)
				var why string
				if err != nil {
					why = err.Error()
				} else {
					h := md5.New()
					n, rerr := io.CopyBuffer(h, body, buf)
					body.Close()
					switch {
					case rerr != nil:
						why = rerr.Error()
					case n != info.Size:
						why = fmt.Sprintf("读到 %d 字节，应该是 %d 字节", n, info.Size)
					case !strings.Contains(e.etag, "-") && hex.EncodeToString(h.Sum(nil)) != e.etag:
						why = fmt.Sprintf("内容对不上（校验值 %s，读出来是 %x）", e.etag, h.Sum(nil))
					}
				}
				cancel()
				checked.Add(1)
				if why != "" {
					bad.Add(1)
					mu.Lock()
					if len(samples) < 20 {
						samples = append(samples, e.key+"："+why)
					}
					mu.Unlock()
				}
			}
		}(clients[i%len(clients)])
	}
	for i := range list {
		work <- list[i]
	}
	close(work)
	wg.Wait()
	for _, s := range samples {
		fmt.Println("不对：", s)
	}
	fmt.Printf("核对 %d 个对象：一致 %d，不对 %d\n", len(list), len(list)-int(bad.Load()), bad.Load())
	if bad.Load() > 0 {
		return fmt.Errorf("%d 个对象核对不过", bad.Load())
	}
	return nil
}

// purge 删掉测试桶里历次压测留下的对象（上次跑到一半中断时没清掉的那些）。
func (cfg *config) purge(ctx context.Context, c *arkos.Client) error {
	objs, err := c.List(ctx, cfg.bucket, "")
	if err != nil {
		return err
	}
	var keys []string
	for _, o := range objs {
		if benchKey.MatchString(o.Key) {
			keys = append(keys, o.Key)
		}
	}
	for i := 0; i < len(keys); i += 1000 {
		if err := c.DeleteObjects(ctx, cfg.bucket, keys[i:min(i+1000, len(keys))]); err != nil {
			return err
		}
	}
	fmt.Printf("已删除 %d 个测试对象\n", len(keys))
	return nil
}

type worker struct {
	cfg   *config
	id    int
	c     *arkos.Client
	r     *mrand.Rand
	pool  *keyPool
	elog  *errorLog
	cnt   counters
	lat   [opCount][]time.Duration
	buf   []byte
	drain []byte
	seq   uint64
}

func (w *worker) prepare() {
	w.buf = make([]byte, w.cfg.size)
	_, _ = mrand.Read(w.buf)
	w.drain = make([]byte, 64<<10)
}

// nextKey 生成一个新的对象名；stamp 让这一份内容跟别的不一样——块是按内容哈希去重的，
// 每次上传的内容都一样的话，走的就全是「内容已存在」的捷径，测不到真实写路径。
func (w *worker) nextKey() string {
	w.seq++
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], w.seq^uint64(w.id)<<56)
	n := min(len(w.buf), 8)
	copy(w.buf[:n], b[:n])
	return fmt.Sprintf("%s/w%03d/%012x", w.cfg.runID, w.id, w.seq)
}

func (w *worker) put(ctx context.Context) error {
	key := w.nextKey()
	info, err := w.c.Put(ctx, w.cfg.bucket, key, w.buf)
	if err != nil {
		return err
	}
	w.pool.add(key, info.ETag)
	return nil
}

// do 做一次操作。skipped 表示这次什么都没做（还没有可读的对象），不计入统计。
func (w *worker) do(ctx context.Context, kind opKind) (n int64, skipped bool, err error) {
	opCtx, cancel := context.WithTimeout(ctx, w.cfg.reqTimeout)
	defer cancel()
	switch kind {
	case opPut:
		key := w.nextKey()
		info, err := w.c.Put(opCtx, w.cfg.bucket, key, w.buf)
		if err != nil {
			return 0, false, err
		}
		w.pool.add(key, info.ETag)
		return int64(len(w.buf)), false, nil
	case opGet:
		key, ok := w.pool.pick(w.r)
		if !ok {
			return 0, true, nil
		}
		body, info, err := w.c.Get(opCtx, w.cfg.bucket, key)
		if err != nil {
			return 0, false, err
		}
		n, err := io.CopyBuffer(io.Discard, body, w.drain)
		body.Close()
		if err != nil {
			return 0, false, err
		}
		if info.Size >= 0 && n != info.Size {
			return 0, false, fmt.Errorf("%s：读到 %d 字节，应该是 %d 字节", key, n, info.Size)
		}
		return n, false, nil
	default:
		key, ok := w.pool.pick(w.r)
		if !ok {
			return 0, true, nil
		}
		if _, err := w.c.Head(opCtx, w.cfg.bucket, key); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}
}

func (w *worker) choose(total int) opKind {
	n := w.r.Intn(total)
	for k, weight := range w.cfg.workload {
		if n < weight {
			return opKind(k)
		}
		n -= weight
	}
	return opGet
}

func (w *worker) loop(ctx context.Context) {
	total := 0
	for _, n := range w.cfg.workload {
		total += n
	}
	for ctx.Err() == nil {
		kind := w.choose(total)
		// 对象数到了上限就不再上传，改成下载。
		if kind == opPut && !w.pool.hasRoom() {
			kind = opGet
		}
		start := time.Now()
		n, skipped, err := w.do(ctx, kind)
		if skipped {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err != nil {
			// 停表之后被掐断的请求不算错误。
			if ctx.Err() == nil {
				w.cnt.errs[kind].Add(1)
				w.elog.add(err)
			}
			continue
		}
		w.cnt.ops[kind].Add(1)
		w.cnt.bytes[kind].Add(n)
		w.lat[kind] = append(w.lat[kind], time.Since(start))
	}
}

func (cfg *config) reportLoop(start time.Time, done <-chan struct{}, ws []*worker) {
	t := time.NewTicker(cfg.reportEvery)
	defer t.Stop()
	var lastOps, lastBytes int64
	last := start
	for {
		select {
		case <-done:
			return
		case now := <-t.C:
			var ops, bytes, errs int64
			for _, w := range ws {
				for k := range opNames {
					ops += w.cnt.ops[k].Load()
					bytes += w.cnt.bytes[k].Load()
					errs += w.cnt.errs[k].Load()
				}
			}
			secs := now.Sub(last).Seconds()
			fmt.Printf("[%4.0fs] %7.0f ops/s  %8.1f MiB/s  错误 %d  累计 %d 次\n",
				now.Sub(start).Seconds(), float64(ops-lastOps)/secs, float64(bytes-lastBytes)/(1<<20)/secs, errs, ops)
			lastOps, lastBytes, last = ops, bytes, now
		}
	}
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	return sorted[min(max(i, 0), len(sorted)-1)]
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (cfg *config) summarize(start time.Time, elapsed time.Duration, ws []*worker, objects int) result {
	res := result{
		StartedAt: start, Endpoints: cfg.endpoints, DurationSec: elapsed.Seconds(), Concurrency: cfg.concurrency,
		ObjectSize: cfg.size, Workload: workloadString(cfg.workload), Multipart: cfg.multipart,
		MaxObjects: cfg.maxObjects, Objects: objects,
	}
	for k, name := range opNames {
		var o opResult
		var lats []time.Duration
		var sum time.Duration
		o.Name = name
		for _, w := range ws {
			o.Count += w.cnt.ops[k].Load()
			o.Errors += w.cnt.errs[k].Load()
			lats = append(lats, w.lat[k]...)
		}
		if o.Count > 0 {
			for _, d := range lats {
				sum += d
			}
			o.AvgMs = ms(sum) / float64(len(lats))
			sort.Slice(lats, func(i, j int) bool { return lats[i] < lats[j] })
			o.MinMs, o.P50Ms, o.P90Ms = ms(lats[0]), ms(percentile(lats, 50)), ms(percentile(lats, 90))
			o.P99Ms, o.P999Ms, o.MaxMs = ms(percentile(lats, 99)), ms(percentile(lats, 99.9)), ms(lats[len(lats)-1])
			o.OpsPerSec = float64(o.Count) / elapsed.Seconds()
			o.MiBPerSec = float64(o.Count) * float64(cfg.size) / (1 << 20) / elapsed.Seconds()
		}
		res.Ops = append(res.Ops, o)
		res.TotalOps += o.Count
		res.TotalErrors += o.Errors
		res.OpsPerSec += o.OpsPerSec
		res.MiBPerSec += o.MiBPerSec
	}
	return res
}

func printResult(res result) {
	fmt.Println()
	fmt.Printf("== 结果 ==  %.1f 秒，对象 %d 个，共 %d 次操作，错误 %d 次，合计 %.0f ops/s、%.1f MiB/s\n",
		res.DurationSec, res.Objects, res.TotalOps, res.TotalErrors, res.OpsPerSec, res.MiBPerSec)
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "操作\t次数\tops/s\tMiB/s\t错误\t最小\t平均\tp50\tp90\tp99\tp99.9\t最大\t")
	for _, o := range res.Ops {
		fmt.Fprintf(tw, "%s\t%d\t%.0f\t%.1f\t%d\t%.2f\t%.2f\t%.2f\t%.2f\t%.2f\t%.2f\t%.2f\t\n",
			o.Name, o.Count, o.OpsPerSec, o.MiBPerSec, o.Errors,
			o.MinMs, o.AvgMs, o.P50Ms, o.P90Ms, o.P99Ms, o.P999Ms, o.MaxMs)
	}
	fmt.Fprintln(tw, "（延迟单位：毫秒）")
	tw.Flush()
	for _, e := range res.ErrorSamples {
		fmt.Printf("错误 ×%d：%s\n", e.Count, e.Message)
	}
}
