package arkos_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	arkos "github.com/Lookfukc/arkos/sdk/go"
)

const (
	testAdminUser     = "admin"
	testAdminPassword = "correct horse"
)

// fakeAdmin 是一份最小的管理口：会登录、会续期，带对了令牌的请求才回答成功。
// 它记下每一个请求，测试据此判断 SDK 登录了几次、续了几次、重试了几次。
type fakeAdmin struct {
	mu            sync.Mutex
	next          int
	token         string // 当前有效的访问令牌
	refresh       string // 当前有效的刷新令牌
	keyBodies     []string
	keyHits       int // 建密钥接口被调用的次数，被拒绝的也算
	logins        int // 登录成功的次数
	loginAttempts int
	renews        int // 续期成功的次数
	renewAttempts int
	password      string // 设成别的值相当于管理员改了密码

	buckets      []string // 已经存在的存储桶
	bucketBodies []string // 建存储桶接口收到的每一个请求体，被拒绝的也算
	lookupStatus int      // 非 0 时查存储桶接口一律回这个状态码
	createStatus int      // 非 0 时建存储桶接口一律回这个状态码
	raceOnCreate bool     // 为 true 时查存储桶一律说不存在、建存储桶一律说已存在，模拟两个进程同时在建
}

type envelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func writeJSON(w http.ResponseWriter, status int, code int, msg string, data any) {
	raw, _ := json.Marshal(data)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(envelope{Code: code, Msg: msg, Data: raw})
}

func readBody(r *http.Request) map[string]any {
	m := map[string]any{}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &m)
	return m
}

func (f *fakeAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	issue := func() (string, string) {
		f.next++
		f.token, f.refresh = "t"+strconv.Itoa(f.next), "r"+strconv.Itoa(f.next)
		return f.token, f.refresh
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /api/v1/auth/login":
		f.loginAttempts++
		body := readBody(r)
		if body["username"] != testAdminUser || body["password"] != f.password {
			writeJSON(w, http.StatusUnauthorized, 401, "用户名或密码不对", nil)
			return
		}
		f.logins++
		access, refresh := issue()
		writeJSON(w, http.StatusOK, 200, "操作成功", map[string]string{"accessToken": access, "refreshToken": refresh})
		return
	case "POST /api/v1/auth/refresh":
		f.renewAttempts++
		body := readBody(r)
		if f.refresh == "" || body["refreshToken"] != f.refresh {
			writeJSON(w, http.StatusUnauthorized, 401, "登录已失效，请重新登录", nil)
			return
		}
		f.renews++
		access, refresh := issue()
		writeJSON(w, http.StatusOK, 200, "操作成功", map[string]string{"accessToken": access, "refreshToken": refresh})
		return
	}
	if r.URL.Path == "/api/v1/keys" {
		f.keyHits++
	}
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		writeJSON(w, http.StatusUnauthorized, 401, "登录已失效，请重新登录", nil)
		return
	}
	if r.Method == "POST" && r.URL.Path == "/api/v1/keys" {
		raw, _ := io.ReadAll(r.Body)
		f.keyBodies = append(f.keyBodies, string(raw))
		writeJSON(w, http.StatusOK, 200, "操作成功", map[string]any{
			"accessKey": "AKTEST00000000000002", "secretKey": "SKTEST000000000000000000000000000002",
			"name": "app", "enabled": true,
		})
		return
	}
	if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/buckets/") {
		if f.lookupStatus != 0 {
			writeJSON(w, f.lookupStatus, f.lookupStatus, "没有权限", nil)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/buckets/")
		if !slices.Contains(f.buckets, name) || f.raceOnCreate {
			writeJSON(w, http.StatusNotFound, 404, "存储桶不存在", nil)
			return
		}
		writeJSON(w, http.StatusOK, 200, "操作成功", nil)
		return
	}
	if r.Method == "POST" && r.URL.Path == "/api/v1/buckets" {
		raw, _ := io.ReadAll(r.Body)
		f.bucketBodies = append(f.bucketBodies, string(raw))
		if f.createStatus != 0 {
			writeJSON(w, f.createStatus, f.createStatus, "服务端出了点问题", nil)
			return
		}
		if slices.Contains(f.buckets, nameOf(raw)) || f.raceOnCreate {
			writeJSON(w, http.StatusConflict, 409, "桶已存在", nil)
			return
		}
		f.buckets = append(f.buckets, nameOf(raw))
		writeJSON(w, http.StatusOK, 200, "操作成功", nil)
		return
	}
	writeJSON(w, http.StatusOK, 200, "操作成功", nil)
}

// nameOf 取出建存储桶请求体里的 name。
func nameOf(body []byte) string {
	var req struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(body, &req)
	return req.Name
}

// expire 作废当前的访问令牌，相当于登录状态过期了。
func (f *fakeAdmin) expire() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token = "expired"
}

// dropSession 作废整个登录状态，续期也续不回来。
func (f *fakeAdmin) dropSession() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token, f.refresh = "expired", ""
}

func (f *fakeAdmin) counts() (logins, renews, keyCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logins, f.renews, f.keyHits
}

func (f *fakeAdmin) attempts() (loginAttempts, renewAttempts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loginAttempts, f.renewAttempts
}

func newAdminClient(t *testing.T, f *fakeAdmin) (*arkos.Client, string) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := arkos.New("", testAK, testSK, arkos.Options{AdminEndpoint: srv.URL, AdminUser: testAdminUser, AdminPassword: testAdminPassword})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c, srv.URL
}

func testKeyRequest(days int) arkos.CreateKeyRequest {
	return arkos.CreateKeyRequest{
		Name:        "app",
		Grants:      []arkos.Grant{{Bucket: "sdk-bucket", Perm: "readwrite"}},
		ExpiresDays: days,
	}
}

func TestCreateKeySendsExpiresAt(t *testing.T) {
	f := &fakeAdmin{password: testAdminPassword}
	c, _ := newAdminClient(t, f)

	before := time.Now()
	for _, days := range []int{7, 0} {
		key, err := c.CreateKey(context.Background(), testKeyRequest(days))
		if err != nil {
			t.Fatalf("CreateKey(%d days): %v", days, err)
		}
		if key.AccessKey != "AKTEST00000000000002" || key.SecretKey == "" {
			t.Errorf("CreateKey(%d days) = %+v", days, key)
		}
	}
	after := time.Now()

	f.mu.Lock()
	bodies := append([]string(nil), f.keyBodies...)
	f.mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("server got %d key requests, want 2", len(bodies))
	}

	var withExpiry map[string]any
	if err := json.Unmarshal([]byte(bodies[0]), &withExpiry); err != nil {
		t.Fatalf("body: %v", err)
	}
	raw, ok := withExpiry["expiresAt"].(string)
	if !ok {
		t.Fatalf("body has no expiresAt: %s", bodies[0])
	}
	expiresAt, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("expiresAt = %q: %v", raw, err)
	}
	// 服务端收到的秒级时间戳，和这里的纳秒级时间比要留出一秒的余量
	sevenDays := 7 * 24 * time.Hour
	if expiresAt.Before(before.Add(sevenDays-time.Second)) || expiresAt.After(after.Add(sevenDays)) {
		t.Errorf("expiresAt = %s, want about seven days from now", raw)
	}
	if _, has := withExpiry["expiresDays"]; has {
		t.Errorf("body still carries expiresDays: %s", bodies[0])
	}

	var withoutExpiry map[string]any
	if err := json.Unmarshal([]byte(bodies[1]), &withoutExpiry); err != nil {
		t.Fatalf("body: %v", err)
	}
	if _, has := withoutExpiry["expiresAt"]; has {
		t.Errorf("a key without expiry must not send expiresAt: %s", bodies[1])
	}
	if got := withoutExpiry["grants"].([]any)[0].(map[string]any)["bucket"]; got != "sdk-bucket" {
		t.Errorf("grants = %v", withoutExpiry["grants"])
	}
}

func TestAdminRenewsExpiredTokenWithoutNewLogin(t *testing.T) {
	f := &fakeAdmin{password: testAdminPassword}
	c, _ := newAdminClient(t, f)
	ctx := context.Background()

	if _, err := c.CreateKey(ctx, testKeyRequest(0)); err != nil {
		t.Fatalf("first CreateKey: %v", err)
	}
	f.expire()
	if _, err := c.CreateKey(ctx, testKeyRequest(0)); err != nil {
		t.Fatalf("CreateKey after the token expired: %v", err)
	}
	// 第二次调用先被拒绝一次，换到新令牌后重试成功
	if logins, renews, keyCalls := f.counts(); logins != 1 || renews != 1 || keyCalls != 3 {
		t.Errorf("logins = %d, renews = %d, key calls = %d; want 1, 1, 3", logins, renews, keyCalls)
	}
}

func TestAdminReloginsWhenSessionIsGone(t *testing.T) {
	f := &fakeAdmin{password: testAdminPassword}
	c, _ := newAdminClient(t, f)
	ctx := context.Background()

	if _, err := c.CreateKey(ctx, testKeyRequest(0)); err != nil {
		t.Fatalf("first CreateKey: %v", err)
	}
	f.dropSession()
	if _, err := c.CreateKey(ctx, testKeyRequest(0)); err != nil {
		t.Fatalf("CreateKey after the session was dropped: %v", err)
	}
	if logins, renews, keyCalls := f.counts(); logins != 2 || renews != 0 || keyCalls != 3 {
		t.Errorf("logins = %d, renews = %d, key calls = %d; want 2, 0, 3", logins, renews, keyCalls)
	}
	if loginAttempts, renewAttempts := f.attempts(); loginAttempts != 2 || renewAttempts != 1 {
		t.Errorf("login attempts = %d, renew attempts = %d; want 2, 1", loginAttempts, renewAttempts)
	}
}

func TestAdminGivesUpWhenReloginFails(t *testing.T) {
	f := &fakeAdmin{password: testAdminPassword}
	c, _ := newAdminClient(t, f)
	ctx := context.Background()

	if _, err := c.CreateKey(ctx, testKeyRequest(0)); err != nil {
		t.Fatalf("first CreateKey: %v", err)
	}
	f.dropSession()
	f.mu.Lock()
	f.password = "changed"
	f.mu.Unlock()

	_, err := c.CreateKey(ctx, testKeyRequest(0))
	if err == nil || !strings.Contains(err.Error(), "用户名或密码不对") {
		t.Fatalf("CreateKey with a changed password = %v, want the server's message", err)
	}
	// 续期试了一次、重新登录试了一次，都不行就报错；重试零次，不会无限重试下去
	if logins, _, keyCalls := f.counts(); logins != 1 || keyCalls != 2 {
		t.Errorf("logins = %d, key calls = %d; want 1, 2", logins, keyCalls)
	}
	if loginAttempts, renewAttempts := f.attempts(); loginAttempts != 2 || renewAttempts != 1 {
		t.Errorf("login attempts = %d, renew attempts = %d; want 2, 1", loginAttempts, renewAttempts)
	}
}

func TestAdminWrongPasswordIsNotRetried(t *testing.T) {
	f := &fakeAdmin{password: "something else"}
	c, _ := newAdminClient(t, f)

	_, err := c.CreateKey(context.Background(), testKeyRequest(0))
	if err == nil || !strings.Contains(err.Error(), "用户名或密码不对") {
		t.Fatalf("CreateKey with a wrong password = %v, want the server's message", err)
	}
	if loginAttempts, _ := f.attempts(); loginAttempts != 1 {
		t.Errorf("login attempts = %d, want 1", loginAttempts)
	}
	if _, _, keyCalls := f.counts(); keyCalls != 0 {
		t.Errorf("key calls = %d, want 0", keyCalls)
	}
	var ae *arkos.AdminError
	if !errors.As(err, &ae) || ae.Status != 401 {
		t.Errorf("error = %v, want an AdminError with status 401", err)
	}
}

func TestAdminRenewIsSharedAcrossGoroutines(t *testing.T) {
	f := &fakeAdmin{password: testAdminPassword}
	c, _ := newAdminClient(t, f)
	ctx := context.Background()

	if _, err := c.CreateKey(ctx, testKeyRequest(0)); err != nil {
		t.Fatalf("first CreateKey: %v", err)
	}
	f.expire()

	const workers = 16
	var wg sync.WaitGroup
	errs := make([]error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = c.CreateKey(ctx, testKeyRequest(0))
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("worker %d: %v", i, err)
		}
	}
	// 16 个协程只触发一次续期、不产生新的登录。换令牌之前发起的请求被拒绝后各重试一次，
	// 之后发起的直接成功，所以建密钥接口的调用次数在 1 + 16 + 1 到 1 + 16 × 2 之间。
	if logins, renews, keyCalls := f.counts(); logins != 1 || renews != 1 || keyCalls < 18 || keyCalls > 33 {
		t.Errorf("logins = %d, renews = %d, key calls = %d; want 1, 1, 18-33", logins, renews, keyCalls)
	}
	if loginAttempts, renewAttempts := f.attempts(); loginAttempts != 1 || renewAttempts != 1 {
		t.Errorf("login attempts = %d, renew attempts = %d; want 1, 1", loginAttempts, renewAttempts)
	}
}
