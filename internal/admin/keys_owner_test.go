package admin

import (
	"net/http"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/store"
)

// 超级管理员停了一把密钥、给它设了有效期：属主不能自己撤销这两项，只能再收紧；超级管理员随时可以放宽。
func TestAKeyOwnerCannotUndoWhatASuperAdminRestricted(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "team"}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, "/api/v1/users", tok, map[string]any{
		"userName": "dev", "password": "dev-password", "role": "user",
		"grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readwrite"}},
	}).want(t, http.StatusOK, nil)
	d := en.login("dev", "dev-password")
	en.changePassword(d.AccessToken, "dev-password", "dev-changed")
	dt := en.login("dev", "dev-changed").AccessToken

	var k store.AccessKey
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "dev-docs", "grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readonly"}},
	}).want(t, http.StatusOK, &k)
	path := "/api/v1/keys/" + k.AccessKey
	now := time.Now().UTC().Truncate(time.Second) // 过期时间存下来只到秒
	soon, sooner, later := now.Add(time.Hour), now.Add(30*time.Minute), now.Add(2*time.Hour)

	// 超级管理员停用它，再设一个有效期。
	en.do(http.MethodPut, path, tok, map[string]any{"enabled": false}).want(t, http.StatusOK, nil)
	en.do(http.MethodPut, path, tok, map[string]any{"expiresAt": soon}).want(t, http.StatusOK, nil)

	// 属主重新启用：不行。带着原来的有效期一起启用：也不行。
	en.do(http.MethodPut, path, dt, map[string]any{"enabled": true}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPut, path, dt, map[string]any{"enabled": true, "expiresAt": soon}).want(t, http.StatusForbidden, nil)
	// 属主取消有效期（不传就是取消）、往后挪：都不行。
	en.do(http.MethodPut, path, dt, map[string]any{"name": "dev-docs"}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPut, path, dt, map[string]any{"expiresAt": later}).want(t, http.StatusForbidden, nil)

	// 属主再缩短：可以。改短之后还是算超级管理员设的，改回原来的时刻也不行。
	en.do(http.MethodPut, path, dt, map[string]any{"expiresAt": sooner}).want(t, http.StatusOK, nil)
	en.do(http.MethodPut, path, dt, map[string]any{"expiresAt": soon}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPut, path, dt, map[string]any{"name": "dev-docs-2", "expiresAt": sooner}).want(t, http.StatusOK, nil)
	after := func(step string) store.AccessKey {
		t.Helper()
		var list []store.AccessKey // 每次都解码进新的切片：解码进用过的切片，响应里没有的字段会留着上一次的值
		en.do(http.MethodGet, "/api/v1/keys", dt, nil).want(t, http.StatusOK, &list)
		if len(list) != 1 || list[0].AccessKey != k.AccessKey {
			t.Fatalf("%s：属主的密钥列表里应该只有这一把，实际是 %+v", step, list)
		}
		return list[0]
	}
	one := after("属主收紧之后")
	if one.Name != "dev-docs-2" || one.Enabled || one.DisabledBy != "admin" || one.ExpiresBy != "admin" || one.ExpiresAt == nil || !one.ExpiresAt.Equal(sooner) {
		t.Fatalf("属主收紧之后记录不对：%+v", one)
	}

	// 超级管理员放宽：重新启用，有效期照旧。
	en.do(http.MethodPut, path, tok, map[string]any{"enabled": true, "expiresAt": sooner}).want(t, http.StatusOK, nil)
	one = after("超级管理员重新启用之后")
	if !one.Enabled || one.DisabledBy != "" || one.ExpiresBy != "admin" || one.ExpiresAt == nil || !one.ExpiresAt.Equal(sooner) {
		t.Fatalf("超级管理员重新启用之后记录不对：%+v", one)
	}
	// 有效期还是超级管理员设的：属主还是不能取消。
	en.do(http.MethodPut, path, dt, map[string]any{}).want(t, http.StatusForbidden, nil)
	// 超级管理员取消有效期。
	en.do(http.MethodPut, path, tok, map[string]any{}).want(t, http.StatusOK, nil)
	one = after("超级管理员取消有效期之后")
	if one.ExpiresAt != nil || one.ExpiresBy != "" {
		t.Fatalf("超级管理员取消有效期之后记录不对：%+v", one)
	}
}

// 属主自己停用、自己设的有效期，属主自己能改回去。
func TestAKeyOwnerCanUndoItsOwnRestrictions(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "team"}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, "/api/v1/users", tok, map[string]any{
		"userName": "dev", "password": "dev-password", "role": "user",
		"grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readwrite"}},
	}).want(t, http.StatusOK, nil)
	en.changePassword(en.login("dev", "dev-password").AccessToken, "dev-password", "dev-changed")
	dt := en.login("dev", "dev-changed").AccessToken

	var k store.AccessKey
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "dev-docs", "grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readonly"}},
	}).want(t, http.StatusOK, &k)
	path := "/api/v1/keys/" + k.AccessKey
	now := time.Now().UTC().Truncate(time.Second)

	en.do(http.MethodPut, path, dt, map[string]any{"enabled": false}).want(t, http.StatusOK, nil)
	en.do(http.MethodPut, path, dt, map[string]any{"expiresAt": now.Add(time.Hour)}).want(t, http.StatusOK, nil)
	// 重复停用不会把「是谁停的」改掉（这时候本来就是属主自己停的）。
	en.do(http.MethodPut, path, dt, map[string]any{"enabled": false}).want(t, http.StatusOK, nil)
	en.do(http.MethodPut, path, dt, map[string]any{"enabled": true, "expiresAt": now.Add(time.Hour)}).want(t, http.StatusOK, nil)
	en.do(http.MethodPut, path, dt, map[string]any{"name": "dev-docs-2"}).want(t, http.StatusOK, nil)

	var list []store.AccessKey
	en.do(http.MethodGet, "/api/v1/keys", dt, nil).want(t, http.StatusOK, &list)
	if len(list) != 1 || !list[0].Enabled || list[0].DisabledBy != "" || list[0].ExpiresAt != nil || list[0].ExpiresBy != "" {
		t.Fatalf("属主自己加的限制没能自己撤掉：%+v", list)
	}
}

// 属主的授权被收回之后，超出的密钥会被自动停掉。属主不能把它原样开回去，要先把授权改到自己的权限范围里。
func TestAKeyDisabledForOutgrownGrantsStaysOff(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "team"}).want(t, http.StatusOK, nil)
	var dev store.Admin
	en.do(http.MethodPost, "/api/v1/users", tok, map[string]any{
		"userName": "dev", "password": "dev-password", "role": "user",
		"grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readwrite"}, {"bucket": "team", "prefix": "private/", "perm": "readwrite"}},
	}).want(t, http.StatusOK, &dev)
	en.changePassword(en.login("dev", "dev-password").AccessToken, "dev-password", "dev-changed")
	dt := en.login("dev", "dev-changed").AccessToken

	var k store.AccessKey
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "dev-docs", "grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readonly"}, {"bucket": "team", "prefix": "private/", "perm": "readonly"}},
	}).want(t, http.StatusOK, &k)
	path := "/api/v1/keys/" + k.AccessKey

	// 超级管理员收回 dev 在 private/ 下的权限：这把密钥超出了，被自动停掉。
	en.do(http.MethodPut, "/api/v1/users"+id(dev.ID), tok, map[string]any{
		"grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readwrite"}},
	}).want(t, http.StatusOK, nil)
	var list []store.AccessKey
	en.do(http.MethodGet, "/api/v1/keys", tok, nil).want(t, http.StatusOK, &list)
	if list[0].Enabled {
		t.Fatalf("授权被收回之后超出的密钥应该已经被停掉：%+v", list[0])
	}

	// 属主原样开回去：不行。带着已经不在自己权限里的授权开回去：也不行。
	en.do(http.MethodPut, path, dt, map[string]any{"enabled": true}).want(t, http.StatusForbidden, nil)
	en.do(http.MethodPut, path, dt, map[string]any{
		"enabled": true, "grants": []grantMap{{"bucket": "team", "prefix": "private/", "perm": "readonly"}},
	}).want(t, http.StatusForbidden, nil)
	// 把授权改到自己现在的范围里再开：可以。
	en.do(http.MethodPut, path, dt, map[string]any{
		"enabled": true, "grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readonly"}},
	}).want(t, http.StatusOK, nil)
	en.do(http.MethodGet, "/api/v1/keys", dt, nil).want(t, http.StatusOK, &list)
	if !list[0].Enabled || len(list[0].Grants) != 1 || list[0].Grants[0].Prefix != "docs/" {
		t.Fatalf("改小授权之后应该能重新启用：%+v", list[0])
	}
}

// 超级管理员停了属主的密钥之后，属主再停用一次，「是谁停的」不能变成属主自己。
func TestDisablingAgainKeepsWhoDisabledIt(t *testing.T) {
	en := newEnv(t)
	tok := en.signIn()
	en.do(http.MethodPost, "/api/v1/buckets", tok, map[string]string{"name": "team"}).want(t, http.StatusOK, nil)
	en.do(http.MethodPost, "/api/v1/users", tok, map[string]any{
		"userName": "dev", "password": "dev-password", "role": "user",
		"grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readwrite"}},
	}).want(t, http.StatusOK, nil)
	en.changePassword(en.login("dev", "dev-password").AccessToken, "dev-password", "dev-changed")
	dt := en.login("dev", "dev-changed").AccessToken
	var k store.AccessKey
	en.do(http.MethodPost, "/api/v1/keys", dt, map[string]any{
		"name": "dev-docs", "grants": []grantMap{{"bucket": "team", "prefix": "docs/", "perm": "readonly"}},
	}).want(t, http.StatusOK, &k)
	path := "/api/v1/keys/" + k.AccessKey

	en.do(http.MethodPut, path, tok, map[string]any{"enabled": false}).want(t, http.StatusOK, nil)
	en.do(http.MethodPut, path, dt, map[string]any{"enabled": false}).want(t, http.StatusOK, nil)
	en.do(http.MethodPut, path, dt, map[string]any{"enabled": true}).want(t, http.StatusForbidden, nil)
}
