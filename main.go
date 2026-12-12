// arkos 是单机 S3 兼容对象存储：一个进程、一个数据目录、两个监听。
// 数据口只讲 S3 协议，管理口提供控制台页面与管理接口，两个口互不暴露。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	// 把时区数据库编进二进制：运行镜像里没有 /usr/share/zoneinfo，设了 TZ 也要能按本地时区记日志。
	_ "time/tzdata"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/admin"
	"gitee.com/xie-fanlei/arkos/internal/config"
	"gitee.com/xie-fanlei/arkos/internal/console"
	"gitee.com/xie-fanlei/arkos/internal/logging"
	"gitee.com/xie-fanlei/arkos/internal/s3"
	"gitee.com/xie-fanlei/arkos/internal/store"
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
	e, err := store.Open(cfg.DataDir, log)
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

	// 后台清理（过期的会话、旧日志）跟着 ctx 走；退出时先等它停下，再关库。
	hctx, stopHousekeeping := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Housekeeping(hctx)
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

	if a.password != "" {
		log.Warn("已创建首个管理员，初始密码只在这一次启动日志里显示，请登录后立即修改",
			"user", cfg.AdminUser, "password", a.password)
	}
	if !a.consoleReady {
		log.Warn("控制台页面没有构建进来：在 web/ 目录里执行 npm install 和 npm run build 后重新编译。管理接口不受影响。")
	}

	log.Info("arkos 启动", "version", version, "data", cfg.DataDir, "region", cfg.Region)
	return serve(log,
		listener{name: "S3 数据口", addr: cfg.Address, handler: a.data},
		listener{name: "管理口", addr: cfg.ConsoleAddress, handler: a.console},
	)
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
