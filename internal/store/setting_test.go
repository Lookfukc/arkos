package store

import (
	"context"
	"testing"
	"time"
)

// 「没有才写」的设置，返回的必须是集群里最后留下的那个值，而且是一段纯文本：
// 管理口启动时靠它拿令牌签名密钥，三台要用同一把。
func TestEnsureSettingReturnsTheValueTheClusterKeeps(t *testing.T) {
	a := startNode(t, "n1", "", 2)
	startNode(t, "n2", a.addr, 2)
	waitReady(t, a)
	waitCluster(t, a, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const mine = "first-value-that-is-long-enough-0000"
	if got, err := a.e.Meta.EnsureSetting(ctx, "secret_key", mine); err != nil || got != mine {
		t.Fatalf("第一次写入之后应该拿到自己写的值：得到 %q，%v", got, err)
	}
	if got, err := a.e.Meta.EnsureSetting(ctx, "secret_key", "another-value-that-is-long-enough-00"); err != nil || got != mine {
		t.Fatalf("已经有了的设置不该被换掉：得到 %q，%v", got, err)
	}

	// 一台带着空盘新加入的节点：本地还什么都没应用，也要从集群拿到同一个值
	c := startNode(t, "n3", a.addr, 2)
	got, err := c.e.Meta.EnsureSetting(ctx, "secret_key", "another-value-that-is-long-enough-00")
	if err != nil || got != mine {
		t.Fatalf("新节点问到的值是 %q（%v），应该是集群里已有的那个", got, err)
	}
	if v, err := a.e.Meta.GetSetting(ctx, "secret_key"); err != nil || v != mine {
		t.Fatalf("库里的值被换掉了：%q，%v", v, err)
	}
}
