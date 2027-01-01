package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

// healthcheck 是给容器健康检查用的子命令：向本机的 S3 数据口请求一次 /readyz，通了返回 0。
// /healthz 只说明进程还在；/readyz 要等集群能对外服务（选出了主节点、本机追上了日志）才通，
// 所以「容器健康」的意思是「可以往它发请求了」。
// 运行镜像里除了 arkos 没有别的程序，探活只能让它自己来。
// arg 是监听地址（如 ":9000"）；留空时读 ARKOS_ADDRESS，再没有就用默认的 ":9000"。
func healthcheck(arg string) int {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + probeAddr(arg) + "/readyz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "arkos: 探活失败:", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "arkos: 探活失败: /readyz 返回 %s\n", resp.Status)
		return 1
	}
	return 0
}

// probeAddr 把监听地址换成本机可以连的地址：监听在所有网卡（":9000"、"0.0.0.0:9000"）时连 127.0.0.1，
// 监听在指定网卡上时就连那个网卡自己的地址。
func probeAddr(arg string) string {
	addr := arg
	if addr == "" {
		addr = os.Getenv("ARKOS_ADDRESS")
	}
	if addr == "" {
		addr = ":9000"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}
