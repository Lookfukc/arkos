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

	"arkos/internal/config"
	"arkos/internal/logging"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "arkos:", err)
		os.Exit(1)
	}
}

type listener struct {
	name    string
	addr    string
	handler http.Handler
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := logging.New(cfg.LogLevel, cfg.LogFormat)
	slog.SetDefault(log)

	health := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) }

	data := http.NewServeMux()
	data.HandleFunc("/healthz", health)

	console := http.NewServeMux()
	console.HandleFunc("/healthz", health)

	log.Info("arkos 启动", "version", "0.1.0", "data", cfg.DataDir)
	return serve(log,
		listener{name: "S3 数据口", addr: cfg.Address, handler: data},
		listener{name: "管理口", addr: cfg.ConsoleAddress, handler: console},
	)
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
