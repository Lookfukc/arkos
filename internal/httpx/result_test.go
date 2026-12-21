package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

type listVO struct {
	Names []string
	Pairs [][2]int
	Note  string
}

// 列表为空时要输出 []：页面按数组读 data，读到 null 会当成出错。
func TestOKWritesEmptyListsAsBrackets(t *testing.T) {
	cases := []struct {
		name string
		data any
		want string
	}{
		{"nil slice", []int(nil), `"data":[]`},
		{"typed nil slice", []listVO(nil), `"data":[]`},
		{"struct fields", listVO{Note: "x"}, `"Names":[],"Pairs":[],"Note":"x"`},
		{"page with typed nil rows", NewPage(0, 10, []string(nil)), `"rows":[]`},
		{"page with nil rows", NewPage(7, 10, nil), `"total":7,"pages":1,"rows":[]`},
		{"kept values", []string{"a"}, `"data":["a"]`},
		{"no data", nil, `"data":null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			OK(c, tc.data)
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码应该是 200，得到 %d", rec.Code)
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("响应里应该有 %s：%s", tc.want, rec.Body.String())
			}
		})
	}
}

func TestNewPageCountsPages(t *testing.T) {
	if p := NewPage(21, 10, []string{"a"}); p.Pages != 3 || p.Total != 21 || len(p.Rows.([]string)) != 1 {
		t.Fatalf("21 条、每页 10 条应该是 3 页：%+v", p)
	}
	if p := NewPage(21, 0, nil); p.Pages != 0 {
		t.Fatalf("每页条数是 0 的时候不算页数：%+v", p)
	}
}
