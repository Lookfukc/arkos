package admin

import (
	"net/http"
	"testing"
	"time"
)

// waitReports 等到报表里这段时间的请求数不少于 want。流量是隔几秒合起来提交的，刚发完的请求不会马上出现。
func waitReports(t *testing.T, en *env, token, query string, want int64) reportVO {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var vo reportVO
		en.do(http.MethodGet, "/api/v1/reports"+query, token, nil).want(t, http.StatusOK, &vo)
		if vo.Totals.Requests >= want {
			return vo
		}
		if time.Now().After(deadline) {
			t.Fatalf("报表一直没有算到 %d 个请求：最近一次是 %+v", want, vo.Totals)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func reportOpByName(vo reportVO, name string) reportOp {
	for _, o := range vo.Ops {
		if o.Op == name {
			return o
		}
	}
	return reportOp{}
}

func reportBucketByName(vo reportVO, name string) reportBucket {
	for _, b := range vo.Buckets {
		if b.Name == name {
			return b
		}
	}
	return reportBucket{}
}

// sumSeries 是趋势各格的请求数加起来。
func sumSeries(vo reportVO) int64 {
	var n int64
	for _, p := range vo.Series {
		n += p.Requests
	}
	return n
}

// sumActions 是管理操作各条记录的次数加起来。
func sumActions(vo reportVO) int64 {
	var n int64
	for _, a := range vo.Actions {
		n += a.Count
	}
	return n
}

// 报表把一段时间里的流量按趋势、按存储桶、按操作分开，合计和明细对得上。
func TestReportsTraffic(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "photos"}).want(t, http.StatusOK, nil)
	var k keyVO
	en.do(http.MethodPost, "/api/v1/keys", tok, map[string]any{
		"name": "app", "grants": []grantMap{{"bucket": "photos", "perm": "readwrite"}},
	}).want(t, http.StatusOK, &k)
	ak, sk := k.AccessKey, k.SecretKey

	body := make([]byte, 1000)
	for i := range body {
		body[i] = 'x'
	}
	en.wantCode(en.s3Do(http.MethodPut, "/photos/a.bin", ak, sk, string(body), nil), http.StatusOK)
	en.wantCode(en.s3Do(http.MethodGet, "/photos/a.bin", ak, sk, "", nil), http.StatusOK)
	en.wantCode(en.s3Do(http.MethodHead, "/photos/a.bin", ak, sk, "", nil), http.StatusOK)

	en.do(http.MethodGet, "/api/v1/reports", "not-a-token", nil).want(t, http.StatusUnauthorized, nil)
	for _, q := range []string{
		"?from=2020-13-01",               // 日期乱写
		"?from=2020-02-02&to=2020-02-01", // 开始晚于结束
		"?from=2018-01-01&to=2020-01-01", // 超过 366 天
		"?from=2020-1-1",                 // 不够两位
	} {
		en.do(http.MethodGet, "/api/v1/reports"+q, tok, nil).want(t, http.StatusBadRequest, nil)
	}

	today := time.Now().Format(reportDayLayout)
	vo := waitReports(t, en, tok, "", 3)
	if vo.From != today || vo.To != today || vo.Step != "hour" || len(vo.Series) != 24 {
		t.Fatalf("不给时间范围应该是今天、按小时出 24 格：from=%s to=%s step=%s 格数=%d", vo.From, vo.To, vo.Step, len(vo.Series))
	}
	if first := vo.Series[0]; first.Time.Format(reportDayLayout) != today || first.Time.Hour() != 0 || len(first.Label) != 11 {
		t.Fatalf("第一格应该是今天 0 点：%+v", first)
	}
	if vo.Totals.IngressBytes != 1000 || vo.Totals.EgressBytes != 1000 || vo.Totals.Requests != 3 || vo.Totals.Logins < 1 || vo.Totals.LoginFailed != 0 {
		t.Fatalf("合计应该是上传 1000 字节、下载 1000 字节、3 个请求，登录至少 1 次且没有失败：得到 %+v", vo.Totals)
	}
	if n := sumSeries(vo); n != 3 {
		t.Fatalf("趋势各格加起来应该是 3 个请求，得到 %d", n)
	}
	if vo.Peak == nil || vo.Peak.Requests != 3 {
		t.Fatalf("请求最多的一格应该是 3 个请求：%+v", vo.Peak)
	}
	b := reportBucketByName(vo, "photos")
	if b.Requests != 3 || b.IngressBytes != 1000 || b.EgressBytes != 1000 || b.Objects != 1 || b.Size != 1000 || b.Partial {
		t.Fatalf("photos 这一行不对：%+v", b)
	}
	if len(vo.Buckets) != 1 {
		t.Fatalf("只应该有 photos 一个桶：%+v", vo.Buckets)
	}
	if len(vo.Ops) != 3 {
		t.Fatalf("应该有三种操作：%+v", vo.Ops)
	}
	for _, o := range vo.Ops {
		if o.Requests != 1 {
			t.Fatalf("每种操作各一次：%+v", vo.Ops)
		}
	}
	if o := reportOpByName(vo, "PutObject"); o.IngressBytes != 1000 || o.EgressBytes != 0 {
		t.Fatalf("PutObject 应该是上传 1000、下载 0：%+v", o)
	}
	if o := reportOpByName(vo, "GetObject"); o.IngressBytes != 0 || o.EgressBytes != 1000 {
		t.Fatalf("GetObject 应该是上传 0、下载 1000：%+v", o)
	}
	if o := reportOpByName(vo, "HeadObject"); o.IngressBytes != 0 || o.EgressBytes != 0 {
		t.Fatalf("HeadObject 不该有流量：%+v", o)
	}

	// 昨天没有请求：24 格都是 0，没有峰值。
	yesterday := time.Now().AddDate(0, 0, -1).Format(reportDayLayout)
	vo = waitReports(t, en, tok, "?from="+yesterday+"&to="+yesterday, 0)
	if vo.Totals.Requests != 0 || vo.Peak != nil || len(vo.Series) != 24 || vo.Buckets[0].Requests != 0 {
		t.Fatalf("昨天应该是空的：合计 %+v，峰值 %+v，桶 %+v", vo.Totals, vo.Peak, vo.Buckets)
	}
	// 三天以上的范围按天出点。
	before := time.Now().AddDate(0, 0, -2).Format(reportDayLayout)
	vo = waitReports(t, en, tok, "?from="+before+"&to="+today, 3)
	if vo.Step != "day" || len(vo.Series) != 3 || vo.Series[2].Label != time.Now().Format(reportShortLayout) || vo.Totals.Requests != 3 {
		t.Fatalf("三天的范围应该按天出 3 格、最后一格是今天：step=%s %+v 合计 %+v", vo.Step, vo.Series, vo.Totals)
	}

	// 概览页「今天」的合计也是这 3 个请求。
	var ov overviewVO
	en.do(http.MethodGet, "/api/v1/overview?range=24h", tok, nil).want(t, http.StatusOK, &ov)
	if ov.TodayRequests != 3 || ov.TodayIngress != 1000 || ov.TodayEgress != 1000 {
		t.Fatalf("概览页今天的合计不对：%d %d %d", ov.TodayRequests, ov.TodayIngress, ov.TodayEgress)
	}
}

// 普通用户的报表里只有自己有权限的存储桶：别的桶的请求不算进趋势和合计，登录和管理操作只数自己的。
func TestReportsOnlyShowsOwnBuckets(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	for _, name := range []string{"team", "secret"} {
		en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": name}).want(t, http.StatusOK, nil)
	}
	var root keyVO
	en.do(http.MethodPost, "/api/v1/keys", tok, map[string]any{
		"name": "root-app", "grants": []grantMap{{"bucket": "secret", "perm": "readwrite"}},
	}).want(t, http.StatusOK, &root)
	en.wantCode(en.s3Do(http.MethodPut, "/secret/s.bin", root.AccessKey, root.SecretKey, "top-secret", nil), http.StatusOK)
	en.wantCode(en.s3Do(http.MethodGet, "/secret/s.bin", root.AccessKey, root.SecretKey, "", nil), http.StatusOK)

	en.do(http.MethodPost, "/api/v1/users", tok, map[string]any{
		"userName": "dev", "password": "dev-password", "role": "user",
		"grants": []grantMap{{"bucket": "team", "perm": "readwrite"}},
	}).want(t, http.StatusOK, nil)
	d := en.login("dev", "dev-password")
	en.changePassword(d.AccessToken, "dev-password", "dev-changed")
	dt := en.login("dev", "dev-changed").AccessToken
	var mine keyVO
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "dev-app", "grants": []grantMap{{"bucket": "team", "perm": "readwrite"}},
	}).want(t, http.StatusOK, &mine)
	en.wantCode(en.s3Do(http.MethodPut, "/team/a.txt", mine.AccessKey, mine.SecretKey, "hello", nil), http.StatusOK)
	en.wantCode(en.s3Do(http.MethodGet, "/team/a.txt", mine.AccessKey, mine.SecretKey, "", nil), http.StatusOK)

	mineVO := waitReports(t, en, dt, "", 2)
	if mineVO.Totals.Requests != 2 || mineVO.Totals.IngressBytes != 5 || mineVO.Totals.EgressBytes != 5 {
		t.Fatalf("dev 的合计应该只有自己在 team 上的两次请求： %+v", mineVO.Totals)
	}
	if n := sumSeries(mineVO); n != 2 {
		t.Fatalf("dev 的趋势各格加起来应该只有 2 个请求，得到 %d", n)
	}
	if b := reportBucketByName(mineVO, "team"); b.Requests != 2 || b.Size != 5 || b.Partial {
		t.Fatalf("dev 的 team 这一行不对：%+v", b)
	}
	if len(mineVO.Buckets) != 1 || len(mineVO.Ops) != 2 {
		t.Fatalf("dev 只应该看到 team 一个桶、两种操作：桶 %+v，操作 %+v", mineVO.Buckets, mineVO.Ops)
	}
	if mineVO.Totals.Logins < 2 || mineVO.Totals.LoginFailed != 0 {
		t.Fatalf("dev 今天至少登录了两次、没有失败： %+v", mineVO.Totals)
	}
	if sumActions(mineVO) < 1 {
		t.Fatalf("dev 建过一把密钥，操作记录里应该有：%+v", mineVO.Actions)
	}

	all := waitReports(t, en, tok, "", 4)
	if all.Totals.Requests != 4 || sumSeries(all) != 4 || len(all.Buckets) != 2 {
		t.Fatalf("超级管理员应该看到全部 4 个请求、两个桶：合计 %+v，桶 %+v", all.Totals, all.Buckets)
	}
	if b := reportBucketByName(all, "secret"); b.Requests != 2 || b.Size != int64(len("top-secret")) || b.Partial {
		t.Fatalf("secret 这一行不对：%+v", b)
	}
	if b := reportBucketByName(all, "team"); b.Requests != 2 || b.Partial {
		t.Fatalf("team 这一行不对：%+v", b)
	}
	if all.Totals.Logins < mineVO.Totals.Logins {
		t.Fatalf("超级管理员的登录次数不应该少于 dev 的：全站 %d，dev %d", all.Totals.Logins, mineVO.Totals.Logins)
	}

	// 把时间范围拉长，dev 还是看不到 secret。
	weekAgo := time.Now().AddDate(0, 0, -6).Format(reportDayLayout)
	mineVO = waitReports(t, en, dt, "?from="+weekAgo, 2)
	if mineVO.Step != "day" || len(mineVO.Series) != 7 || len(mineVO.Buckets) != 1 || mineVO.Buckets[0].Name != "team" {
		t.Fatalf("近 7 天 dev 还是只应该看到 team：step=%s 桶 %+v", mineVO.Step, mineVO.Buckets)
	}
}
