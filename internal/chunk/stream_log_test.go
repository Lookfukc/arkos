package chunk

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// 边收边推一路顺利时不该有任何告警。以前对端确认落盘这一步成功了也会被记成「边收边推失败」，
// 一次上传推几块就刷几条，真正的失败被淹在里面。
func TestStreamIsQuietWhenPeerConfirms(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	open := func(self string) *Store {
		base := t.TempDir()
		s, err := Open(filepath.Join(base, "chunks"), filepath.Join(base, "tmp"), self, testSecret, logger)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := open("a"), open("b")
	serv := httptest.NewServer(b.Handler())
	t.Cleanup(serv.Close)
	bNode := Node{ID: "b", Addr: serv.Listener.Addr().String()}

	res := streamContent(t, a, testData(MaxSize+3000), []Node{bNode}, true) // 两块，对端要确认两次
	if ps := waitPushed(t, res); ps != nil {
		t.Fatalf("对端没收成: %v", ps.err)
	}
	for _, spec := range res.Specs {
		if !b.Has(spec.ID) {
			t.Fatalf("远端缺块 %s", spec.ID)
		}
	}
	if out := logs.String(); strings.Contains(out, "边收边推失败") {
		t.Fatalf("推送都成功了还记失败：%s", out)
	}
}
