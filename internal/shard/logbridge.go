package shard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"regexp"
	"strings"
	"time"
)

// slogWriter 把 hclog（Raft 库用的日志接口）的输出接到本程序的日志上。
// hclog 一条日志写成一行 JSON，这里拆开再按本程序的级别记：时间和格式只由本程序的日志器决定一次。

type slogWriter struct {
	log *slog.Logger
}

func (w slogWriter) Write(p []byte) (int, error) {
	msg, level, pairs, err := parseHclog(p)
	if err != nil {
		w.log.Warn("Raft 库的日志不是一行 JSON", "line", strings.TrimRight(string(p), "\r\n"))
		return len(p), nil
	}
	// 消息里留了占位符的，把库塞在键值对里的参数按顺序填回去，读起来才是一句完整的话；填过的不再单独带出来。
	msg, pairs = fillPlaceholders(msg, pairs)
	args := make([]any, 0, 2*len(pairs))
	for _, kv := range pairs {
		args = append(args, kv.key, kv.val)
	}
	w.log.Log(context.Background(), raftLogLevel(level, msg), msg, args...)
	return len(p), nil
}

// hclogPair 是 Raft 库的一条日志里带的一对键值。
type hclogPair struct {
	key string
	val any
}

// parseHclog 拆开 hclog 写出的一行 JSON：消息（@message）、级别（@level）和其余的键值对，键值对保持原来的顺序。
func parseHclog(p []byte) (msg, level string, pairs []hclogPair, err error) {
	dec := json.NewDecoder(bytes.NewReader(p))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		if err != nil {
			return "", "", nil, err
		}
		return "", "", nil, errors.New("不是 JSON 对象")
	}
	for dec.More() {
		// 对象的键要用 Token 读：进了逐个记号的模式，再对它用 Decode 会报「不在值的开头」。
		tok, err := dec.Token()
		if err != nil {
			return "", "", nil, err
		}
		key, _ := tok.(string)
		var val any
		if err := dec.Decode(&val); err != nil {
			return "", "", nil, err
		}
		switch key {
		case "@message":
			msg, _ = val.(string)
		case "@level":
			level, _ = val.(string)
		default:
			if !strings.HasPrefix(key, "@") {
				pairs = append(pairs, hclogPair{key, val})
			}
		}
	}
	if msg == "" && level == "" {
		return "", "", nil, errors.New("里面没有消息和级别")
	}
	return msg, level, pairs, nil
}

// placeholder 匹配 Raft 库在消息里留的占位符（%s、%d、%v、%q）。
var placeholder = regexp.MustCompile(`%[sdvq]`)

// fillPlaceholders 把消息里的占位符依次换成库带来的参数，返回填好的消息和没用到的键值对。
// hclog 不替库填占位符，而是把参数塞进键值对里：一个参数自成一对（键和值是同一个内容），
// 或者前一个参数当键、后一个当值凑成一对。这两种形状才认；对不上就原样留着，宁可不好看也不填错。
func fillPlaceholders(msg string, pairs []hclogPair) (string, []hclogPair) {
	var values []any
	switch n := len(placeholder.FindAllStringIndex(msg, -1)); {
	case n == 0:
		return msg, pairs
	case n == len(pairs):
		for _, kv := range pairs {
			values = append(values, kv.val)
		}
	case n == 2*len(pairs):
		for _, kv := range pairs {
			values = append(values, kv.key, kv.val)
		}
	default:
		return msg, pairs
	}
	i := 0
	msg = placeholder.ReplaceAllStringFunc(msg, func(string) string {
		v, _ := values[i].(string)
		i++
		return v
	})
	return msg, nil
}

// raftLogLevel 把 Raft 库的日志级别换成本程序的。库里的「信息」说的是启动、选举、切换主从这类过程，
// 对使用者是内部细节，记到 Debug（默认的 Info 级别下不显示）；警告和错误原样保留。
//
// 有几种「看起来是错、其实是正常流程」的也降到 Debug，否则一个节点停机几分钟，主节点的日志里就有上百行：
//   - 心跳超时，开始选举：节点每次启动、还没听到主节点的心跳时都会报，单节点集群更是每次都有；
//   - 选举超时，重新选：选到一半主节点回来了，或者别的节点先当选，都走这条；
//   - 联系不上某个节点（发心跳、发日志、要票失败，给对方装快照失败）：对方停机或者在重启。
//     节点离线这件事控制循环会用自己的话记一条（见 store.noteNodeChanges），这里不用每 100 毫秒喊一次；
//   - 对端把连接断了、本机的传输层关了：节点退出、重启的时候都有；
//   - 本机日志比对方旧，对端没接受、让它从更早的位置重发：对端刚启动、本机还是候选人的时候有；
//   - 还不认识任何同伴、没法选举：刚启动、名册还没读到的那个瞬间；
//   - 本机已经有主节点了，拒绝了别人的预选票：停机的节点回来找主节点的时候有。
func raftLogLevel(level, msg string) slog.Level {
	switch {
	case strings.EqualFold(level, "error"):
		if anyPrefix(msg,
			"failed to heartbeat to",
			"failed to appendEntries to",
			"failed to make requestVote RPC",
			"failed to installSnapshot",
			"failed to decode incoming command",
			"failed to encode outgoing command",
			"failed to send message",
			"failed to pipeline appendEntries", // 管道上的那条没送到：对方停机或者在重启
			"failed to pipeline vote",
			"failed to stop streaming",
			"failed to flush response", // 回给对方的响应没发完，对方先断了：节点停机、重启的时候有
		) {
			return slog.LevelDebug
		}
		return slog.LevelError
	case strings.EqualFold(level, "warn"):
		if anyPrefix(msg,
			"heartbeat timeout reached, starting election",
			"Election timeout reached, restarting election",
			"failed to get previous log", // 对方比自己新、本机还没有那条日志：让它从头传
			"failed to contact",
			"appendEntries rejected, sending older logs",
			"no known peers, aborting election",
			"rejecting pre-vote request since we have a leader",
		) {
			return slog.LevelDebug
		}
		return slog.LevelWarn
	}
	return slog.LevelDebug
}

func anyPrefix(msg string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(msg, p) {
			return true
		}
	}
	return false
}

// fmtTime / parseTime 是 Raft 日志里「什么时候写进来的」的存法。
const timeLayout = time.RFC3339Nano

func fmtTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// listenHost 给出「告诉别人的地址」里该填的主机：监听在某个具体 IP 上就用它；
// 监听在所有网卡上（空或 0.0.0.0）就用探测到的本机 IP，探测不到退回 127.0.0.1。
func listenHost(listen string, detect func() string) string {
	host, _, err := net.SplitHostPort(listen)
	if err == nil && host != "" {
		if ip := net.ParseIP(host); ip == nil || !ip.IsUnspecified() {
			return host
		}
	}
	if ip := detect(); ip != "" {
		return ip
	}
	return "127.0.0.1"
}

// localIPv4 找一块能对外通信的网卡上的 IPv4 地址。先看网卡列表，挑第一个非回环的；
// 没有就向一个外部地址「连」一下（不会真的发包），看系统选了哪块网卡。
func localIPv4() string {
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP != nil {
				if ip4 := ipn.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
					return ip4.String()
				}
			}
		}
	}
	c, err := net.DialTimeout("tcp", "8.8.8.8:80", 300*time.Millisecond)
	if err != nil {
		return ""
	}
	defer c.Close()
	if addr, ok := c.LocalAddr().(*net.TCPAddr); ok && addr.IP != nil {
		return addr.IP.String()
	}
	return ""
}
