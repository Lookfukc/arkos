package store

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	hclog "github.com/hashicorp/go-hclog"
)

// TestRaftLogBridge 检查 Raft 库的日志接到本程序的日志上之后：级别按本程序的规矩换算，
// 时间只由本程序的日志器加一次，带的键值对原样保留。
func TestRaftLogBridge(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	src := hclog.New(&hclog.LoggerOptions{Output: slogWriter{log: log}, Level: hclog.Info, JSONFormat: true, DisableTime: true})

	// 语句照 Raft 库里的写法：带占位符的消息由库自己排版，占位符用完就没有键值对了。
	src.Info("entering follower state", "follower", "Node at 127.0.0.1:9002 [Follower]", "leader-address", "")
	src.Warn("heartbeat timeout reached, starting election: last-leader-addr=%s last-leader-id=%s", "", "")
	src.Warn("cannot establish a connection with local-addr=%s remote-addr=%s", "a:9002", "b:9002")
	src.Error("failed to make request VoteRequest", "error", "boom")
	src.Debug("这个级别库那边就不输出")

	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	want := []struct{ level, text string }{
		// 最后一个参数是空字符串时库会把它丢掉，所以这一行里没有 leader-id。
		{"DEBUG", `msg="entering follower state" follower="Node at 127.0.0.1:9002 [Follower]" leader-address=""`},
		{"DEBUG", `msg="heartbeat timeout reached, starting election: last-leader-addr= last-leader-id="`},
		{"WARN", `msg="cannot establish a connection with local-addr=a:9002 remote-addr=b:9002"`},
		{"ERROR", `msg="failed to make request VoteRequest" error=boom`},
	}
	if len(lines) != len(want) {
		t.Fatalf("应该有 %d 行，实际有 %d 行：\n%s", len(want), len(lines), out.String())
	}
	for i, w := range want {
		if !strings.Contains(lines[i], "level="+w.level+" ") {
			t.Errorf("第 %d 行的级别不对，应为 %s：%s", i+1, w.level, lines[i])
		}
		if !strings.HasSuffix(lines[i], w.text) {
			t.Errorf("第 %d 行不对，应以这一段结尾 %s：%s", i+1, w.text, lines[i])
		}
	}
	// 库自己加的 [级别] 不能再出现在行里：级别只记一次，记在行首。
	for _, noise := range []string{"[INFO]", "[WARN]", "[ERROR]"} {
		if strings.Contains(out.String(), noise) {
			t.Errorf("行里又带了一次库自己的级别 %q：\n%s", noise, out.String())
		}
	}

	// 不是 JSON 的行原样记成一条警告，不能丢。
	out.Reset()
	_, _ = slogWriter{log: log}.Write([]byte("something went wrong\n"))
	if !strings.Contains(out.String(), `level=WARN msg="Raft 库的日志不是一行 JSON" line="something went wrong"`) {
		t.Errorf("不是 JSON 的行处理得不对：%s", out.String())
	}
}

// TestRaftLogsQuietByDefault 检查默认的 Info 级别下，单节点启动不会留下 Raft 库的过程日志：
// 开出来一个集群，日志里除了本程序自己记的，不该有库里的那些。
func TestRaftLogsQuietByDefault(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e, err := Open(t.TempDir(), Options{NodeID: "n1"}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := e.CreateBucket(context.Background(), "bucket"); err != nil {
		t.Fatal(err)
	}
	for _, noise := range []string{"[INFO]", "[WARN]", "entering ", "election", "initial configuration"} {
		if strings.Contains(out.String(), noise) {
			t.Errorf("默认级别下不该出现 %q：\n%s", noise, out.String())
		}
	}
	if !strings.Contains(out.String(), "元数据集群已创建") {
		t.Errorf("本程序自己的日志不见了：\n%s", out.String())
	}
}
