package store

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
)

// 数据目录的格式标记：第一次使用的目录写上标记（文件名和内容都带版本号），之后再启动时读回来核对；
// 别的格式版本做过的目录、标记坏了的目录、旧版的目录都不收。
func TestCheckLayoutReadsTheFormatMarker(t *testing.T) {
	if markerFile != markerPrefix+strconv.Itoa(storageFormat) || !strings.Contains(markerText, "v"+strconv.Itoa(storageFormat)) {
		t.Fatalf("标记文件 %q 和内容 %q 要带上格式版本 v%d", markerFile, markerText, storageFormat)
	}

	// 空目录：写上标记；再查一遍通过。
	fresh := t.TempDir()
	if err := checkLayout(fresh); err != nil {
		t.Fatalf("空目录应当通过: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(fresh, markerFile))
	if err != nil || string(data) != markerText {
		t.Fatalf("空目录里应当写上格式标记: %q, %v", data, err)
	}
	if err := checkLayout(fresh); err != nil {
		t.Fatalf("带着格式标记的目录再启动应当通过: %v", err)
	}

	// 标记的内容不对。
	if err := os.WriteFile(filepath.Join(fresh, markerFile), []byte("arkos storage format v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkLayout(fresh); err == nil || !strings.Contains(err.Error(), "内容不对") {
		t.Fatalf("格式标记内容不对时不该启动，实际: %v", err)
	}

	// 别的格式版本做过的目录：拒绝，也不给它补上本版的标记。
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "arkos.v"+strconv.Itoa(storageFormat+1)), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = checkLayout(other)
	if err == nil || !strings.Contains(err.Error(), "格式") {
		t.Fatalf("别的格式版本的目录不该启动，实际: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(other, markerFile)); !os.IsNotExist(serr) {
		t.Fatalf("拒绝的目录里不该补上本版的标记: %v", serr)
	}

	// 旧版的目录。
	old := t.TempDir()
	if err := os.WriteFile(filepath.Join(old, "node.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkLayout(old); err == nil || !strings.Contains(err.Error(), "旧版") {
		t.Fatalf("旧版的数据目录不该启动，实际: %v", err)
	}
}

// 节点入群时带上自己的存储格式版本：和集群不一样的被拒（409），也不会进名册；
// 不带格式版本的旧版节点和版本一样的节点照常入群。
func TestJoinChecksTheStorageFormat(t *testing.T) {
	a := startNode(t, "n1", "", 1)
	waitReady(t, a)
	ctx := context.Background()
	join := func(id string, format int) error {
		body, _ := json.Marshal(joinArgs{ID: id, Addr: "127.0.0.1:" + id[len(id)-1:], Hostname: "h", Version: "test", Format: format})
		_, err := a.e.m.Request(ctx, a.addr, http.MethodPost, "/v1/store/join", body)
		return err
	}
	known := func(id string) bool {
		ok, err := localRoot(a.e, func(r *shard.Reader) (bool, error) {
			_, ok, err := root.GetNode(r, id)
			return ok, err
		})
		return err == nil && ok
	}

	var refused *shard.StatusError
	if err := join("n9", storageFormat+1); !errors.As(err, &refused) || refused.Status != http.StatusConflict {
		t.Fatalf("存储格式不一样的节点入群要被拒（409），实际: %v", err)
	}
	if known("n9") {
		t.Fatal("被拒的节点不该进名册")
	}
	// 紧接着上一次入群，根分区可能正处在换主节点的空当；真节点是每 5 秒重试一次的。
	joinOK := func(id string, format int) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			err := join(id, format)
			var se *shard.StatusError
			if err == nil {
				return
			}
			if ctx.Err() != nil || time.Now().After(deadline) || (errors.As(err, &se) && se.Status != http.StatusServiceUnavailable) {
				t.Fatalf("节点 %s（格式 v%d）应当能入群: %v", id, format, err)
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	joinOK("n0", 0)
	joinOK("n2", storageFormat)
	if !known("n0") || !known("n2") {
		t.Fatal("入群的节点应当登记进名册")
	}
}
