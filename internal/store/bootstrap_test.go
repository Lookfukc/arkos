package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// 几个节点同时首次启动时，每个节点都带着自己随机生成的初始密码来建首个管理员。
// 状态机只认最先到的那一份，其余节点拿到的必须是同一个密码，这样几个节点打在启动日志里的是同一个；
// 之后的每次启动都还能把它拿回来，直到它被删掉（密码改掉的时候）。
func TestBootstrapAdminAcrossNodes(t *testing.T) {
	engines, _, _ := startCluster(t, 3, 2)
	ctx := context.Background()

	type outcome struct {
		pw      string
		created bool
		err     error
	}
	got := make([]outcome, len(engines))
	var wg sync.WaitGroup
	for i, e := range engines {
		wg.Add(1)
		go func(i int, e *Engine) {
			defer wg.Done()
			pw, created, err := e.Meta.BootstrapAdmin(ctx, "root", fmt.Sprintf("hash-%d", i+1), fmt.Sprintf("candidate-%d", i+1))
			got[i] = outcome{pw, created, err}
		}(i, e)
	}
	wg.Wait()

	created, first := 0, got[0].pw
	for i, o := range got {
		if o.err != nil {
			t.Fatalf("节点 %d：BootstrapAdmin 出错：%v", i+1, o.err)
		}
		if o.pw != first {
			t.Fatalf("几个节点拿到的初始密码不一样：节点 1 是 %q，节点 %d 是 %q", first, i+1, o.pw)
		}
		if o.created {
			created++
		}
	}
	if created != 1 || !strings.HasPrefix(first, "candidate-") {
		t.Fatalf("应当恰好有一个节点建了管理员，密码是候选之一：建了 %d 次，密码 %q", created, first)
	}
	if n, err := engines[0].Meta.CountAdmins(ctx); err != nil || n != 1 {
		t.Fatalf("应当只有一个管理员：%d %v", n, err)
	}
	if a, err := engines[2].Meta.GetAdminByName(ctx, "root"); err != nil || !a.MustChangePwd || a.Status != 1 {
		t.Fatalf("随机初始密码的管理员应当要求首次登录改密码：%+v %v", a, err)
	}

	// 之后每个节点每次启动都能拿回同一个，带来的新候选不会被用上。
	for i, e := range engines {
		pw, created, err := e.Meta.BootstrapAdmin(ctx, "root", "another-hash", "another-candidate")
		if err != nil || created || pw != first {
			t.Fatalf("节点 %d 再次启动：应当交回原来的初始密码 %q，得到 %q %v", i+1, first, pw, err)
		}
	}
	// 密码改掉时存的那份被删掉：之后每个节点都拿不到了，也不会把新候选存回去。
	if err := engines[1].Meta.DeleteSetting(ctx, BootstrapPasswordKey); err != nil {
		t.Fatal(err)
	}
	for i, e := range engines {
		if pw, _, err := e.Meta.BootstrapAdmin(ctx, "root", "x", "y"); err != nil || pw != "" {
			t.Fatalf("节点 %d：删掉之后不该再有初始密码：%q %v", i+1, pw, err)
		}
	}
}

// 密码来自配置时（initial 为空）：不存原文，也不要求改密码。
func TestBootstrapAdminWithConfiguredPassword(t *testing.T) {
	e, err := Open(t.TempDir(), Options{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	ctx := context.Background()

	if pw, created, err := e.Meta.BootstrapAdmin(ctx, "root", "h1", ""); err != nil || !created || pw != "" {
		t.Fatalf("第一次：应当建好管理员，没有要打印的密码：%q %v %v", pw, created, err)
	}
	a, err := e.Meta.GetAdminByName(ctx, "root")
	if err != nil || a.MustChangePwd || a.Role != RoleSuperAdmin || a.Status != 1 {
		t.Fatalf("自己指定密码的管理员不该强制改密码：%+v %v", a, err)
	}
	if _, err := e.Meta.GetSetting(ctx, BootstrapPasswordKey); !errors.Is(err, ErrSettingNotFound) {
		t.Fatalf("自己指定密码时不该存原文：%v", err)
	}
	// 已经有管理员时什么都不改：新带来的散列和候选都不生效。
	if pw, created, err := e.Meta.BootstrapAdmin(ctx, "root", "h2", "generated-pass"); err != nil || created || pw != "" {
		t.Fatalf("第二次：不该重建，也不该存下新候选：%q %v %v", pw, created, err)
	}
	if a, err := e.Meta.GetAdmin(ctx, a.ID); err != nil || a.PasswordHash != "h1" {
		t.Fatalf("第二次调用不该改密码：%+v %v", a, err)
	}
	if n, err := e.Meta.CountAdmins(ctx); err != nil || n != 1 {
		t.Fatalf("应当只有一个管理员：%d %v", n, err)
	}
}
