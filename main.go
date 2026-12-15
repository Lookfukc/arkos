// arkos 是单机 S3 兼容对象存储：一个进程、一个数据目录、两个监听。
// 数据口只讲 S3 协议，管理口提供控制台页面与管理接口，两个口互不暴露。
package main

import (
	"context"
	"fmt"
	"io"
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

	"arkos/internal/admin"
	"arkos/internal/config"
	"arkos/internal/console"
	"arkos/internal/logging"
	"arkos/internal/s3"
	"arkos/internal/store"
)

// version 是版本号。构建时可以用 -ldflags "-X main.version=..." 覆盖，Dockerfile 里就是这样做的。
var version = "0.1.0"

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
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "arkos:", err)
		os.Exit(1)
	}
}

// app 是装配好的 arkos：两个口各自的处理函数，加上启动时要知道的几件事。
type app struct {
	data         http.Handler // S3 数据口：/healthz 加 S3 接口
	console      http.Handler // 管理口：控制台页面加 /api/v1 管理接口
	password     string       // 首次启动时生成的初始密码，只该在启动日志里打印一次；为空表示没有新生成
	consoleReady bool         // 控制台页面是否构建进了二进制
	stop         func()       // 停掉后台清理并关库
}

// newApp 打开数据目录，把两个口各自的处理函数装出来。
// 管理接口只挂在管理口上，数据口上只有 /healthz 和 S3——两个口分开的意义全在这里。
func newApp(ctx context.Context, cfg *config.Config, version string, log *slog.Logger) (*app, error) {
	peers := make([]store.Peer, 0, len(cfg.Peers))
	for _, p := range cfg.Peers {
		peers = append(peers, store.Peer{ID: p.Name, Addr: p.Addr})
	}
	e, err := store.Open(cfg.DataDir, store.Options{
		NodeID:    cfg.NodeID,
		Listen:    cfg.InternalAddr,
		Advertise: cfg.AdvertiseAddr,
		Secret:    cfg.ClusterSecret,
		Peers:     peers,
		Join:      cfg.Join,
		Replicas:  cfg.Replicas,
		Version:   version,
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
	password, err := adm.Bootstrap(ctx)
	if err != nil {
		return fail(fmt.Errorf("创建首个管理员失败: %w", err))
	}

	data := s3.New(e, cfg.Region, cfg.CORSOrigins, log)
	// 控制台的分享链接用这个内部身份签名：它只能签预签名链接，做不了别的。
	ak, sk := adm.PresignIdentity()
	data.SetPresignKey(ak, sk)
	// 分片上传完成后要把对象的完整地址告诉客户端：数据口在反向代理后面时，按对外地址给。
	data.SetPublicURL(cfg.PublicURL, cfg.TrustProxy)

	// 后台任务（心跳、补副本、清垃圾、过期的会话和旧日志）跟着 ctx 走；退出时先等它停下，再关库。
	hctx, stopHousekeeping := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Run(hctx)
	}()

	health := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	s3m := http.NewServeMux()
	s3m.Handle("/healthz", health)
	s3m.Handle("/", data)

	mgmt := http.NewServeMux()
	mgmt.Handle("/", adm.Routes(console.Handler()))

	return &app{
		data:         s3m,
		console:      mgmt,
		password:     password,
		consoleReady: console.Ready(),
		stop:         func() { stopHousekeeping(); <-done; _ = e.Close() },
	}, nil
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := logging.New(cfg.LogLevel, cfg.LogFormat)
	slog.SetDefault(log)
	gin.SetMode(gin.ReleaseMode)

	a, err := newApp(context.Background(), cfg, version, log)
	if err != nil {
		return err
	}
	defer a.stop()

	printStartup(log, os.Stdout, strings.EqualFold(cfg.LogFormat, "json"), newStartupInfo(cfg, version, a.consoleReady))
	if a.password != "" {
		log.Warn("已创建首个管理员，初始密码只在这一次启动日志里显示，请登录后立即修改",
			"user", cfg.AdminUser, "password", a.password)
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
	return serve(log, ls...)
}

// docsURL 是仓库地址，启动时打出来给运维看。
const docsURL = "https://gitee.com/xie-fanlei/arkos"

// startupInfo 是启动时打印给运维看的几项：服务刚起来时最先要找的就是这些。
type startupInfo struct {
	version     string
	goVersion   string
	apiURL      string // S3 数据口的对外地址
	consoleURL  string // 管理口的地址
	consoleNote string // 管理口的可达性说明，可以为空
	dataDir     string
	region      string
}

// newStartupInfo 按配置算出要打印的内容。
// 地址是按监听地址推出来的：宿主机把端口映射成多少，程序自己不知道，以 docker run / compose 里的为准。
// 设了 ARKOS_PUBLIC_URL 就显示它，那也是预签名链接开头的地址。
func newStartupInfo(cfg *config.Config, version string, consoleReady bool) startupInfo {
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
	}
	switch {
	case !consoleReady:
		info.consoleNote = "控制台页面没有构建进来，只有管理接口"
	case isLoopback(listenHost(cfg.ConsoleAddress)):
		info.consoleNote = "只监听本机，别的机器连不上：走 SSH 隧道或反向代理，在容器里要改成监听 :9001"
	}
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

// listenHost 取出监听地址里的主机部分；不是「主机:端口」的写法返回空串。
func listenHost(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	return host
}

func isWildcard(host string) bool {
	return host == "" || net.ParseIP(host).IsUnspecified()
}

func isLoopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// printStartup 打印启动信息。text 格式打一块纯文本；json 格式下每一行都得能被解析，
// 同样的内容并进一条日志。
func printStartup(log *slog.Logger, w io.Writer, jsonFormat bool, info startupInfo) {
	attrs := []any{
		"version", info.version, "go", info.goVersion,
		"api", info.apiURL, "console", info.consoleURL,
		"data", info.dataDir, "region", info.region, "docs", docsURL,
	}
	if jsonFormat {
		if info.consoleNote != "" {
			attrs = append(attrs, "consoleNote", info.consoleNote)
		}
		log.Info("arkos 启动", attrs...)
		return
	}
	console := info.consoleURL
	if info.consoleNote != "" {
		console += "（" + info.consoleNote + "）"
	}
	fmt.Fprintf(w, "arkos %s (%s)\n\n", info.version, info.goVersion)
	for _, row := range [][2]string{
		{"S3 接口", info.apiURL},
		{"控制台", console},
		{"文档", docsURL + "  （图文指南在 docs/guide.md）"},
		{"数据目录", info.dataDir},
		{"区域", info.region},
	} {
		fmt.Fprintf(w, "%s%s\n", padLabel(row[0]), row[1])
	}
	fmt.Fprintln(w)
}

// padLabel 把标签补到固定的显示宽度，让后面几行的值对齐。
// 中文在终端里占两格，按字符数补空格会对不齐，所以按显示宽度算。
func padLabel(label string) string {
	const width = 10
	n := 0
	for _, r := range label {
		if r > 0x2e7f { // 中文、日文、韩文的文字都从这个码位往上
			n += 2
		} else {
			n++
		}
	}
	return label + ":" + strings.Repeat(" ", width-n)
}

type listener struct {
	name    string
	addr    string
	handler http.Handler
}

// serve 启动全部监听，阻塞到收到 SIGINT / SIGTERM，再逐个优雅退出。
func serve(log *slog.Logger, ls ...listener) error {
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

	select {
	case err := <-errCh:
		shutdown(log, svrs)
		return err
	case <-ctx.Done():
		log.Info("收到退出信号，正在关闭")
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
