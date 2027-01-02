// Command arkos-smoke 对着一个跑起来的 arkos 集群把常用功能过一遍，并核对以前写进去的数据还在不在。
//
// 每运行一次算一个阶段。阶段开头先按清单文件把以前写成的对象从每个节点读回来核对内容，然后换着
// 节点做一遍：内联对象、进卷的对象、范围读、覆盖、列举、分片上传、复制、批量删除、预签名链接、
// 并发写完立刻从别的节点读。写成的对象记在清单里，所以「停掉一台再起来」「整个集群重启」之后
// 各跑一个阶段，就能看出数据有没有丢、回来的节点补齐了没有。带 -cleanup 的最后一个阶段核对完
// 把清单里的存储桶和密钥删掉。bench/smoke-cluster.ps1 就是按这个顺序驱动它的。
//
// 输出只有 ASCII：每行以 PASS / FAIL / INFO / SUMMARY 开头；有不对的退出码是 1。
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	mrand "math/rand"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const readLimit = 128 << 20

func main() {
	var (
		endpoints = flag.String("endpoints", "", "数据口地址，逗号分隔，一台一个")
		admin     = flag.String("admin", "", "管理口地址，逗号分隔")
		user      = flag.String("user", "admin", "管理员用户名")
		password  = flag.String("password", "", "管理员密码")
		region    = flag.String("region", "us-east-1", "签名用的区域")
		manifest  = flag.String("manifest", "arkos-smoke-manifest.json", "清单文件")
		label     = flag.String("label", "phase", "这个阶段的名字")
		report    = flag.String("report", "", "把输出另存一份到这个文件")
		verify    = flag.Bool("verify-only", false, "只按清单核对，不写新数据")
		gone      = flag.Bool("expect-missing", false, "和 -verify-only 一起用：清单里的对象应当已经不在了，不在算对，还在的内容要完好")
		cleanup   = flag.Bool("cleanup", false, "核对完把清单里的存储桶和密钥删掉")
		limit     = flag.Int("limit", 0, "核对清单里的前 N 个对象就停（0 表示全部）")
		probe     = flag.Bool("probe", false, "只量每个节点上列存储桶、HEAD、GET 各要多久，不做功能检查")
		quick     = flag.Bool("quick", false, "只做「写完立刻从别的节点读」，对象不记进清单")
		burst     = flag.Int("burst", 8, "并发检查里每个线程写多少个对象")
	)
	flag.Parse()
	if *endpoints == "" || *admin == "" || *password == "" {
		flag.Usage()
		os.Exit(2)
	}
	out := io.Writer(os.Stdout)
	if *report != "" {
		f, err := os.Create(*report)
		if err != nil {
			fmt.Println("FAIL report", err)
			os.Exit(2)
		}
		defer f.Close()
		out = io.MultiWriter(os.Stdout, f)
	}
	s := &smoke{
		out: out, data: split(*endpoints), admin: split(*admin), user: *user, pass: *password,
		region: *region, label: *label, verifyOnly: *verify, limit: *limit, probe: *probe, quick: *quick, burst: *burst, known: map[string][]byte{},
		expectMissing: *gone,
		rng:           mrand.New(mrand.NewSource(time.Now().UnixNano())),
		// 不走系统代理：集群就在本机。
		client: &http.Client{Timeout: 2 * time.Minute, Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 32}},
	}
	var err error
	if s.m, err = loadManifest(*manifest); err != nil {
		fmt.Fprintln(out, "FAIL manifest", err)
		os.Exit(1)
	}
	if err = s.run(); err != nil {
		fmt.Fprintln(out, "FAIL setup", err)
		s.nfail++
	}
	if *cleanup {
		s.cleanupAll()
	}
	fmt.Fprintf(out, "INFO phase=%s nodes=%d manifest-objects=%d\n", s.label, len(s.data), len(s.m.Objects))
	fmt.Fprintf(out, "SUMMARY phase=%s pass=%d fail=%d\n", s.label, s.npass, s.nfail)
	if s.nfail > 0 {
		os.Exit(1)
	}
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.TrimRight(p, "/"))
		}
	}
	return out
}

// ---- 清单 ----

type object struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type manifest struct {
	Keys    []string `json:"accessKeys"`
	Buckets []string `json:"buckets"`
	Objects []object `json:"objects"`

	path  string
	byKey map[string]int
}

func loadManifest(file string) (*manifest, error) {
	m := &manifest{path: file, byKey: map[string]int{}}
	raw, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if err = json.Unmarshal(raw, m); err != nil {
			return nil, fmt.Errorf("manifest %s: %w", file, err)
		}
	}
	for i, o := range m.Objects {
		m.byKey[o.Bucket+"/"+o.Key] = i
	}
	return m, nil
}

func (m *manifest) put(o object) {
	k := o.Bucket + "/" + o.Key
	if i, ok := m.byKey[k]; ok {
		m.Objects[i] = o
		return
	}
	m.byKey[k] = len(m.Objects)
	m.Objects = append(m.Objects, o)
}

func (m *manifest) remove(bucket, key string) {
	k := bucket + "/" + key
	i, ok := m.byKey[k]
	if !ok {
		return
	}
	m.Objects = append(m.Objects[:i], m.Objects[i+1:]...)
	delete(m.byKey, k)
	for j := i; j < len(m.Objects); j++ {
		m.byKey[m.Objects[j].Bucket+"/"+m.Objects[j].Key] = j
	}
}

func (m *manifest) save() {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	tmp := m.path + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, m.path)
	}
}

// ---- 主流程 ----

type smoke struct {
	out           io.Writer
	data          []string
	admin         []string
	user, pass    string
	region        string
	token         string
	adminBase     string
	ak, sk        string
	bucket        string
	m             *manifest
	label         string
	verifyOnly    bool
	expectMissing bool // 清单里的对象应当已经不在了（从备份恢复之后核对备份之后写的那一批）
	limit         int
	probe         bool
	quick         bool // 只做并发检查
	burst         int  // 并发检查里每个线程写多少个
	client        *http.Client
	seq           atomic.Int64
	rng           *mrand.Rand
	rngMu         sync.Mutex
	mu            sync.Mutex
	npass, nfail  int
	known         map[string][]byte // 这个阶段写进去的内容：核对和复制时拿它比
}

func (s *smoke) run() error {
	// 核对旧数据和写新数据都要一把能读写所有存储桶的密钥，所以每个阶段都先登录、建密钥。
	if !s.login() {
		return errors.New("no admin endpoint could be logged in to")
	}
	if s.probe {
		s.probeTiming()
		return nil
	}
	s.verifyManifest()
	if s.verifyOnly {
		return nil
	}
	if s.bucket == "" {
		return errors.New("no bucket was created, nothing to write")
	}
	if s.quick {
		s.concurrent()
		return nil
	}
	s.inlineObject()
	s.volumeObject()
	s.overwrite()
	s.listing()
	s.multipart()
	s.copyObject()
	s.deletes()
	s.presigned()
	s.concurrent()
	s.m.save()
	return nil
}

func (s *smoke) next() int        { return int(s.seq.Add(1)-1) % len(s.data) }
func (s *smoke) off(i, d int) int { return (i + d) % len(s.data) }

func (s *smoke) rnd(n int) []byte {
	b := make([]byte, n)
	s.rngMu.Lock()
	_, _ = s.rng.Read(b) //nolint:gosec // 只是压数据，不用密码学随机
	s.rngMu.Unlock()
	return b
}

func (s *smoke) ok(name, format string, a ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.npass++
	fmt.Fprintf(s.out, "PASS %s %s\n", name, fmt.Sprintf(format, a...))
}

func (s *smoke) bad(name, format string, a ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nfail++
	fmt.Fprintf(s.out, "FAIL %s %s\n", name, fmt.Sprintf(format, a...))
}

func (s *smoke) check(name string, cond bool, format string, a ...any) bool {
	if cond {
		s.ok(name, format, a...)
	} else {
		s.bad(name, format, a...)
	}
	return cond
}

func host(u string) string { return strings.TrimPrefix(strings.TrimPrefix(u, "http://"), "https://") }

func brief(st int, h http.Header, body []byte) string {
	t := strings.Join(strings.Fields(string(body)), " ")
	if len(t) > 160 {
		t = t[:160] + "..."
	}
	return fmt.Sprintf("status=%d etag=%s body=%q", st, h.Get("ETag"), t)
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// call 发一个带签名的 S3 请求到第 node 台的数据口。
func (s *smoke) call(node int, method, bucket, key string, query url.Values, headers map[string]string, body []byte) (int, http.Header, []byte, error) {
	u := s.data[node] + objectPath(bucket, key)
	if len(query) > 0 {
		u += "?" + canonicalQuery(query)
	}
	req, err := http.NewRequest(method, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	payload := sha256Hex(body)
	now := time.Now().UTC()
	amzDate, dateStamp := now.Format("20060102T150405Z"), now.Format("20060102")
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.region)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payload)
	canon := strings.Join([]string{method, objectPath(bucket, key), canonicalQuery(query),
		fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", req.URL.Host, payload, amzDate),
		"host;x-amz-content-sha256;x-amz-date", payload}, "\n")
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, sha256Hex([]byte(canon))}, "\n")
	sig := hex.EncodeToString(hmacSHA256(signingKey(s.sk, dateStamp, s.region), []byte(sts)))
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=%s", s.ak, scope, sig))
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, readLimit))
	return resp.StatusCode, resp.Header, data, err
}

// presign 照 sdk/go 的做法算一个预签名地址；之后用它发请求时不带 Authorization 头。
func (s *smoke) presign(node int, method, bucket, key string, expires time.Duration) string {
	now := time.Now().UTC()
	amzDate, dateStamp := now.Format("20060102T150405Z"), now.Format("20060102")
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.region)
	raw := objectPath(bucket, key)
	q := url.Values{
		"X-Amz-Algorithm":     {"AWS4-HMAC-SHA256"},
		"X-Amz-Credential":    {s.ak + "/" + scope},
		"X-Amz-Date":          {amzDate},
		"X-Amz-Expires":       {strconv.FormatInt(int64(expires.Seconds()), 10)},
		"X-Amz-SignedHeaders": {"host"},
	}
	cq := canonicalQuery(q)
	canon := strings.Join([]string{method, raw, cq, "host:" + host(s.data[node]) + "\n", "host", "UNSIGNED-PAYLOAD"}, "\n")
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, sha256Hex([]byte(canon))}, "\n")
	sig := hex.EncodeToString(hmacSHA256(signingKey(s.sk, dateStamp, s.region), []byte(sts)))
	return s.data[node] + raw + "?" + cq + "&X-Amz-Signature=" + sig
}

func (s *smoke) plain(method, u string, body []byte) (int, http.Header, []byte, error) {
	req, err := http.NewRequest(method, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, readLimit))
	return resp.StatusCode, resp.Header, data, err
}

func (s *smoke) adminCall(node, method, api string, body any) (bool, []byte, error) {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, node+api, r)
	if err != nil {
		return false, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.token != "" && api != "/api/v1/auth/login" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return false, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return false, nil, err
	}
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err = json.Unmarshal(raw, &env); err != nil {
		return false, raw, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if resp.StatusCode >= 300 || env.Code != 200 {
		return false, raw, fmt.Errorf("HTTP %d code=%d: %s", resp.StatusCode, env.Code, env.Msg)
	}
	return true, env.Data, nil
}

// login 在管理口上登录，建一把能读写所有存储桶的密钥；要写数据的阶段再建一个存储桶。
func (s *smoke) login() bool {
	var last error
	for _, a := range s.admin {
		ok, data, err := s.adminCall(a, http.MethodPost, "/api/v1/auth/login", map[string]string{"username": s.user, "password": s.pass})
		if err != nil || !ok {
			if err == nil {
				err = errors.New("login refused")
			}
			last = err
			continue
		}
		var vo struct {
			AccessToken string `json:"accessToken"`
		}
		if err = json.Unmarshal(data, &vo); err != nil || vo.AccessToken == "" {
			last = fmt.Errorf("login reply from %s: %v", host(a), err)
			continue
		}
		s.token, s.adminBase = vo.AccessToken, a
		s.clusterInfo()
		s.newKey()
		if !s.verifyOnly && !s.probe {
			s.newBucket()
		}
		return s.ak != ""
	}
	fmt.Fprintf(s.out, "INFO no admin endpoint accepted the login: %v\n", last)
	s.bad("login", "all %d admin endpoints refused", len(s.admin))
	return false
}

func (s *smoke) clusterInfo() {
	for _, a := range s.admin {
		ok, data, err := s.adminCall(a, http.MethodGet, "/api/v1/cluster", nil)
		if err != nil || !ok {
			s.bad("cluster."+host(a), "%v", err)
			continue
		}
		var ci struct {
			NodeID   string `json:"nodeId"`
			LeaderID string `json:"leaderId"`
			Health   struct {
				Shards, UnderReplicated, Unavailable, Volumes, VolumesBehind int
			} `json:"health"`
			Nodes []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"nodes"`
		}
		if err = json.Unmarshal(data, &ci); err != nil {
			s.bad("cluster."+host(a), "%v", err)
			continue
		}
		var nodes []string
		for _, n := range ci.Nodes {
			nodes = append(nodes, n.ID+":"+n.Status)
		}
		s.check("cluster."+host(a), ci.Health.Unavailable == 0 && ci.Health.VolumesBehind == 0,
			"self=%s leader=%s nodes=%s shards=%d underReplicated=%d unavailable=%d volumes=%d volumesBehind=%d",
			ci.NodeID, ci.LeaderID, strings.Join(nodes, ","), ci.Health.Shards, ci.Health.UnderReplicated, ci.Health.Unavailable, ci.Health.Volumes, ci.Health.VolumesBehind)
	}
}

func (s *smoke) newKey() {
	var key struct {
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
	}
	ok, data, err := s.adminCall(s.adminBase, http.MethodPost, "/api/v1/keys", map[string]any{
		"name":   "smoke-" + s.label + "-" + hex.EncodeToString(randBytes(3)),
		"grants": []map[string]string{{"bucket": "*", "perm": "readwrite"}},
	})
	if !s.check("setup.key", ok, "%v %s", err, data) {
		return
	}
	if err = json.Unmarshal(data, &key); err != nil || key.AccessKey == "" || key.SecretKey == "" {
		s.bad("setup.key", "reply without accessKey/secretKey: %v", err)
		return
	}
	s.ak, s.sk = key.AccessKey, key.SecretKey
	s.m.Keys = append(s.m.Keys, s.ak)
	s.m.save()
}

func (s *smoke) newBucket() {
	s.bucket = "smoke-" + hex.EncodeToString(randBytes(3))
	ok, data, err := s.adminCall(s.adminBase, http.MethodPost, "/api/v1/buckets", map[string]any{
		"name": s.bucket, "publicRead": false, "quotaBytes": 0,
	})
	if !s.check("setup.bucket", ok, "%s: %v %s", s.bucket, err, data) {
		s.bucket = ""
		return
	}
	s.m.Buckets = append(s.m.Buckets, s.bucket)
	s.m.save()
}

// verifyManifest 把清单里的对象从每台节点各读一遍：先 HEAD 比大小，再整个读回来比内容。
func (s *smoke) verifyManifest() {
	list := s.m.Objects
	if s.limit > 0 && s.limit < len(list) {
		list = list[:s.limit]
	}
	if len(list) == 0 {
		fmt.Fprintln(s.out, "INFO manifest is empty, nothing to verify from earlier phases")
		return
	}
	for i := range s.data {
		var bad, slow []string
		var total time.Duration
		gone := 0
		for _, o := range list {
			t0 := time.Now()
			st, h, body, err := s.call(i, http.MethodHead, o.Bucket, o.Key, nil, nil, nil)
			head := time.Since(t0)
			t0 = time.Now()
			st, h, body, err = s.call(i, http.MethodGet, o.Bucket, o.Key, nil, nil, nil)
			get := time.Since(t0)
			total += head + get
			if head > time.Second || get > time.Second {
				slow = append(slow, fmt.Sprintf("%s/%s: HEAD %s, GET %s", o.Bucket, o.Key, head.Round(time.Millisecond), get.Round(time.Millisecond)))
			}
			if s.expectMissing && err == nil && st == http.StatusNotFound {
				gone++
				continue
			}
			if err != nil || st != 200 || sha256Hex(body) != o.SHA256 {
				bad = append(bad, fmt.Sprintf("%s/%s: GET %v %s", o.Bucket, o.Key, err, brief(st, h, body)))
			}
		}
		if s.expectMissing {
			s.check("manifest."+host(s.data[i]), len(bad) == 0, "checked %d objects in %s, gone %d, still present %d, unreadable %d, requests over 1s %d",
				len(list), total.Round(time.Millisecond), gone, len(list)-gone-len(bad), len(bad), len(slow))
		} else {
			s.check("manifest."+host(s.data[i]), len(bad) == 0, "checked %d objects in %s, mismatched %d, requests over 1s %d",
				len(list), total.Round(time.Millisecond), len(bad), len(slow))
		}
		for n, b := range bad {
			if n == 5 {
				fmt.Fprintln(s.out, "INFO   ...")
				break
			}
			fmt.Fprintln(s.out, "INFO   "+b)
		}
		for n, b := range slow {
			if n == 5 {
				fmt.Fprintln(s.out, "INFO   ...")
				break
			}
			fmt.Fprintln(s.out, "INFO   slow: "+b)
		}
	}
}

// probeTiming 量每个节点上「列存储桶」（只读根分区）和 HEAD、GET（读对象分区和数据）各要多久，各三次。
// 哪个节点慢、慢在元数据还是数据，看这几行就能分清。
func (s *smoke) probeTiming() {
	objs := s.m.Objects
	if len(objs) > 3 {
		objs = objs[:3]
	}
	if len(objs) == 0 {
		// 清单是空的：临时写一个来量。
		s.newBucket()
		if s.bucket == "" || !s.put(s.next(), "probe.bin", s.rnd(20<<10), nil) {
			return
		}
		objs = s.m.Objects[len(s.m.Objects)-1:]
	}
	short := func(err error) string {
		if err == nil {
			return ""
		}
		t := err.Error()
		if len(t) > 60 {
			t = t[:60]
		}
		return " (" + t + ")"
	}
	for i := range s.data {
		timed := func(name string, fn func() (int, error)) {
			var ms []string
			for n := 0; n < 3; n++ {
				t0 := time.Now()
				st, err := fn()
				ms = append(ms, fmt.Sprintf("%s=%d%s", time.Since(t0).Round(time.Millisecond), st, short(err)))
			}
			fmt.Fprintf(s.out, "INFO probe node=%s %s: %s\n", host(s.data[i]), name, strings.Join(ms, ", "))
		}
		timed("list-buckets", func() (int, error) {
			st, _, _, err := s.call(i, http.MethodGet, "", "", nil, nil, nil)
			return st, err
		})
		for _, o := range objs {
			timed("head "+o.Bucket+"/"+o.Key, func() (int, error) {
				st, _, _, err := s.call(i, http.MethodHead, o.Bucket, o.Key, nil, nil, nil)
				return st, err
			})
			timed("get "+o.Bucket+"/"+o.Key, func() (int, error) {
				st, _, _, err := s.call(i, http.MethodGet, o.Bucket, o.Key, nil, nil, nil)
				return st, err
			})
		}
	}
}

// cleanupAll 删掉清单里的存储桶（连里面的对象）和密钥，清单清空。
func (s *smoke) cleanupAll() {
	for _, b := range s.m.Buckets {
		keys := s.listAll(b)
		for start := 0; start < len(keys); start += 100 {
			s.batchDelete(s.next(), b, keys[start:min(start+100, len(keys))])
		}
		ok, data, err := s.adminCall(s.adminBase, http.MethodDelete, "/api/v1/buckets/"+b, nil)
		s.check("cleanup.bucket "+b, ok, "%v %s", err, data)
	}
	for _, k := range s.m.Keys {
		ok, data, err := s.adminCall(s.adminBase, http.MethodDelete, "/api/v1/keys/"+k, nil)
		s.check("cleanup.key "+k, ok, "%v %s", err, data)
	}
	s.m.Buckets, s.m.Keys, s.m.Objects = nil, nil, nil
	s.m.byKey = map[string]int{}
	s.m.save()
}

// ---- 功能检查 ----

type listResult struct {
	IsTruncated bool     `xml:"IsTruncated"`
	Next        string   `xml:"NextContinuationToken"`
	Keys        []string `xml:"Contents>Key"`
	Prefixes    []string `xml:"CommonPrefixes>Prefix"`
}

type initiateResult struct {
	UploadID string `xml:"UploadId"`
}

type uploadsResult struct {
	Uploads []struct {
		Key      string `xml:"Key"`
		UploadID string `xml:"UploadId"`
	} `xml:"Upload"`
}

type partsResult struct {
	Parts []struct {
		Number int    `xml:"PartNumber"`
		ETag   string `xml:"ETag"`
		Size   int64  `xml:"Size"`
	} `xml:"Part"`
}

type completeResult struct {
	ETag string `xml:"ETag"`
}

type copyResult struct {
	ETag string `xml:"ETag"`
}

type deleteResult struct {
	Deleted []string `xml:"Deleted>Key"`
	Errors  []struct {
		Key  string `xml:"Key"`
		Code string `xml:"Code"`
	} `xml:"Error"`
}

type completeDoc struct {
	XMLName xml.Name `xml:"CompleteMultipartUpload"`
	Parts   []struct {
		Number int    `xml:"PartNumber"`
		ETag   string `xml:"ETag"`
	} `xml:"Part"`
}

type deleteDoc struct {
	XMLName xml.Name `xml:"Delete"`
	Objects []struct {
		Key string `xml:"Key"`
	} `xml:"Object"`
}

func (s *smoke) put(node int, key string, body []byte, headers map[string]string) bool {
	st, h, b, err := s.call(node, http.MethodPut, s.bucket, key, nil, headers, body)
	if !s.check("put "+key, err == nil && st == 200, "to %s: %v %s", host(s.data[node]), err, brief(st, h, b)) {
		return false
	}
	s.m.put(object{s.bucket, key, int64(len(body)), sha256Hex(body)})
	s.known[key] = body
	return true
}

func (s *smoke) getIs(node int, key string, want []byte, name string) bool {
	st, h, got, err := s.call(node, http.MethodGet, s.bucket, key, nil, nil, nil)
	return s.check(name, err == nil && st == 200 && bytes.Equal(got, want),
		"from %s: %v %s, want %d bytes", host(s.data[node]), err, brief(st, h, got), len(want))
}

func (s *smoke) list(node int, q url.Values) (listResult, bool) {
	st, h, body, err := s.call(node, http.MethodGet, s.bucket, "", q, nil, nil)
	var lr listResult
	if err != nil || st != 200 {
		s.bad("list "+host(s.data[node]), "%v %s", err, brief(st, h, body))
		return lr, false
	}
	if err = xml.Unmarshal(body, &lr); err != nil {
		s.bad("list "+host(s.data[node]), "%v", err)
		return lr, false
	}
	return lr, true
}

func (s *smoke) listAll(bucket string) []string {
	var keys []string
	token := ""
	for pages := 0; pages < 1000; pages++ {
		q := url.Values{"list-type": {"2"}, "max-keys": {"1000"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		st, h, body, err := s.call(s.next(), http.MethodGet, bucket, "", q, nil, nil)
		var lr listResult
		if err != nil || st != 200 || xml.Unmarshal(body, &lr) != nil {
			s.bad("cleanup.list "+bucket, "%v %s", err, brief(st, h, body))
			return keys
		}
		keys = append(keys, lr.Keys...)
		if !lr.IsTruncated || lr.Next == "" {
			return keys
		}
		token = lr.Next
	}
	return keys
}

// batchDelete 一次删掉最多 100 个对象。S3 规定这个请求必须带 Content-MD5。
func (s *smoke) batchDelete(node int, bucket string, keys []string) deleteResult {
	var doc deleteDoc
	for _, k := range keys {
		doc.Objects = append(doc.Objects, struct {
			Key string `xml:"Key"`
		}{k})
	}
	raw, _ := xml.Marshal(doc)
	sum := md5.Sum(raw)
	q := url.Values{"delete": {""}}
	st, h, body, err := s.call(node, http.MethodPost, bucket, "", q, map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])}, raw)
	var res deleteResult
	if err != nil || st != 200 {
		s.bad("delete.batch "+bucket, "on %s: %v %s", host(s.data[node]), err, brief(st, h, body))
		return res
	}
	if err = xml.Unmarshal(body, &res); err != nil {
		s.bad("delete.batch "+bucket, "%v", err)
	}
	return res
}

// inlineObject 写一个不到 64 KiB 的对象（连数据带元数据记在一起，不进卷），对象名里带空格和中文。
func (s *smoke) inlineObject() {
	const key = "inline/hello 文档.txt"
	body := s.rnd(20 << 10)
	i := s.next()
	if !s.put(i, key, body, map[string]string{"Content-Type": "text/plain", "X-Amz-Meta-Owner": "smoke", "X-Amz-Meta-Kind": "inline"}) {
		return
	}
	j, k := s.off(i, 1), s.off(i, 2)
	st, h, b, err := s.call(j, http.MethodHead, s.bucket, key, nil, nil, nil)
	s.check("inline.head", err == nil && st == 200 && h.Get("Content-Length") == strconv.Itoa(len(body)) &&
		h.Get("Content-Type") == "text/plain" && h.Get("X-Amz-Meta-Owner") == "smoke" && h.Get("X-Amz-Meta-Kind") == "inline",
		"from %s: %v %s", host(s.data[j]), err, brief(st, h, b))
	s.getIs(k, key, body, "inline.get")

	st, h, got, err := s.call(i, http.MethodGet, s.bucket, key, nil, map[string]string{"Range": "bytes=100-199"}, nil)
	s.check("inline.range", err == nil && st == 206 && bytes.Equal(got, body[100:200]), "from %s: %v %s", host(s.data[i]), err, brief(st, h, got))
	st, h, got, err = s.call(j, http.MethodGet, s.bucket, key, nil, map[string]string{"Range": "bytes=-50"}, nil)
	s.check("inline.range-suffix", err == nil && st == 206 && bytes.Equal(got, body[len(body)-50:]), "from %s: %v %s", host(s.data[j]), err, brief(st, h, got))

	if etag := h.Get("ETag"); etag != "" {
		st, h, b, err = s.call(k, http.MethodGet, s.bucket, key, nil, map[string]string{"If-None-Match": etag}, nil)
		s.check("inline.if-none-match", err == nil && st == 304, "from %s: %v %s", host(s.data[k]), err, brief(st, h, b))
	}
	st, h, b, err = s.call(i, http.MethodGet, s.bucket, "no-such/key.txt", nil, nil, nil)
	s.check("get-missing", err == nil && st == 404 && strings.Contains(string(b), "<Code>NoSuchKey</Code>"), "from %s: %v %s", host(s.data[i]), err, brief(st, h, b))
}

// volumeObject 写一个 20 MiB 的对象：每 8 MiB 一块追加进卷，一共三块。
func (s *smoke) volumeObject() {
	const key = "volume/big.bin"
	body := s.rnd(20 << 20)
	i := s.next()
	if !s.put(i, key, body, map[string]string{"Content-Type": "application/octet-stream"}) {
		return
	}
	j, k := s.off(i, 1), s.off(i, 2)
	s.getIs(j, key, body, "volume.get")
	st, h, b, err := s.call(k, http.MethodHead, s.bucket, key, nil, nil, nil)
	s.check("volume.head", err == nil && st == 200 && h.Get("Content-Length") == strconv.Itoa(len(body)), "from %s: %v %s", host(s.data[k]), err, brief(st, h, b))

	// 8 MiB 是 8388608：这一段横跨第二块和第三块
	lo, hi := 8388608-100, 8388608+100
	st, h, got, err := s.call(i, http.MethodGet, s.bucket, key, nil, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", lo, hi)}, nil)
	s.check("volume.range-cross-block", err == nil && st == 206 && bytes.Equal(got, body[lo:hi+1]), "from %s: %v %s", host(s.data[i]), err, brief(st, h, got))
	st, h, got, err = s.call(j, http.MethodGet, s.bucket, key, nil, map[string]string{"Range": "bytes=0-0"}, nil)
	s.check("volume.range-first-byte", err == nil && st == 206 && bytes.Equal(got, body[:1]), "from %s: %v %s", host(s.data[j]), err, brief(st, h, got))
	st, h, got, err = s.call(k, http.MethodGet, s.bucket, key, nil, map[string]string{"Range": "bytes=-1"}, nil)
	s.check("volume.range-last-byte", err == nil && st == 206 && bytes.Equal(got, body[len(body)-1:]), "from %s: %v %s", host(s.data[k]), err, brief(st, h, got))
}

// overwrite 同一个对象名反复覆盖：进卷的缩成内联的、再涨回卷里；内联的涨过 64 KiB、再缩回来。
func (s *smoke) overwrite() {
	const big, small = "volume/big.bin", "inline/hello 文档.txt"
	mid := s.rnd(10 << 10)
	if s.put(s.next(), big, mid, nil) {
		s.getIs(s.next(), big, mid, "overwrite.volume-to-inline")
	}
	again := s.rnd(5 << 20)
	if s.put(s.next(), big, again, nil) {
		s.getIs(s.next(), big, again, "overwrite.inline-to-volume")
	}
	over := s.rnd(70 << 10)
	if s.put(s.next(), small, over, map[string]string{"Content-Type": "application/x-overwritten", "X-Amz-Meta-Owner": "smoke2"}) {
		s.getIs(s.next(), small, over, "overwrite.inline-grows")
	}
	back := s.rnd(30 << 10)
	if s.put(s.next(), small, back, map[string]string{"Content-Type": "text/plain", "X-Amz-Meta-Owner": "smoke", "X-Amz-Meta-Kind": "inline"}) {
		s.getIs(s.next(), small, back, "overwrite.inline-shrinks")
	}
}

func (s *smoke) listing() {
	keys := []string{"list/top.txt", "list/sub/e.txt", "list/sub/d.txt", "list/b.txt", "list/a.txt"}
	for n, k := range keys {
		if !s.put(n%len(s.data), k, []byte("item "+k), nil) {
			return
		}
	}
	lr, ok := s.list(s.next(), url.Values{"list-type": {"2"}, "prefix": {"list/"}, "delimiter": {"/"}})
	sort.Strings(lr.Keys)
	sort.Strings(lr.Prefixes)
	s.check("list.delimiter", ok && strings.Join(lr.Keys, ",") == "list/a.txt,list/b.txt,list/top.txt" && strings.Join(lr.Prefixes, ",") == "list/sub/",
		"keys=%v prefixes=%v", lr.Keys, lr.Prefixes)

	// 每页两个，一页一页翻到底
	var got []string
	token, pages := "", 0
	for ok && pages < 6 {
		q := url.Values{"list-type": {"2"}, "prefix": {"list/"}, "max-keys": {"2"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		var page listResult
		if page, ok = s.list(s.next(), q); !ok {
			break
		}
		pages++
		got = append(got, page.Keys...)
		if !page.IsTruncated || page.Next == "" {
			break
		}
		token = page.Next
	}
	s.check("list.paginate", ok && pages == 3 && strings.Join(got, "|") == "list/a.txt|list/b.txt|list/sub/d.txt|list/sub/e.txt|list/top.txt",
		"pages=%d keys=%v", pages, got)

	// 不带 list-type 的老写法也还认
	q := url.Values{"prefix": {"list/sub/"}}
	var v1 listResult
	if v1, ok = s.list(s.next(), q); ok {
		sort.Strings(v1.Keys)
	}
	s.check("list.v1", ok && strings.Join(v1.Keys, ",") == "list/sub/d.txt,list/sub/e.txt", "keys=%v", v1.Keys)
}

func (s *smoke) multipart() {
	const key = "mp/movie.bin"
	i := s.next()
	st, h, body, err := s.call(i, http.MethodPost, s.bucket, key, url.Values{"uploads": {""}}, map[string]string{"Content-Type": "video/x-smoke"}, nil)
	var init initiateResult
	if !s.check("mp.initiate", err == nil && st == 200 && xml.Unmarshal(body, &init) == nil && init.UploadID != "",
		"on %s: %v %s", host(s.data[i]), err, brief(st, h, body)) {
		return
	}
	up := url.Values{"uploadId": {init.UploadID}}

	// 正在进行的分片上传列得出来
	j := s.off(i, 1)
	st, h, body, err = s.call(j, http.MethodGet, s.bucket, "", url.Values{"uploads": {""}}, nil, nil)
	var ups uploadsResult
	found := false
	if err == nil && st == 200 && xml.Unmarshal(body, &ups) == nil {
		for _, u := range ups.Uploads {
			if u.Key == key && u.UploadID == init.UploadID {
				found = true
			}
		}
	}
	s.check("mp.list-uploads", found, "from %s: %v %s", host(s.data[j]), err, brief(st, h, body))

	// 四片：5 MiB、5 MiB、5 MiB、1 MiB，每片换一台传
	sizes := []int{5 << 20, 5 << 20, 5 << 20, 1 << 20}
	var doc completeDoc
	var all []byte
	for n, size := range sizes {
		part := s.rnd(size)
		node := s.next()
		q := url.Values{"partNumber": {strconv.Itoa(n + 1)}, "uploadId": {init.UploadID}}
		st, h, b, err := s.call(node, http.MethodPut, s.bucket, key, q, nil, part)
		etag := h.Get("ETag")
		if !s.check(fmt.Sprintf("mp.upload-part-%d", n+1), err == nil && st == 200 && etag != "",
			"to %s: %v %s", host(s.data[node]), err, brief(st, h, b)) {
			return
		}
		doc.Parts = append(doc.Parts, struct {
			Number int    `xml:"PartNumber"`
			ETag   string `xml:"ETag"`
		}{n + 1, etag})
		all = append(all, part...)
	}

	st, h, body, err = s.call(i, http.MethodGet, s.bucket, key, url.Values{"uploadId": {init.UploadID}}, nil, nil)
	var pr partsResult
	if err == nil && st == 200 {
		_ = xml.Unmarshal(body, &pr)
	}
	sizesOK := len(pr.Parts) == len(sizes)
	for n, p := range pr.Parts {
		if n < len(sizes) && p.Size != int64(sizes[n]) {
			sizesOK = false
		}
	}
	s.check("mp.list-parts", sizesOK, "from %s: %v %d parts %v", host(s.data[i]), err, len(pr.Parts), pr.Parts)

	// 从另一台合并
	raw, _ := xml.Marshal(doc)
	j = s.off(i, 1)
	st, h, body, err = s.call(j, http.MethodPost, s.bucket, key, up, nil, raw)
	var done completeResult
	if !s.check("mp.complete", err == nil && st == 200 && xml.Unmarshal(body, &done) == nil && strings.Contains(done.ETag, "-4"),
		"on %s: %v %s", host(s.data[j]), err, brief(st, h, body)) {
		return
	}
	s.m.put(object{s.bucket, key, int64(len(all)), sha256Hex(all)})
	s.known[key] = all
	s.getIs(s.off(i, 2), key, all, "mp.get")
	st, h, _, err = s.call(i, http.MethodHead, s.bucket, key, nil, nil, nil)
	s.check("mp.content-type", err == nil && st == 200 && h.Get("Content-Type") == "video/x-smoke", "from %s: %v status=%d", host(s.data[i]), err, st)

	// 第二个上传传一片就放弃：放弃之后这片就列不出来了
	i = s.next()
	st, h, body, err = s.call(i, http.MethodPost, s.bucket, "mp/discard.bin", url.Values{"uploads": {""}}, nil, nil)
	var second initiateResult
	if err != nil || st != 200 || xml.Unmarshal(body, &second) != nil || second.UploadID == "" {
		s.bad("mp.second-initiate", "on %s: %v %s", host(s.data[i]), err, brief(st, h, body))
		return
	}
	discard := url.Values{"uploadId": {second.UploadID}}
	j = s.off(i, 1)
	st, h, b, err := s.call(j, http.MethodPut, s.bucket, "mp/discard.bin", url.Values{"partNumber": {"1"}, "uploadId": {second.UploadID}}, nil, s.rnd(5<<20))
	s.check("mp.second-part", err == nil && st == 200, "to %s: %v %s", host(s.data[j]), err, brief(st, h, b))
	k := s.off(i, 2)
	st, _, _, err = s.call(k, http.MethodDelete, s.bucket, "mp/discard.bin", discard, nil, nil)
	s.check("mp.abort", err == nil && st == 204, "on %s: %v status=%d", host(s.data[k]), err, st)
	st, h, b, err = s.call(s.off(i, 1), http.MethodGet, s.bucket, "mp/discard.bin", discard, nil, nil)
	s.check("mp.aborted-gone", err == nil && st == 404 && strings.Contains(string(b), "NoSuchUpload"), "status=%d %v %s", st, err, brief(st, h, b))
}

// copySource 是 x-amz-copy-source 的写法：/源桶/源对象名，对象名转义一层。
func copySource(bucket, key string) string {
	parts := strings.Split(strings.TrimLeft(path.Clean("/"+key), "/"), "/")
	for i, p := range parts {
		parts[i] = awsEncode(p)
	}
	return "/" + awsEncode(bucket) + "/" + strings.Join(parts, "/")
}

func (s *smoke) copyObject() {
	const src = "inline/hello 文档.txt"
	i := s.next()
	st, h, b, err := s.call(i, http.MethodPut, s.bucket, "copy/inline.txt", nil, map[string]string{
		"X-Amz-Copy-Source": copySource(s.bucket, src), "X-Amz-Metadata-Directive": "REPLACE",
		"Content-Type": "text/copy", "X-Amz-Meta-Owner": "copy",
	}, nil)
	var cr copyResult
	if s.check("copy.inline", err == nil && st == 200 && xml.Unmarshal(b, &cr) == nil && cr.ETag != "",
		"on %s: %v %s", host(s.data[i]), err, brief(st, h, b)) {
		s.m.put(object{s.bucket, "copy/inline.txt", int64(len(s.known[src])), sha256Hex(s.known[src])})
		s.getIs(s.off(i, 1), "copy/inline.txt", s.known[src], "copy.inline-read")
		st, h, _, err = s.call(s.off(i, 2), http.MethodHead, s.bucket, "copy/inline.txt", nil, nil, nil)
		s.check("copy.replace-metadata", err == nil && st == 200 && h.Get("Content-Type") == "text/copy" && h.Get("X-Amz-Meta-Owner") == "copy",
			"from %s: %v status=%d", host(s.data[s.off(i, 2)]), err, st)
	}

	const big = "volume/big.bin"
	i = s.next()
	st, h, b, err = s.call(i, http.MethodPut, s.bucket, "copy/volume.bin", nil, map[string]string{"X-Amz-Copy-Source": copySource(s.bucket, big)}, nil)
	if s.check("copy.volume", err == nil && st == 200 && xml.Unmarshal(b, &cr) == nil && cr.ETag != "",
		"on %s: %v %s", host(s.data[i]), err, brief(st, h, b)) {
		s.m.put(object{s.bucket, "copy/volume.bin", int64(len(s.known[big])), sha256Hex(s.known[big])})
		s.getIs(s.off(i, 1), "copy/volume.bin", s.known[big], "copy.volume-read")
	}

	i = s.next()
	st, _, b, err = s.call(i, http.MethodPut, s.bucket, "copy/none.txt", nil, map[string]string{"X-Amz-Copy-Source": copySource(s.bucket, "no-such/key.txt")}, nil)
	s.check("copy.missing-source", err == nil && st == 404, "on %s: %v status=%d body=%q", host(s.data[i]), err, st, b)
}

func (s *smoke) deletes() {
	// 三个待删的：小的、刚过内联上限的、再一个小的
	victims := []string{"trash/one.txt", "trash/two.bin", "trash/three.txt"}
	for n, k := range victims {
		size := 4 << 10
		if n == 1 {
			size = 90 << 10
		}
		if !s.put(n%len(s.data), k, s.rnd(size), nil) {
			return
		}
	}
	i := s.next()
	res := s.batchDelete(i, s.bucket, victims)
	s.check("delete.batch", len(res.Errors) == 0 && len(res.Deleted) == 3, "on %s: deleted=%v errors=%d", host(s.data[i]), res.Deleted, len(res.Errors))
	for _, k := range victims {
		gone := true
		for n := range s.data {
			st, _, b, err := s.call(n, http.MethodGet, s.bucket, k, nil, nil, nil)
			if err != nil || st != 404 || !strings.Contains(string(b), "NoSuchKey") {
				gone = false
			}
		}
		s.check("delete.gone "+k, gone, "GET from all %d nodes answers 404 NoSuchKey", len(s.data))
		s.m.remove(s.bucket, k)
		delete(s.known, k)
	}

	if s.put(s.next(), "trash/single.txt", s.rnd(1024), nil) {
		j := s.next()
		st, _, _, err := s.call(j, http.MethodDelete, s.bucket, "trash/single.txt", nil, nil, nil)
		s.check("delete.single", err == nil && st == 204, "on %s: %v status=%d", host(s.data[j]), err, st)
		s.m.remove(s.bucket, "trash/single.txt")
		delete(s.known, "trash/single.txt")
	}
	// 删一个不存在的：S3 也算成功
	st, _, _, err := s.call(s.next(), http.MethodDelete, s.bucket, "trash/never-existed.txt", nil, nil, nil)
	s.check("delete.missing", err == nil && st == 204, "status=%d %v", st, err)
}

func (s *smoke) presigned() {
	const src = "inline/hello 文档.txt"
	i := s.next()
	st, h, got, err := s.plain(http.MethodGet, s.presign(i, http.MethodGet, s.bucket, src, 10*time.Minute), nil)
	s.check("presign.get", err == nil && st == 200 && bytes.Equal(got, s.known[src]), "from %s: %v %s", host(s.data[i]), err, brief(st, h, got))

	const key = "incoming/by-link.bin"
	body := s.rnd(100 << 10)
	j := s.next()
	st, h, _, err = s.plain(http.MethodPut, s.presign(j, http.MethodPut, s.bucket, key, 10*time.Minute), body)
	if s.check("presign.put", err == nil && st == 200, "to %s: %v %s", host(s.data[j]), err, brief(st, h, nil)) {
		s.m.put(object{s.bucket, key, int64(len(body)), sha256Hex(body)})
		s.known[key] = body
		s.getIs(s.off(j, 1), key, body, "presign.put-readback")
	}
}

// concurrent 十几个并发各自往随机的节点写，每个写完立刻从另一台读回来。
// -quick 时只做这一项、反复做，对象不记进清单：专门用来抓「刚写完就读不到」这种偶尔才出现的问题。
func (s *smoke) concurrent() {
	const workers = 16
	each := s.burst
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		bad []string
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for n := 0; n < each; n++ {
				key := fmt.Sprintf("burst/%s/%02d/%d.bin", s.label, w, n)
				body := s.rnd(8 << 10)
				i := int(s.seq.Add(1)-1) % len(s.data)
				t0 := time.Now()
				st, h, b, err := s.call(i, http.MethodPut, s.bucket, key, nil, nil, body)
				putMs := time.Since(t0).Milliseconds()
				if err != nil || st != 200 {
					mu.Lock()
					bad = append(bad, fmt.Sprintf("PUT %s on %s took %dms: %v %s", key, host(s.data[i]), putMs, err, brief(st, h, b)))
					mu.Unlock()
					continue
				}
				j := (i + 1) % len(s.data)
				t0 = time.Now()
				st, h, got, err := s.call(j, http.MethodGet, s.bucket, key, nil, nil, nil)
				getMs := time.Since(t0).Milliseconds()
				if err != nil || st != 200 || !bytes.Equal(got, body) {
					mu.Lock()
					bad = append(bad, fmt.Sprintf("GET %s from %s right after the PUT on %s (put %dms) began at %s and took %dms: %v %s", key, host(s.data[j]), host(s.data[i]), putMs, t0.UTC().Format("15:04:05.000"), getMs, err, brief(st, h, got)))
					mu.Unlock()
					continue
				}
				if !s.quick {
					mu.Lock()
					s.m.put(object{s.bucket, key, int64(len(body)), sha256Hex(body)})
					mu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()
	s.check("concurrent.read-after-write", len(bad) == 0,
		"%d workers wrote %d objects, each read back at once from another node; wrong %d", workers, workers*each, len(bad))
	for n, b := range bad {
		if n == 10 {
			break
		}
		fmt.Fprintln(s.out, "INFO   "+b)
	}
}

// ---- 签名（和 sdk/go 里的一样的算法）----

func objectPath(bucket, key string) string {
	clean := strings.TrimLeft(path.Clean("/"+key), "/")
	parts := strings.Split(clean, "/")
	for i, p := range parts {
		parts[i] = awsEncode(p)
	}
	return "/" + awsEncode(bucket) + "/" + strings.Join(parts, "/")
}

func awsEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, awsEncode(k)+"="+awsEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func signingKey(secret, dateStamp, region string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte("s3"))
	return hmacSHA256(kService, []byte("aws4_request"))
}
