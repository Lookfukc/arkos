package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthcheck(t *testing.T) {
	// 探活看的是就绪检查：进程起来了但集群还不能对外服务时，/healthz 通、/readyz 不通。
	paths := make(chan string, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		if r.URL.Path != "/readyz" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	if code := healthcheck("127.0.0.1:" + port); code != 0 {
		t.Fatalf("服务正常时探活应当返回 0，得到 %d", code)
	}
	// 监听在所有网卡上的写法要换成连本机
	for _, addr := range []string{":" + port, "0.0.0.0:" + port, "[::]:" + port} {
		if code := healthcheck(addr); code != 0 {
			t.Fatalf("healthcheck(%q) 应当返回 0，得到 %d", addr, code)
		}
	}
	// 没给地址时读 ARKOS_ADDRESS
	t.Setenv("ARKOS_ADDRESS", ":"+port)
	if code := healthcheck(""); code != 0 {
		t.Fatalf("读 ARKOS_ADDRESS 探活应当返回 0，得到 %d", code)
	}
	close(paths)
	for path := range paths {
		if path != "/readyz" {
			t.Fatalf("探活应当请求 /readyz，实际请求的是 %s", path)
		}
	}
}

func TestHealthcheckFails(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer broken.Close()
	if code := healthcheck(broken.Listener.Addr().String()); code != 1 {
		t.Fatalf("接口报错时探活应当返回 1，得到 %d", code)
	}

	// 找一个没人监听的端口
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().String()
	_ = ln.Close()
	if code := healthcheck(closed); code != 1 {
		t.Fatalf("连不上时探活应当返回 1，得到 %d", code)
	}

	// 地址写错了也不能当成健康
	if code := healthcheck("not-an-address"); code != 1 {
		t.Fatalf("非法地址探活应当返回 1，得到 %d", code)
	}
}
