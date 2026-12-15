package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"arkos/internal/config"
	"arkos/internal/s3"
)

func newTestApp(t *testing.T) (*app, *config.Config) {
	t.Helper()
	cfg := &config.Config{
		DataDir: t.TempDir(), Address: "127.0.0.1:0", ConsoleAddress: "127.0.0.1:0",
		Region: "us-east-1", AdminUser: "admin", AccessTTL: time.Hour, RefreshTTL: 24 * time.Hour,
	}
	return newTestAppWith(t, cfg), cfg
}

// newTestAppWith 按给定的配置装配出一个 arkos，用的装配和 main 完全相同。
func newTestAppWith(t *testing.T, cfg *config.Config) *app {
	t.Helper()
	// 只在测试失败时才会看到这里的输出，所以把服务端的内部错误直接打到 stderr，方便定位。
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	a, err := newApp(context.Background(), cfg, "test", log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.stop)
	return a
}

func send(t *testing.T, req *http.Request) (int, string) {
	t.Helper()
	return sendBy(t, http.DefaultClient, req)
}

// sendBy 用给定的客户端发请求，返回状态码和正文。
func sendBy(t *testing.T, cli *http.Client, req *http.Request) (int, string) {
	t.Helper()
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// api 调管理接口：body 为空表示不带请求体，token 为空表示不登录。
func api(t *testing.T, base, method, path, token string, body any) (int, map[string]json.RawMessage) {
	t.Helper()
	return apiBy(t, http.DefaultClient, base, method, path, token, body)
}

func apiBy(t *testing.T, cli *http.Client, base, method, path, token string, body any) (int, map[string]json.RawMessage) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	status, text := sendBy(t, cli, req)
	var env map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &env); err != nil {
		t.Fatalf("%s %s：管理接口的响应不是 JSON（%d）：%s", method, path, status, text)
	}
	return status, env
}

// signIn 登录并完成首次改密码，返回能正常使用的访问令牌。
func signIn(t *testing.T, base, user, password string) string {
	t.Helper()
	return signInBy(t, http.DefaultClient, base, user, password)
}

func signInBy(t *testing.T, cli *http.Client, base, user, password string) string {
	t.Helper()
	status, env := apiBy(t, cli, base, http.MethodPost, "/api/v1/auth/login", "", map[string]string{"username": user, "password": password})
	if status != http.StatusOK {
		t.Fatalf("登录失败（%d）：%s", status, env["msg"])
	}
	var vo struct {
		AccessToken   string `json:"accessToken"`
		MustChangePwd bool   `json:"mustChangePwd"`
	}
	if err := json.Unmarshal(env["data"], &vo); err != nil {
		t.Fatal(err)
	}
	if !vo.MustChangePwd {
		return vo.AccessToken
	}
	status, env = apiBy(t, cli, base, http.MethodPut, "/api/v1/auth/password", vo.AccessToken,
		map[string]string{"oldPassword": password, "newPassword": password + "-changed"})
	if status != http.StatusOK {
		t.Fatalf("改初始密码失败（%d）：%s", status, env["msg"])
	}
	if err := json.Unmarshal(env["data"], &vo); err != nil {
		t.Fatal(err)
	}
	return vo.AccessToken
}

func sha256Hex(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }

// TestPortsAreSeparated 是这个项目存在的理由：从数据口的地址打不开控制台和管理接口，
// 反过来管理口上也没有 S3 接口。用的是和 main 完全相同的装配，走真实的 HTTP。
func TestPortsAreSeparated(t *testing.T) {
	a, _ := newTestApp(t)
	if len(a.password) < 16 {
		t.Fatalf("没给初始密码时应当生成一个够长的随机密码：%q", a.password)
	}

	data := httptest.NewServer(a.data)
	defer data.Close()
	console := httptest.NewServer(a.console)
	defer console.Close()

	token := signIn(t, console.URL, "admin", a.password)

	// 管理口：带上令牌进得了管理接口。
	status, env := api(t, console.URL, http.MethodGet, "/api/v1/overview", token, nil)
	if status != http.StatusOK || !strings.Contains(string(env["data"]), `"bucketCount":0`) {
		t.Fatalf("管理口上的概览接口不正常（%d）：%s", status, env["data"])
	}

	// 数据口：健康检查可用。
	if status, body := send(t, mustRequest(t, http.MethodGet, data.URL+"/healthz", "")); status != 200 || body != "ok\n" {
		t.Fatalf("数据口的健康检查不正常（%d）：%q", status, body)
	}
	// 数据口：把控制台和管理的路径原样打过去——带不带令牌、GET 还是 POST——
	// 得到的都只能是 S3 的回答，绝不能出现管理接口的 JSON 或控制台的页面。
	for _, p := range []string{"/", "/api/v1/overview", "/api/v1/keys", "/api/v1/logs/logins", "/api/v1/auth/login", "/console", "/login"} {
		for _, tok := range []string{"", token} {
			for _, m := range []string{http.MethodGet, http.MethodPost} {
				req := mustRequest(t, m, data.URL+p, `{}`)
				if tok != "" {
					req.Header.Set("Authorization", "Bearer "+tok)
				}
				status, body := send(t, req)
				if strings.Contains(body, `"code"`) || strings.Contains(strings.ToLower(body), "<!doctype html") {
					t.Fatalf("数据口上漏出了管理口的内容：%s %s（令牌=%t，%d）：%s", m, p, tok != "", status, body)
				}
			}
		}
	}

	// 管理口：S3 的请求打过来，得到的不会是 S3 的回答——要么是控制台页面，
	// 要么（前端还没构建时）是一句说明，唯独没有 S3 的 XML。
	ak, sk := "AKIDTEST", "test-secret"
	status, body := send(t, signed(t, http.MethodGet, console.URL+"/", "", ak, sk, nil))
	if strings.Contains(body, "ListAllMyBucketsResult") || strings.HasPrefix(strings.TrimSpace(body), "<?xml") {
		t.Fatalf("管理口上不该有 S3 接口（%d）：%s", status, body)
	}
}

// TestShareLinkAcrossPorts 走一遍把两个口连起来的唯一一条线：
// 控制台生成分享链接，链接在数据口上生效；控制台的内部身份除了签链接以外什么都做不了。
func TestShareLinkAcrossPorts(t *testing.T) {
	a, cfg := newTestApp(t)
	data := httptest.NewServer(a.data)
	defer data.Close()
	console := httptest.NewServer(a.console)
	defer console.Close()
	cfg.PublicURL = data.URL // 没配 ARKOS_PUBLIC_URL 时按请求推断；测试里直接指定，免得推断出 0 端口

	token := signIn(t, console.URL, "admin", a.password)
	if status, env := api(t, console.URL, http.MethodPost, "/api/v1/buckets", token, map[string]string{"name": "share"}); status != 200 {
		t.Fatalf("建桶失败（%d）：%s", status, env["msg"])
	}

	// 程序用自己的密钥经 S3 接口传一个私有对象。
	status, env := api(t, console.URL, http.MethodPost, "/api/v1/keys", token, map[string]any{
		"name": "app", "grants": []map[string]string{{"bucket": "share", "perm": "readwrite"}},
	})
	var key struct {
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
	}
	if err := json.Unmarshal(env["data"], &key); err != nil {
		t.Fatal(err)
	}
	if status != 200 || key.AccessKey == "" || key.SecretKey == "" {
		t.Fatalf("创建密钥失败（%d）：%s", status, env["msg"])
	}
	const content = "shared content"
	if status, body := send(t, signed(t, http.MethodPut, data.URL+"/share/hello.txt", content, key.AccessKey, key.SecretKey,
		map[string]string{"Content-Type": "text/plain"})); status != 200 {
		t.Fatalf("S3 上传失败（%d）：%s", status, body)
	}

	// 控制台生成分享链接，浏览器不登录、桶也不公开，照样能从数据口下载。
	status, env = api(t, console.URL, http.MethodPost, "/api/v1/buckets/share/objects/presign", token,
		map[string]any{"key": "hello.txt", "expiresIn": 600})
	var link struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(env["data"], &link); err != nil {
		t.Fatal(err)
	}
	if status != 200 || !strings.HasPrefix(link.URL, data.URL+"/share/hello.txt?") {
		t.Fatalf("分享链接不正常（%d）：%s", status, env["data"])
	}
	if status, body := send(t, mustRequest(t, http.MethodGet, link.URL, "")); status != 200 || body != content {
		t.Fatalf("分享链接在数据口上不生效（%d）：%q", status, body)
	}
	// 改掉签名就失效。
	if status, _ := send(t, mustRequest(t, http.MethodGet, link.URL[:len(link.URL)-1]+"0", "")); status == 200 {
		t.Fatal("签名被改过的链接不该还能用")
	}
}

func mustRequest(t *testing.T, method, url, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// signed 给请求签上 SigV4 签名，headers 里的头会一起签进去。
func signed(t *testing.T, method, url, body, ak, sk string, headers map[string]string) *http.Request {
	t.Helper()
	req := mustRequest(t, method, url, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	s3.Sign(req, ak, sk, "us-east-1", sha256Hex(body), time.Now())
	return req
}

func TestNewStartupInfo(t *testing.T) {
	const lan = "192.168.1.5"
	cases := []struct {
		name            string
		cfg             config.Config
		nics            []string // 本机的网卡地址
		container       bool     // 是不是跑在容器里
		ready           bool
		wantAPI         string
		wantAPINICs     []string // 数据口在网卡上的地址；nil 表示不该有
		wantConsole     string
		wantConsoleNICs []string // 管理口在网卡上的地址；nil 表示不该有
		wantNicNote     string   // 期望的网卡说明；空串表示不该有
		wantNote        string   // 期望的控制台提示的开头；空串表示不该有提示
	}{
		{
			name:        "默认：数据口监听所有网卡，管理口只监听本机",
			cfg:         config.Config{Address: ":9000", ConsoleAddress: "127.0.0.1:9001"},
			nics:        []string{lan},
			ready:       true,
			wantAPI:     "http://127.0.0.1:9000",
			wantAPINICs: []string{"http://" + lan + ":9000"},
			wantConsole: "http://127.0.0.1:9001",
			wantNicNote: "本机网卡",
			wantNote:    "只监听本机",
		},
		{
			// 容器里的默认写法，每次启动都这样，不单独提示；网卡地址是容器自己的，要点明。
			name:            "容器：两个口都监听所有网卡",
			cfg:             config.Config{Address: ":9000", ConsoleAddress: ":9001"},
			nics:            []string{"172.17.0.2"},
			container:       true,
			ready:           true,
			wantAPI:         "http://127.0.0.1:9000",
			wantAPINICs:     []string{"http://172.17.0.2:9000"},
			wantConsole:     "http://127.0.0.1:9001",
			wantConsoleNICs: []string{"http://172.17.0.2:9001"},
			wantNicNote:     "容器里的地址",
		},
		{
			name:            "设了对外地址：数据口只显示它",
			cfg:             config.Config{Address: ":9000", ConsoleAddress: ":9001", PublicURL: "https://files.example.com"},
			nics:            []string{lan},
			ready:           true,
			wantAPI:         "https://files.example.com",
			wantConsole:     "http://127.0.0.1:9001",
			wantConsoleNICs: []string{"http://" + lan + ":9001"},
			wantNicNote:     "本机网卡",
		},
		{
			name:        "指定了网卡地址：只显示那一个，别的地址连不上",
			cfg:         config.Config{Address: lan + ":9000", ConsoleAddress: lan + ":9001"},
			nics:        []string{lan, "10.0.0.3"},
			ready:       true,
			wantAPI:     "http://" + lan + ":9000",
			wantConsole: "http://" + lan + ":9001",
		},
		{
			name:            "写明 0.0.0.0 也是监听所有网卡",
			cfg:             config.Config{Address: "0.0.0.0:9000", ConsoleAddress: "0.0.0.0:9001"},
			nics:            []string{lan, "10.0.0.3"},
			ready:           true,
			wantAPI:         "http://127.0.0.1:9000",
			wantAPINICs:     []string{"http://" + lan + ":9000", "http://10.0.0.3:9000"},
			wantConsole:     "http://127.0.0.1:9001",
			wantConsoleNICs: []string{"http://" + lan + ":9001", "http://10.0.0.3:9001"},
			wantNicNote:     "本机网卡",
		},
		{
			name:        "IPv6：数据口监听所有网卡，管理口是本机回环地址",
			cfg:         config.Config{Address: "[::]:9000", ConsoleAddress: "[::1]:9001"},
			nics:        []string{lan},
			ready:       true,
			wantAPI:     "http://127.0.0.1:9000",
			wantAPINICs: []string{"http://" + lan + ":9000"},
			wantConsole: "http://[::1]:9001",
			wantNicNote: "本机网卡",
			wantNote:    "只监听本机",
		},
		{
			// 没有网卡（或者都探不到）时照常打印，不留空的说明。
			name:        "一块能用的网卡都没有",
			cfg:         config.Config{Address: ":9000", ConsoleAddress: ":9001"},
			ready:       true,
			wantAPI:     "http://127.0.0.1:9000",
			wantConsole: "http://127.0.0.1:9001",
		},
		{
			name:            "控制台页面没有构建进来",
			cfg:             config.Config{Address: ":9000", ConsoleAddress: ":9001"},
			nics:            []string{lan},
			wantAPI:         "http://127.0.0.1:9000",
			wantAPINICs:     []string{"http://" + lan + ":9000"},
			wantConsole:     "http://127.0.0.1:9001",
			wantConsoleNICs: []string{"http://" + lan + ":9001"},
			wantNicNote:     "本机网卡",
			wantNote:        "控制台页面没有构建进来",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := buildStartupInfo(&tc.cfg, "0.1.0", tc.ready, tc.nics, tc.container)
			if info.apiURL != tc.wantAPI || info.consoleURL != tc.wantConsole {
				t.Errorf("地址不对：api=%q console=%q，应为 %q 和 %q",
					info.apiURL, info.consoleURL, tc.wantAPI, tc.wantConsole)
			}
			if !slices.Equal(info.apiNICs, tc.wantAPINICs) || !slices.Equal(info.consoleNICs, tc.wantConsoleNICs) {
				t.Errorf("网卡地址不对：数据口 %q 管理口 %q，应为 %q 和 %q",
					info.apiNICs, info.consoleNICs, tc.wantAPINICs, tc.wantConsoleNICs)
			}
			switch {
			case tc.wantNicNote == "" && info.nicNote != "":
				t.Errorf("不该有网卡说明，实际是 %q", info.nicNote)
			case !strings.HasPrefix(info.nicNote, tc.wantNicNote):
				t.Errorf("网卡说明是 %q，应以 %q 开头", info.nicNote, tc.wantNicNote)
			}
			switch {
			case tc.wantNote == "" && info.consoleNote != "":
				t.Errorf("不该有提示，实际是 %q", info.consoleNote)
			case !strings.HasPrefix(info.consoleNote, tc.wantNote):
				t.Errorf("控制台提示是 %q，应以 %q 开头", info.consoleNote, tc.wantNote)
			}
		})
	}
}

// TestNICIPv4 在跑测试的这台机器上真探一遍：每台机器的地址都不一样，只检查性质，不写死是哪几个。
func TestNICIPv4(t *testing.T) {
	addrs := nicIPv4()
	if len(addrs) > maxNICAddrs {
		t.Errorf("最多列 %d 个，实际列了 %d 个：%v", maxNICAddrs, len(addrs), addrs)
	}
	seen := map[string]bool{}
	for _, a := range addrs {
		ip := net.ParseIP(a)
		if ip == nil || ip.To4() == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			t.Errorf("%q 不是能用的网卡地址", a)
		}
		if seen[a] {
			t.Errorf("%q 列了两次", a)
		}
		seen[a] = true
	}
	// 没有参数的 newStartupInfo 走的是同一条路，在真实的机器上也得能跑出结果来。
	if info := newStartupInfo(&config.Config{Address: ":9000", ConsoleAddress: "127.0.0.1:9001"}, "0.1.0", true); len(info.apiNICs) != len(addrs) {
		t.Errorf("数据口列出了 %d 个地址，探到的是 %d 个：%v", len(info.apiNICs), len(addrs), info.apiNICs)
	}
}

// displayCol 算字符串在终端里占到第几列：中文算两格，别的算一格。只用于全是中文和 ASCII 的标签。
func displayCol(s string) int {
	r := utf8.RuneCountInString(s)
	return r + (len(s)-r)/2
}

// TestPrintStartupText 检查 text 格式：第一行是版本，后面每行「标签: 值」，几行的冒号要对齐；
// 监听在所有网卡上的口，网卡地址接着那一行往下排，对齐到值那一列。
func TestPrintStartupText(t *testing.T) {
	cfg := &config.Config{Address: ":9000", ConsoleAddress: ":9001", DataDir: "/data", Region: "us-east-1"}
	var out strings.Builder
	printStartup(slog.New(slog.NewTextHandler(io.Discard, nil)), &out, false,
		buildStartupInfo(cfg, "0.1.0", true, []string{"192.168.1.5"}, false))

	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	// 版本、空行、五行内容；「S3 接口」和「控制台」各带一行网卡地址。
	if len(lines) != 9 || lines[1] != "" || !strings.HasPrefix(lines[0], "arkos 0.1.0 (go") {
		t.Fatalf("行数或首行不对：\n%s", out.String())
	}
	var labels, nics []string
	col := -1
	for _, line := range lines[2:] {
		trim := strings.TrimLeft(line, " ")
		if line != trim { // 网卡地址：没有标签，从值那一列开始
			if c := displayCol(line[:len(line)-len(trim)]); c != col {
				t.Errorf("网卡地址 %q 从第 %d 列开始，值从第 %d 列开始：\n%s", trim, c, col, out.String())
			}
			nics = append(nics, trim)
			continue
		}
		i := strings.Index(line, ":")
		if i < 0 {
			t.Errorf("这一行没有冒号：%q", line)
			continue
		}
		labels = append(labels, line[:i])
		// 冒号后面是补出来的空格，值从哪一列开始就算到哪一列
		rest := line[i+1:]
		padded := line[:i+1+len(rest)-len(strings.TrimLeft(rest, " "))]
		if c := displayCol(padded); col == -1 {
			col = c
		} else if c != col {
			t.Errorf("%q 的冒号在第 %d 列，前面的行在第 %d 列：\n%s", line[:i], c, col, out.String())
		}
	}
	if want := []string{"S3 接口", "控制台", "文档", "数据目录", "区域"}; strings.Join(labels, ",") != strings.Join(want, ",") {
		t.Errorf("标签顺序不对：%v", labels)
	}
	if want := []string{"http://192.168.1.5:9000  （本机网卡）", "http://192.168.1.5:9001  （本机网卡）"}; !slices.Equal(nics, want) {
		t.Errorf("网卡地址不对：%q，应为 %q：\n%s", nics, want, out.String())
	}
	for _, want := range []string{
		"http://127.0.0.1:9000\n", "http://127.0.0.1:9001\n", docsURL, "/data", "us-east-1",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("输出里缺少 %q：\n%s", want, out.String())
		}
	}
}

// TestPrintStartupJSON 检查 json 格式：只输出一行，而且是个能解析的 JSON 对象。
func TestPrintStartupJSON(t *testing.T) {
	var buf bytes.Buffer
	// 数据口监听在所有网卡上，管理口只监听本机：只有数据口带网卡地址。
	cfg := &config.Config{Address: ":9000", ConsoleAddress: "127.0.0.1:9001"}
	printStartup(slog.New(slog.NewJSONHandler(&buf, nil)), io.Discard, true,
		buildStartupInfo(cfg, "0.1.0", true, []string{"192.168.1.5"}, false))

	if n := strings.Count(strings.TrimRight(buf.String(), "\n"), "\n"); n != 0 {
		t.Errorf("应该只有一行，实际有 %d 行：%s", n+1, buf.String())
	}
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("不是合法的 JSON：%v\n%s", err, buf.String())
	}
	for _, key := range []string{"version", "go", "api", "console", "consoleNote", "data", "region", "docs", "apiNics", "nicNote"} {
		if _, ok := got[key]; !ok {
			t.Errorf("缺少字段 %q：%s", key, buf.String())
		}
	}
	gotNICs, _ := got["apiNics"].([]any)
	if want := []any{"http://192.168.1.5:9000"}; !slices.Equal(gotNICs, want) {
		t.Errorf("apiNics 是 %v，应为 %v：%s", got["apiNics"], want, buf.String())
	}
	if _, ok := got["consoleNics"]; ok {
		t.Errorf("管理口只监听本机，不该有 consoleNics：%s", buf.String())
	}
}
