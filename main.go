// arkos 是 S3 兼容对象存储：一个进程、一个数据目录、两个监听；单个节点能用，几个节点也能组成集群。
// 数据口只讲 S3 协议，管理口提供控制台页面与管理接口，两个口互不暴露。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	// 把时区数据库编进二进制：运行镜像里没有 /usr/share/zoneinfo，设了 TZ 也要能按本地时区记日志。
	_ "time/tzdata"

	// 性能分析接口的处理器注册在 http.DefaultServeMux 上，设了 ARKOS_PPROF_ADDR 才会对外监听。
	_ "net/http/pprof"

	"github.com/gin-gonic/gin"

	"github.com/Lookfukc/arkos/internal/admin"
	"github.com/Lookfukc/arkos/internal/config"
	"github.com/Lookfukc/arkos/internal/console"
	"github.com/Lookfukc/arkos/internal/logging"
	"github.com/Lookfukc/arkos/internal/metrics"
	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/s3"
	"github.com/Lookfukc/arkos/internal/store"
)

// version 是版本号。构建时可以用 -ldflags "-X main.version=..." 覆盖，Dockerfile 里就是这样做的。
var version = "0.2.1"

func main() {
	// 子命令：镜像里除了 arkos 没有别的程序，探活、看版本这些事只能让它自己来做。
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			var arg string
			if len(os.Args) > 2 {
				arg = os.Args[2]
			}
			os.Exit(healthcheck(arg))
		case "version":
			fmt.Println("arkos", version)
			return
		default:
			fmt.Fprintln(os.Stderr, "用法: arkos [healthcheck [监听地址] | version]")
			os.Exit(2)
		}
	}
	os.Exit(run())
}

// bootstrapAdmin 等到根分区能读了，再建首个管理员（attempt 就是「试一次」）。
//
// 整个集群一起重启的时候，头几十秒里根分区可能还没有主节点，或者本机还在回放日志、读超时。这不是配置错了，
// 进程不该退出（三节点实机重启时见过一台因此「异常退出」）：两个口都还没开始监听，外面看到的只是「还没起来」，
// 在这里等着就好。配置不合法这类错误照旧马上报出来。
func bootstrapAdmin(ctx context.Context, log *slog.Logger, attempt func(context.Context) (string, error)) (string, error) {
	const (
		firstWait, maxWait = 250 * time.Millisecond, 2 * time.Second
		reportEvery        = 10 * time.Second
	)
	wait, waited, reported := firstWait, time.Duration(0), time.Time{}
	for {
		password, err := attempt(ctx)
		if err == nil {
			if waited > 0 {
				log.Info("根分区能读了，接着启动", "waited", waited.Round(time.Millisecond).String())
			}
			return password, nil
		}
		if ctx.Err() != nil || !stillStarting(err) {
			return "", err
		}
		if time.Since(reported) >= reportEvery {
			log.Warn("根分区现在读不了，等它选出主节点", "err", err, "waited", waited.Round(time.Second).String())
			reported = time.Now()
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", err
		case <-timer.C:
		}
		waited += wait
		wait = min(2*wait, maxWait)
	}
}

// stillStarting 说明这个错误是不是「集群还没起来」：没有主节点、主节点联系不上、等它等超时了。
func stillStarting(err error) bool {
	return errors.Is(err, model.ErrNotReady) || errors.Is(err, model.ErrUnavailable) || errors.Is(err, context.DeadlineExceeded)
}

// app 是装配好的 arkos：两个口各自的处理函数，加上启动时要知道的几件事。
type app struct {
	data         http.Handler    // S3 数据口：/healthz 加 S3 接口
	console      http.Handler    // 管理口：控制台页面加 /api/v1 管理接口
	password     string          // 还没改掉的随机初始密码，要打到启动日志里；为空表示不用打（密码来自配置，或者已经改掉了）
	consoleReady bool            // 控制台页面是否构建进了二进制
	evicted      <-chan struct{} // 关上表示本机已经被移出集群，数据都在别的节点上了
	listening    func()          // 两个口都开始监听之后调用一次；后台任务从这时才起步
	metrics      http.Handler    // 运行指标接口（/metrics）；设了 ARKOS_METRICS_ADDRESS 才对外监听
	stop         func()          // 停掉后台清理并关库
	// housekeepingStarted 只给测试看：后台任务起步了没有。
	housekeepingStarted func() bool
}

// newApp 打开数据目录，把两个口各自的处理函数装出来。
// 管理接口只挂在管理口上，数据口上只有 /healthz、/readyz 和 S3——两个口分开的意义全在这里。
func newApp(ctx context.Context, cfg *config.Config, version string, log *slog.Logger) (*app, error) {
	peers := make([]store.Peer, 0, len(cfg.Peers))
	for _, p := range cfg.Peers {
		peers = append(peers, store.Peer{ID: p.Name, Addr: p.Addr})
	}
	e, err := store.Open(cfg.DataDir, store.Options{
		NodeID:         cfg.NodeID,
		Listen:         cfg.InternalAddr,
		Advertise:      cfg.AdvertiseAddr,
		Secret:         cfg.ClusterSecret,
		Peers:          peers,
		Join:           cfg.Join,
		Replicas:       cfg.Replicas,
		Version:        version,
		MemTableBytes:  int64(cfg.EngineMemTableMB) << 20,
		MinFreePercent: cfg.MinFreePercent,
	}, log)
	if err != nil {
		return nil, fmt.Errorf("打开数据目录 %s 失败: %w", cfg.DataDir, err)
	}
	fail := func(err error) (*app, error) {
		_ = e.Close()
		return nil, err
	}
	gin.SetMode(gin.ReleaseMode)

	adm, err := admin.New(ctx, cfg, e, version, log)
	if err != nil {
		return fail(fmt.Errorf("初始化管理口失败: %w", err))
	}
	password, err := bootstrapAdmin(ctx, log, func(ctx context.Context) (string, error) {
		password, _, err := adm.Bootstrap(ctx)
		return password, err
	})
	if err != nil {
		return fail(fmt.Errorf("创建首个管理员失败: %w", err))
	}

	data := s3.New(e, cfg.Region, cfg.CORSOrigins, log)
	// 控制台的分享链接用这个内部身份签名：它只能签预签名链接，做不了别的。
	ak, sk := adm.PresignIdentity()
	data.SetPresignKey(ak, sk)
	// 分片上传完成后要把对象的完整地址告诉客户端：数据口在反向代理后面时，按对外地址给。
	data.SetPublicURL(cfg.PublicURL, cfg.TrustProxy)

	// 两个口的请求都记进同一个注册表；设了监听地址才对外提供 /metrics。
	reg := &metrics.Registry{}
	meter := metrics.NewHTTP(reg)
	data.SetMeter(meter)
	adm.SetMeter(meter)
	metrics.RegisterEngine(reg, e, version)

	// 后台任务（心跳、补副本、清垃圾、过期的会话和旧日志）跟着 ctx 走；退出时先等它停下，再关库。
	// 不在这儿起步：两个口都开始监听了才起步（见 listening）。
	hctx, stopHousekeeping := context.WithCancel(ctx)
	done := make(chan struct{})
	launched := make(chan struct{})
	startHousekeeping := func() {
		select {
		case <-launched:
			return // 只起步一次
		default:
		}
		close(launched)
		go func() {
			defer close(done)
			e.Run(hctx)
		}()
	}

	health := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	// 就绪检查和存活检查分开：进程起来了 /healthz 就通；集群能对外服务了（选出了主节点、本机追上了日志）/readyz 才通。
	ready := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.Ready(r.Context()) {
			_, _ = w.Write([]byte("ok\n"))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("not ready\n"))
	})
	s3m := http.NewServeMux()
	s3m.Handle("/healthz", health)
	s3m.Handle("/readyz", ready)
	s3m.Handle("/", data)

	mgmt := http.NewServeMux()
	mgmt.Handle("/", adm.Routes(console.Handler()))

	return &app{
		data:         s3m,
		console:      mgmt,
		password:     password,
		consoleReady: console.Ready(),
		evicted:      e.Removed(),
		// 心跳一发出去，别的节点就把这台当成在线、把请求转过来；口还没监听的话它们只会连不上。
		// 所以后台任务等两个口都监听了才起步。
		listening: startHousekeeping,
		metrics:   reg.Handler(),
		housekeepingStarted: func() bool {
			select {
			case <-launched:
				return true
			default:
				return false
			}
		},
		stop: func() {
			stopHousekeeping()
			select {
			case <-launched:
				<-done
			default:
			}
			_ = e.Close()
			// 被移出集群的节点：数据都挪到别的节点上了，退出的时候把本机的数据目录清掉。
			select {
			case <-e.Removed():
				e.Retire()
			default:
			}
		},
	}, nil
}

// run 是主流程：装配、监听，阻塞到收到退出信号。返回值是进程的退出码。
// 从日志器建起来那一刻起，所有的输出（包括出错和退出）都走日志器，一条一行，格式只有一种。
func run() int {
	cfg, err := config.Load()
	if err != nil {
		// 日志的级别和格式正是配置里的两项，这时日志器还没建起来，这一条只能直接写到标准错误。
		fmt.Fprintln(os.Stderr, "arkos:", err)
		return 1
	}
	log := logging.New(cfg.LogLevel, cfg.LogFormat)
	slog.SetDefault(log)
	gin.SetMode(gin.ReleaseMode)

	// 启动信息最先记：打开数据目录、建集群时记下的日志都排在它后面。
	logStartup(log, newStartupInfo(cfg, version))

	a, err := newApp(context.Background(), cfg, version, log)
	if err != nil {
		log.Error("arkos 异常退出", "err", err)
		return 1
	}
	defer a.stop()

	if a.password != "" {
		// 初始密码在改掉之前每次启动都打出来，错过一次也不会登不进去；几个节点打的是同一个。
		log.Info("管理员已创建，初始密码如下", "user", cfg.AdminUser, "password", a.password)
	}
	if !a.consoleReady {
		log.Warn("控制台页面没有构建进来：在 web/ 目录里执行 npm install 和 npm run build 后重新编译。管理接口不受影响。")
	}
	ls := []listener{
		{name: "S3 数据口", addr: cfg.Address, handler: a.data},
		{name: "管理口", addr: cfg.ConsoleAddress, handler: a.console},
	}
	// 性能分析接口默认不开：它能看到进程内部，只在排查性能问题时临时打开，而且不要对外暴露。
	if cfg.PprofAddr != "" {
		ls = append(ls, listener{name: "性能分析口", addr: cfg.PprofAddr, handler: http.DefaultServeMux})
	}
	if cfg.MetricsAddr != "" {
		ls = append(ls, listener{name: "指标口", addr: cfg.MetricsAddr, handler: a.metrics})
	}
	if err := serve(log, a.evicted, a.listening, ls...); err != nil {
		log.Error("arkos 异常退出", "err", err)
		return 1
	}
	return 0
}

// docsURL 是仓库地址，启动时打出来给运维看。
const docsURL = "https://github.com/Lookfukc/arkos"

// startupInfo 是启动时打印给运维看的几项：服务刚起来时最先要找的就是这些。
type startupInfo struct {
	version     string
	goVersion   string
	apiURL      string   // S3 数据口的本机地址
	apiNICs     []string // S3 数据口在本机网卡上的地址，别的机器用它们连进来；没有就是空
	consoleURL  string   // 管理口的本机地址
	consoleNICs []string // 管理口在本机网卡上的地址；没有就是空
	dataDir     string
	region      string
}

// newStartupInfo 按配置算出要打出来的内容。
// 地址是按监听地址推出来的：宿主机把端口映射成多少，程序自己不知道，以 docker run / compose 里的为准。
// 设了 ARKOS_PUBLIC_URL 就显示它，那也是预签名链接开头的地址。
func newStartupInfo(cfg *config.Config, version string) startupInfo {
	return buildStartupInfo(cfg, version, nicIPv4())
}

// buildStartupInfo 是 newStartupInfo 的主体。本机的网卡地址由调用方给，这样测试不用依赖跑测试的那台机器。
func buildStartupInfo(cfg *config.Config, version string, nics []string) startupInfo {
	info := startupInfo{
		version:    version,
		goVersion:  runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH,
		apiURL:     cfg.PublicURL,
		consoleURL: "http://" + displayAddr(cfg.ConsoleAddress),
		dataDir:    cfg.DataDir,
		region:     cfg.Region,
	}
	if info.apiURL == "" {
		info.apiURL = "http://" + displayAddr(cfg.Address)
		// 设了对外地址就只显示它；没设才把本机网卡上的地址一并列出来。
		info.apiNICs = nicURLs(cfg.Address, nics)
	}
	info.consoleNICs = nicURLs(cfg.ConsoleAddress, nics)
	return info
}

// displayAddr 把监听地址换成能直接贴进浏览器的写法：监听所有网卡时显示 127.0.0.1。
func displayAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if isWildcard(host) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port) // IPv6 字面量会自动带上方括号
}

// nicURLs 给出监听地址在本机各块网卡上的地址：监听在所有网卡上时，这些地址才都连得上。
// 只监听本机、或者只监听某一个具体的 IP 时返回空——那种情况下别的地址连不上，列出来会误导人。
func nicURLs(addr string, nics []string) []string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || len(nics) == 0 || !isWildcard(host) {
		return nil
	}
	urls := make([]string, 0, len(nics))
	for _, ip := range nics {
		urls = append(urls, "http://"+net.JoinHostPort(ip, port))
	}
	return urls
}

// maxNICAddrs 是启动信息里最多列出的网卡地址数。
// 装了虚拟机、VPN 的机器网卡很多，列全了反而找不到要用的那一个。
const maxNICAddrs = 3

// nicIPv4 列出本机网卡上的 IPv4 地址，最多 maxNICAddrs 个，系统默认路由走的那块网卡排在最前面——
// 别的机器通常就是从那里连进来的。回环地址和链路本地地址（169.254.x.x，没分到地址时系统自己配的）不要。
func nicIPv4() []string {
	var out []string
	seen := map[string]bool{}
	add := func(ip net.IP) {
		ip = ip.To4()
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || seen[ip.String()] {
			return
		}
		seen[ip.String()] = true
		out = append(out, ip.String())
	}
	// 往一个外部地址「连」一下 UDP：不会真的发包，只是让系统按默认路由选一次网卡，选中的本机地址就是最常用的那个。
	if c, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(8, 8, 8, 8), Port: 80}); err == nil {
		if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
			add(a.IP)
		}
		_ = c.Close()
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifi := range ifs {
		// 已经停用的网卡上可能还留着以前配的地址，连不上，不算。
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				add(ipn.IP)
			}
		}
	}
	if len(out) > maxNICAddrs {
		out = out[:maxNICAddrs]
	}
	return out
}

func isWildcard(host string) bool {
	return host == "" || net.ParseIP(host).IsUnspecified()
}

// logStartup 把启动信息记成四行日志，和其余日志同一个格式、同一个输出，text 和 json 两种格式下内容相同：
// 版本一行，S3 数据口、管理口的地址各一行，操作文档的地址一行。
func logStartup(log *slog.Logger, info startupInfo) {
	log.Info("arkos 启动", "version", info.version, "go", info.goVersion, "data", info.dataDir, "region", info.region)
	log.Info(addressLine("S3 数据口", info.apiURL, info.apiNICs))
	log.Info(addressLine("管理口", info.consoleURL, info.consoleNICs))
	log.Info("arkos操作文档： " + docsURL)
}

// addressLine 把一个口的地址写成一行：先是本机地址，后面接着本机各块网卡上的地址，用空格隔开。
// 名称和第一个地址之间也空一格：终端和日志窗口只把前面是空格的地址认成可以点的链接。
func addressLine(name, addr string, nics []string) string {
	return name + "： " + strings.Join(append([]string{addr}, nics...), "  ")
}

type listener struct {
	name    string
	addr    string
	handler http.Handler
}

// serve 启动全部监听，阻塞到收到 SIGINT / SIGTERM、或者本机被移出集群，再逐个优雅退出。
// listening（可以为空）在所有口都绑定之后调用一次。
func serve(log *slog.Logger, evicted <-chan struct{}, listening func(), ls ...listener) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, len(ls))
	var svrs []*http.Server
	for _, l := range ls {
		ln, err := net.Listen("tcp", l.addr)
		if err != nil {
			shutdown(log, svrs)
			return fmt.Errorf("%s监听 %s 失败: %w", l.name, l.addr, err)
		}
		srv := &http.Server{
			Handler:           l.handler,
			ReadHeaderTimeout: 30 * time.Second,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    1 << 20,
		}
		svrs = append(svrs, srv)
		log.Info("开始监听", "service", l.name, "addr", ln.Addr().String())
		go func() {
			// 不设读写超时：上传下载可能很慢，超时交给具体业务层判断。
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("%s服务异常退出: %w", l.name, err)
			}
		}()
	}

	if listening != nil {
		listening()
	}

	select {
	case err := <-errCh:
		shutdown(log, svrs)
		return err
	case <-ctx.Done():
		log.Info("收到退出信号，正在关闭")
		shutdown(log, svrs)
		return nil
	case <-evicted:
		log.Info("本机已经被移出集群：数据都在别的节点上了，进程退出")
		shutdown(log, svrs)
		return nil
	}
}

func shutdown(log *slog.Logger, svrs []*http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, s := range svrs {
		if err := s.Shutdown(ctx); err != nil {
			_ = s.Close()
			log.Warn("等待在途请求超时，已强制关闭")
		}
	}
}
