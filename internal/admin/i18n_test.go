package admin

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
)

// 管理接口的提示要能跟着请求的语言切换：代码里直接写出来的中文提示，都得在英文表里登记过，
// 免得新加一句提示后英文界面冒出中文。这里读源码逐个核对，是兜底的静态检查。
func TestUserFacingMessagesHaveEnglish(t *testing.T) {
	fset := token.NewFileSet()
	hasCJK := func(s string) bool {
		for _, r := range s {
			if unicode.Is(unicode.Han, r) {
				return true
			}
		}
		return false
	}
	check := func(pos token.Pos, lit string) {
		// 启动时的配置校验只进日志，不进响应。
		if !hasCJK(lit) || strings.HasPrefix(lit, "ARKOS_") {
			return
		}
		if !httpx.HasEnglish(lit) {
			t.Errorf("%s: 提示没有登记英文文案：%q", fset.Position(pos), lit)
		}
	}
	messageFuncs := map[string]bool{
		"Invalid": true, "Unauthorized": true, "Forbidden": true, "NotFound": true,
		"NewError": true, "Invalidf": true, "NewErrorf": true,
	}
	named := func(fun ast.Expr) (pkg, name string) {
		sel, ok := fun.(*ast.SelectorExpr)
		if !ok {
			return "", ""
		}
		id, _ := sel.X.(*ast.Ident)
		if id == nil {
			return "", ""
		}
		return id.Name, sel.Sel.Name
	}

	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				pkgName, fn := named(call.Fun)
				isMessage := pkgName == "httpx" && messageFuncs[fn]
				isError := pkgName == "errors" && fn == "New"
				if !isMessage && !isError && fn != "deny" {
					return true
				}
				switch a := call.Args[0].(type) {
				case *ast.BasicLit:
					lit, err := strconv.Unquote(a.Value)
					if err != nil {
						return true
					}
					check(a.Pos(), lit)
				case *ast.BinaryExpr:
					if isMessage {
						t.Errorf("%s: 带参数的提示请改用 httpx.Invalidf，拼接的句子没法翻译：%s", fset.Position(a.Pos()), name)
					}
				}
				return true
			})
		}
	}
	// 经由常量交给接口的提示读不出字面量：逐个点名。
	constants := []string{msgLoginFailed, msgLoginExpired, msgNeedChangePwd, msgBadUserName}
	for _, msg := range restrictionMessages {
		constants = append(constants, msg)
	}
	for _, msg := range constants {
		if !httpx.HasEnglish(msg) {
			t.Errorf("提示没有登记英文文案：%q", msg)
		}
	}
}

// 界面限制：每一项都得有一句对应的提示，提示里的代码也得和顺序表对得上。
func TestRestrictionCatalogIsConsistent(t *testing.T) {
	if len(restrictionOrder) != len(restrictionMessages) {
		t.Fatalf("限制项和提示的数量对不上：%d 项，%d 句", len(restrictionOrder), len(restrictionMessages))
	}
	for _, code := range restrictionOrder {
		if restrictionMessages[code] == "" {
			t.Errorf("限制项 %s 没有对应的提示", code)
		}
	}
	if out, err := normalizeRestrictions([]string{RestrictCopy, RestrictDelete, RestrictCopy}); err != nil || len(out) != 2 || out[0] != RestrictDelete || out[1] != RestrictCopy {
		t.Errorf("限制项应去重并按固定顺序排好：%v %v", out, err)
	}
	if _, err := normalizeRestrictions([]string{RestrictDelete, "format-disk"}); err == nil {
		t.Errorf("不认识的限制项应被拒掉")
	}
}

// 提示文案跟着请求的语言走：控制台带 X-Lang，没带的（curl、脚本）看 Accept-Language。
func TestMessagesFollowRequestLanguage(t *testing.T) {
	en := newEnv(t)
	call := func(method, path, token, body, lang, accept string) reply {
		req := httptest.NewRequest(method, "http://console.test"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if lang != "" {
			req.Header.Set("X-Lang", lang)
		}
		if accept != "" {
			req.Header.Set("Accept-Language", accept)
		}
		return en.serve(req)
	}
	const badLogin = `{"username":"nobody","password":"whatever-pass"}`
	const enLoginFailed = "Incorrect username or password"
	for _, tc := range []struct{ lang, accept, want string }{
		{"", "", msgLoginFailed},
		{"zh-CN", "", msgLoginFailed},
		{"en-US", "", enLoginFailed},
		{"", "zh-CN,zh;q=0.9,en;q=0.8", msgLoginFailed},
		{"", "en-US,en;q=0.9", enLoginFailed},
	} {
		if got := call(http.MethodPost, "/api/v1/auth/login", "", badLogin, tc.lang, tc.accept).Msg; got != tc.want {
			t.Errorf("X-Lang=%q Accept-Language=%q：提示应为 %q，实际 %q", tc.lang, tc.accept, tc.want, got)
		}
	}

	// 带参数的提示：格式串翻译后，再把参数填回去。
	tok := en.signIn()
	const badKey = `{"name":"k","grants":[{"bucket":"Bad_Name","perm":"readonly"}]}`
	if got := call(http.MethodPost, "/api/v1/keys", tok, badKey, "zh-CN", "").Msg; got != "授权里的桶名不合法：Bad_Name" {
		t.Errorf("中文提示不对：%q", got)
	}
	if got := call(http.MethodPost, "/api/v1/keys", tok, badKey, "en-US", "").Msg; got != "Invalid bucket name in grants: Bad_Name" {
		t.Errorf("英文提示不对：%q", got)
	}
}
