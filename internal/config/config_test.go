package config

import (
	"os"
	"strings"
	"testing"
)

// clearEnv 把进程里所有 ARKOS_ 开头的环境变量置空，Load 把「空」和「没设」当成一回事。
func clearEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if key, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(key, "ARKOS_") {
			t.Setenv(key, "")
		}
	}
}

// 管理口默认只监听回环地址：直接运行二进制时，别的机器连不上控制台。
// 数据口本来就是给别的机器连的，默认监听所有网卡。
func TestConsoleAddressDefaultsToLoopback(t *testing.T) {
	clearEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ConsoleAddress != "127.0.0.1:9001" {
		t.Errorf("管理口默认地址 = %q，想要 127.0.0.1:9001", c.ConsoleAddress)
	}
	if c.Address != ":9000" {
		t.Errorf("数据口默认地址 = %q，想要 :9000", c.Address)
	}
}

// 设成空值等于没设，仍然落回回环地址。
func TestBlankConsoleAddressFallsBackToLoopback(t *testing.T) {
	clearEnv(t)
	t.Setenv("ARKOS_CONSOLE_ADDRESS", "   ")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ConsoleAddress != "127.0.0.1:9001" {
		t.Errorf("ARKOS_CONSOLE_ADDRESS 设为空白时管理口地址 = %q，想要 127.0.0.1:9001", c.ConsoleAddress)
	}
}

// 明确要求对外监听时照做，不去拦。
func TestExplicitConsoleAddressIsKept(t *testing.T) {
	clearEnv(t)
	t.Setenv("ARKOS_CONSOLE_ADDRESS", ":9001")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ConsoleAddress != ":9001" {
		t.Errorf("管理口地址 = %q，想要 :9001", c.ConsoleAddress)
	}
}

// 几个写错了就该拒绝启动的配置。
func TestInvalidValuesAreRejected(t *testing.T) {
	cases := map[string]string{
		"ARKOS_LOG_LEVEL":            "verbose",
		"ARKOS_LOG_FORMAT":           "xml",
		"ARKOS_ADMIN_PASSWORD":       strings.Repeat("p", 73),
		"ARKOS_ACCESS_TOKEN_TTL":     "30s",
		"ARKOS_REFRESH_TOKEN_TTL":    "1h",
		"ARKOS_ACCESS_TOKEN_TTL Bad": "x",
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			clearEnv(t)
			key, _, _ := strings.Cut(name, " ")
			t.Setenv(key, value)
			if _, err := Load(); err == nil {
				t.Errorf("%s=%q 应该报错，却通过了", key, value)
			}
		})
	}
}
