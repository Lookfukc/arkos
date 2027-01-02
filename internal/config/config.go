// Package config 负责从环境变量加载并校验 arkos 运行时配置。
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config 是 arkos 的全部运行配置。
type Config struct {
	DataDir        string        // 数据目录：元数据库与对象内容都在这里
	Address        string        // S3 数据口监听地址
	ConsoleAddress string        // 管理口监听地址（控制台静态页 + 管理接口）
	PublicURL      string        // S3 数据口对外地址，生成预签名链接用；为空则按请求的 Host 推断
	Region         string        // S3 区域；验签时以请求里带的区域为准，这里只用于对外展示
	AdminUser      string        // 首次启动时创建管理员用的用户名
	AdminPassword  string        // 首次启动时创建管理员用的密码；为空则随机生成并在启动日志里打印一次
	SecretKey      string        // 管理口令牌的签名密钥；为空则随机生成并落库
	AccessTTL      time.Duration // 管理口 access token 有效期
	RefreshTTL     time.Duration // 管理口 refresh token 有效期
	LogLevel       string        // debug | info | warn | error
	LogFormat      string        // text | json
	CORSOrigins    []string      // S3 数据口允许的跨域来源
	TrustProxy     bool          // 是否信任反向代理传来的 X-Forwarded-For / X-Forwarded-Proto

	// 集群。下面几项都不填就是一个节点的集群，照常使用。
	NodeID        string // 节点名，多节点时每个节点必须不同；空则用主机名
	InternalAddr  string // 节点之间通信的内部端口（Raft、数据块复制、心跳）
	AdvertiseAddr string // 告诉其它节点的内部地址 host:port；空则按监听地址自动算
	Peers         []Peer // 首次启动时的初始成员，每个节点填同一份
	Join          string // 加入已有集群：填现有任意一个节点的内部地址
	ClusterSecret string // 节点间口令；多节点必须设成同一个值
	Replicas      int    // 每个数据块存几份，1–3；不填则多节点 2、单机 1。之后在控制台改
	// EngineMemTableMB 是元数据库内存表的大小（MB）：写进来的数据先攒在这里，满了才整份落盘。0 是默认的 64，可设 8–2048。
	// 数据量和并发都很大时可以调大，代价是占用更多内存。
	EngineMemTableMB int

	// MinFreePercent 是数据目录所在磁盘的剩余空间下限（百分比）：剩余空间低于它时不再接收新的写入，回 507，
	// 清理出空间后自动恢复。不设是 10；设成 0 表示不限制。
	MinFreePercent int

	PprofAddr string // 性能分析接口（Go pprof）的监听地址，排查性能问题时临时打开；空则不开

	// MetricsAddr 是运行指标接口（/metrics，Prometheus 文本格式）的监听地址；空则不开。
	MetricsAddr string
}

// defaultMinFreePercent 是磁盘剩余空间下限的默认值（百分比）。
const defaultMinFreePercent = 10

// Peer 是初始成员里的一个节点：名字和它的内部地址。
type Peer struct {
	Name string
	Addr string
}

// Load 从环境变量读取配置并校验。
func Load() (*Config, error) {
	c := &Config{
		DataDir: env("ARKOS_DATA_DIR", "./data"),
		Address: env("ARKOS_ADDRESS", ":9000"),
		// 管理口默认只监听本机回环地址：直接运行二进制时，别的机器连不上控制台。
		// 要远程管理就显式改成 ":9001"，或者走 SSH 隧道 / 反向代理。
		ConsoleAddress: env("ARKOS_CONSOLE_ADDRESS", "127.0.0.1:9001"),
		PublicURL:      strings.TrimRight(env("ARKOS_PUBLIC_URL", ""), "/"),
		Region:         env("ARKOS_REGION", "us-east-1"),
		AdminUser:      env("ARKOS_ADMIN_USER", "admin"),
		AdminPassword:  os.Getenv("ARKOS_ADMIN_PASSWORD"),
		SecretKey:      os.Getenv("ARKOS_SECRET_KEY"),
		AccessTTL:      2 * time.Hour,
		RefreshTTL:     7 * 24 * time.Hour,
		LogLevel:       env("ARKOS_LOG_LEVEL", "info"),
		LogFormat:      env("ARKOS_LOG_FORMAT", "text"),
		CORSOrigins:    splitList(env("ARKOS_CORS_ORIGINS", "*")),
		TrustProxy:     envBool("ARKOS_TRUST_PROXY", false),

		NodeID:        os.Getenv("ARKOS_NODE_ID"),
		InternalAddr:  env("ARKOS_INTERNAL_ADDR", "127.0.0.1:9002"),
		AdvertiseAddr: os.Getenv("ARKOS_ADVERTISE_ADDR"),
		Join:          os.Getenv("ARKOS_JOIN"),
		ClusterSecret: os.Getenv("ARKOS_CLUSTER_SECRET"),
		Replicas:      0,
		PprofAddr:     env("ARKOS_PPROF_ADDR", ""),
		MetricsAddr:   env("ARKOS_METRICS_ADDRESS", ""),
	}

	var err error
	if c.Peers, err = parsePeers(os.Getenv("ARKOS_PEERS")); err != nil {
		return nil, err
	}
	if c.Replicas, err = envInt("ARKOS_REPLICAS", 0); err != nil {
		return nil, err
	}
	if c.EngineMemTableMB, err = envInt("ARKOS_ENGINE_MEMTABLE_MB", 0); err != nil {
		return nil, err
	}
	if c.MinFreePercent, err = envInt("ARKOS_MIN_FREE_PERCENT", defaultMinFreePercent); err != nil {
		return nil, err
	}
	multi := len(c.Peers) > 1 || c.Join != ""
	switch {
	case c.Join != "" && len(c.Peers) > 0:
		return nil, errors.New("ARKOS_JOIN 和 ARKOS_PEERS 只能设一个：空数据目录第一次起多台用 ARKOS_PEERS，往已有集群里加节点用 ARKOS_JOIN")
	case multi && c.NodeID == "":
		return nil, errors.New("多节点必须给每个节点设不同的 ARKOS_NODE_ID")
	case multi && c.ClusterSecret == "":
		return nil, errors.New("多节点必须设 ARKOS_CLUSTER_SECRET，并且所有节点用同一个值")
	case c.Peers != nil && c.NodeID == "":
		return nil, errors.New("设了 ARKOS_PEERS 就要设 ARKOS_NODE_ID，并且是列表里的一个名字")
	case len(c.Peers) == 1 && c.Peers[0].Name != c.NodeID:
		return nil, fmt.Errorf("ARKOS_NODE_ID 是 %q，但 ARKOS_PEERS 里只有 %q", c.NodeID, c.Peers[0].Name)
	case c.Replicas < 0 || c.Replicas > 3:
		return nil, errors.New("ARKOS_REPLICAS 取值范围是 1–3；不设则多节点 2 份、单机 1 份")
	case c.EngineMemTableMB != 0 && (c.EngineMemTableMB < 8 || c.EngineMemTableMB > 2048):
		return nil, errors.New("ARKOS_ENGINE_MEMTABLE_MB 取值范围是 8–2048；不设是 64")
	case c.MinFreePercent < 0 || c.MinFreePercent > 95:
		return nil, errors.New("ARKOS_MIN_FREE_PERCENT 取值范围是 0–95；不设是 10，设成 0 表示不限制")
	}
	if len(c.Peers) > 1 {
		found := false
		for _, p := range c.Peers {
			found = found || p.Name == c.NodeID
		}
		if !found {
			return nil, fmt.Errorf("ARKOS_NODE_ID（%q）必须出现在 ARKOS_PEERS 里", c.NodeID)
		}
	}
	if c.AccessTTL, err = envDuration("ARKOS_ACCESS_TOKEN_TTL", c.AccessTTL); err != nil {
		return nil, err
	}
	if c.RefreshTTL, err = envDuration("ARKOS_REFRESH_TOKEN_TTL", c.RefreshTTL); err != nil {
		return nil, err
	}

	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		return nil, fmt.Errorf("ARKOS_LOG_LEVEL 取值非法: %q（可选 debug/info/warn/error）", c.LogLevel)
	}
	switch strings.ToLower(c.LogFormat) {
	case "text", "json":
	default:
		return nil, fmt.Errorf("ARKOS_LOG_FORMAT 取值非法: %q（可选 text/json）", c.LogFormat)
	}
	if c.AccessTTL < time.Minute || c.RefreshTTL < c.AccessTTL {
		return nil, errors.New("ARKOS_ACCESS_TOKEN_TTL 至少 1m，且 ARKOS_REFRESH_TOKEN_TTL 不能短于它")
	}
	if len(c.AdminPassword) > 72 {
		return nil, errors.New("ARKOS_ADMIN_PASSWORD 最多 72 字节；不设则随机生成")
	}
	return c, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envBool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return def
		}
		return b
	}
	return def
}

func envDuration(key string, def time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s 取值非法: %q（写成 30m、2h、168h 这类时长）", key, v)
	}
	return d, nil
}

// parsePeers 解析 ARKOS_PEERS：n1=host1:9002,n2=host2:9002。没设返回 nil。
func parsePeers(v string) ([]Peer, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []Peer
	for _, item := range strings.Split(v, ",") {
		name, addr, ok := strings.Cut(strings.TrimSpace(item), "=")
		name, addr = strings.TrimSpace(name), strings.TrimSpace(addr)
		if !ok || name == "" || addr == "" {
			return nil, fmt.Errorf("ARKOS_PEERS 里 %q 写得不对，应该像 n1=10.0.0.1:9002 这样，多项用逗号隔开", strings.TrimSpace(item))
		}
		if seen[name] {
			return nil, fmt.Errorf("ARKOS_PEERS 里节点名 %q 出现了两次", name)
		}
		seen[name] = true
		out = append(out, Peer{Name: name, Addr: addr})
	}
	return out, nil
}

func envInt(key string, def int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("%s 取值非法: %q（要一个整数）", key, v)
	}
	return n, nil
}

func splitList(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
