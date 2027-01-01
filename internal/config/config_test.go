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
		"ARKOS_MIN_FREE_PERCENT":     "96",
		"ARKOS_MIN_FREE_PERCENT Low": "-1",
		"ARKOS_MIN_FREE_PERCENT Bad": "ten",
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

// 磁盘剩余空间的下限：不设是 10；设成 0 表示不限制，最大到 95。
func TestMinFreePercent(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinFreePercent != 10 {
		t.Errorf("不设 ARKOS_MIN_FREE_PERCENT 应当是 10，实际 %d", cfg.MinFreePercent)
	}
	for _, v := range []string{"0", "95"} {
		t.Setenv("ARKOS_MIN_FREE_PERCENT", v)
		cfg, err = Load()
		if want := map[string]int{"0": 0, "95": 95}[v]; err != nil || cfg.MinFreePercent != want {
			t.Errorf("ARKOS_MIN_FREE_PERCENT=%s 应当通过并且是 %d，实际 %d, %v", v, want, cfg.MinFreePercent, err)
		}
	}
}
