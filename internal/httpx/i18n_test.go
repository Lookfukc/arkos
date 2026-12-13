package httpx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestLang(t *testing.T) {
	for _, tc := range []struct{ xLang, accept, want string }{
		{"", "", langZh},
		{"zh-CN", "", langZh},
		{"en-US", "", langEn},
		{"en", "", langEn},
		{"zh-CN", "en-US,en;q=0.9", langZh}, // X-Lang 优先
		{"", "zh-CN,zh;q=0.9,en;q=0.8", langZh},
		{"", "en-US,en;q=0.9", langEn},
		{"", "fr;q=1.0, en;q=0.5", langZh}, // 英文没排在最前就不按英文
		{"", "fr;q=0.5, en;q=0.9", langEn},
		{"", "*", langZh},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		if tc.xLang != "" {
			c.Request.Header.Set("X-Lang", tc.xLang)
		}
		if tc.accept != "" {
			c.Request.Header.Set("Accept-Language", tc.accept)
		}
		if got := Lang(c); got != tc.want {
			t.Errorf("X-Lang=%q Accept-Language=%q：应为 %q，实际 %q", tc.xLang, tc.accept, tc.want, got)
		}
	}
}

func TestFailTranslatesMessages(t *testing.T) {
	for _, tc := range []struct {
		lang string
		err  error
		want string
	}{
		{langZh, Invalid("桶不存在"), "桶不存在"},
		{langEn, Invalid("桶不存在"), "Bucket not found"},
		{langEn, Invalid("没有登记的提示"), "没有登记的提示"}, // 表里没有就原样返回
		{langZh, Invalidf("第 %d 片不存在，或分片标识对不上", 3), "第 3 片不存在，或分片标识对不上"},
		{langEn, Invalidf("第 %d 片不存在，或分片标识对不上", 3), "Part 3 is missing, or its ETag doesn't match"},
		{langEn, errors.New("disk on fire"), "Internal server error"},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Request.Header.Set("X-Lang", tc.lang)
		Fail(c, tc.err)
		if !c.IsAborted() {
			t.Errorf("Fail 之后应当终止处理")
		}
		body := w.Body.String()
		if !strings.Contains(body, `"msg":"`+tc.want+`"`) {
			t.Errorf("lang=%q err=%v：响应应为 %q，实际 %s", tc.lang, tc.err, tc.want, body)
		}
	}
}
