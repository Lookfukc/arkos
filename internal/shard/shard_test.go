package shard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"gitee.com/xie-fanlei/arkos/internal/model"
)

// 这一层下面已经没有存储业务了，所以用一个最简单的键值状态机来试：
// 写一个键、删一个键、把分区的末尾收起来（切分的时候用）。
// 操作码从 16 起：0 和 1 是分区管理器自己用的（空命令、合并日志）。
const (
	opPut    = 16
	opDel    = 17
	opShrink = 18
)

type kvApplier struct{}

func (kvApplier) Apply(tx *Tx, index uint64, cmd model.Command) (any, error) {
	switch cmd.Op {
	case opPut:
		if err := tx.Put(cmd.Head, cmd.Data); err != nil {
			return nil, err
		}
		return len(cmd.Data), nil
	case opDel:
		if err := tx.Del(cmd.Head); err != nil {
			return nil, err
		}
	case opShrink:
		tx.Resize(cmd.Data)
	}
	return nil, nil
}

// roster 是测试里的名册：谁是节点、地址是多少。真实的名册在根分区里，这里只放在内存里。
type roster struct {
	mu    sync.Mutex
	addrs map[string]string // 节点 → 地址
}

func newRoster() *roster { return &roster{addrs: map[string]string{}} }

func (r *roster) add(id, addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addrs[id] = addr
}

func (r *roster) ids(_ context.Context, _ uint64) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.addrs))
	for id := range r.addrs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

func (r *roster) addr(id string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.addrs[id]
	if !ok {
		return "", fmt.Errorf("名册里没有节点 %s", id)
	}
	return a, nil
}

type node struct {
	id, addr, dir string
	m             *Manager
	closed        bool
}

// handedOut 是 freeAddr 已经给出去的地址，reserved 替还没开始监听的地址占着端口。
//
// 只在 20000–45000 里挑地址，不让系统随便发：Windows 的临时端口从 49152 起，往外连的连接从那里拿
// 源端口；监听的端口要是也落在那个范围里，源端口正好和目标端口撞上时，连接会报「地址已被占用」。
// 系统还会把刚关掉的端口马上再发一次（Raft 报「configuration 里有重复的地址」，或者一个地址还没
// 轮到它的节点、就又被发出去了）。所以 freeAddr 要到一个地址之后一直替它占着，等它的节点真要
// 监听了才放开（见 takeAddr）。
var (
	addrMu    sync.Mutex
	handedOut = map[string]bool{}
	reserved  = map[string]net.Listener{}
)

func freeAddr(t *testing.T) string {
	t.Helper()
	addrMu.Lock()
	defer addrMu.Unlock()
	base := mrand.Intn(25000)
	for n := 0; n < 25000; n++ {
		addr := fmt.Sprintf("127.0.0.1:%d", 20000+(base+n)%25000)
		if handedOut[addr] {
			continue
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			continue // 被别的程序占着
		}
		handedOut[addr], reserved[addr] = true, ln
		return addr
	}
	t.Fatal("20000–45000 里找不到一个能监听的端口")
	return ""
}

// takeAddr 放开 freeAddr 替这个地址占着的端口，接下来它的节点马上监听它。
func takeAddr(addr string) {
	if ln := reserved[addr]; ln != nil {
		_ = ln.Close()
		delete(reserved, addr)
	}
}

// newNode 起一个节点并登记到名册里。close 为真时在这个测试结束的时候把它关掉。
func newNode(t *testing.T, r *roster, id, addr, dir string, peers []InitialPeer, close bool) *node {
	t.Helper()
	r.add(id, addr)
	n := &node{id: id, addr: addr, dir: dir}
	n.open(t, r, peers)
	if close {
		t.Cleanup(n.close)
	}
	return n
}

func (n *node) open(t *testing.T, r *roster, peers []InitialPeer) {
	t.Helper()
	takeAddr(n.addr)
	m, err := Open(Options{
		ID: n.id, Listen: n.addr, Advert: n.addr, Token: "secret", Root: n.dir, Peers: peers,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		ReplicasOf:   r.ids,
		ResolveNode:  r.addr,
		UnknownShard: func() {},
	})
	if err != nil {
		t.Fatalf("%s 打开分区管理器失败: %v", n.id, err)
	}
	m.RegisterApplier(model.ShardRoot, kvApplier{})
	m.RegisterApplier("kv", kvApplier{})
	if err := m.Start(len(peers) == 0); err != nil {
		_ = m.Close()
		t.Fatalf("%s 启动分区管理器失败: %v", n.id, err)
	}
	n.m, n.closed = m, false
}

func (n *node) close() {
	if !n.closed {
		_ = n.m.Close()
		n.closed = true
	}
}

var letters = Range{ID: 7, Kind: "kv", Start: []byte("p"), End: []byte("z")}

// openShard 按真实做法打开一个分区：每个副本自己打开，建群由名单里排最前的那个做。
func openShard(t *testing.T, rng Range, members ...*node) {
	t.Helper()
	for _, n := range members {
		if err := n.m.Ensure(rng, true); err != nil {
			t.Fatalf("%s 打开分区 %d 失败: %v", n.id, rng.ID, err)
		}
	}
	peers := make([]Peer, 0, len(members))
	for _, n := range members {
		peers = append(peers, Peer{ID: n.id, Addr: n.addr, Voter: true})
	}
	if err := members[0].m.Bootstrap(rng.ID, peers); err != nil {
		t.Fatalf("%s 给分区 %d 建群失败: %v", members[0].id, rng.ID, err)
	}
}

func put(t *testing.T, m *Manager, shard uint64, key, val string) {
	t.Helper()
	if _, err := m.Propose(context.Background(), shard, model.Command{Op: opPut, Head: []byte(key), Data: []byte(val)}); err != nil {
		t.Fatalf("写 %s 失败: %v", key, err)
	}
}

// localValue 在这个节点自己那份上读一个键，不对齐（所以落后的时候会读不到）。
func localValue(t *testing.T, m *Manager, shard uint64, key string) (string, bool) {
	t.Helper()
	return value(t, m.ReadLocal, shard, key)
}

// readValue 先等本机追上主节点再读。
func readValue(t *testing.T, m *Manager, shard uint64, key string) (string, bool) {
	t.Helper()
	return value(t, func(id uint64, fn func(*Reader) error) error {
		return m.Read(context.Background(), id, fn)
	}, shard, key)
}

func value(t *testing.T, read func(uint64, func(*Reader) error) error, shard uint64, key string) (string, bool) {
	t.Helper()
	var got string
	var ok bool
	err := read(shard, func(r *Reader) error {
		v, has, err := r.Get([]byte(key))
		got, ok = string(v), has
		return err
	})
	if errors.Is(err, ErrNotReady) {
		// 这个节点上分区还没打开（刚关掉、还没起来）：当作没有，轮询的人会再来看。
		return "", false
	}
	if err != nil {
		t.Fatalf("读分区 %d 上的 %s 失败: %v", shard, key, err)
	}
	return got, ok
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("等不到：%s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSingleNodeWritesReadsAndRemembersAfterRestart(t *testing.T) {
	ctx := context.Background()
	n := newNode(t, newRoster(), "n1", freeAddr(t), t.TempDir(), nil, true)
	openShard(t, letters, n)
	put(t, n.m, letters.ID, "pear", "1")
	put(t, n.m, letters.ID, "plum", "2")
	if v, _ := readValue(t, n.m, letters.ID, "plum"); v != "2" {
		t.Fatalf("写进去的是 2，读出来的是 %q", v)
	}

	// 关掉重开：分区要重新打开（按名册，每个节点自己开；已经建过群的这一步什么都不做），数据应当还在。
	n.close()
	n.open(t, newRoster(), nil)
	defer n.close()
	openShard(t, letters, n)
	for key, want := range map[string]string{"pear": "1", "plum": "2"} {
		if v, ok := readValue(t, n.m, letters.ID, key); !ok || v != want {
			t.Errorf("重启之后 %s 应当还是 %q，得到 %q（有=%v）", key, want, v, ok)
		}
	}
	if _, err := n.m.Propose(ctx, letters.ID, model.Command{Op: opDel, Head: []byte("pear")}); err != nil {
		t.Fatal(err)
	}
	if _, ok := readValue(t, n.m, letters.ID, "pear"); ok {
		t.Error("删掉的键不应当再读到")
	}
	if v, ok := readValue(t, n.m, letters.ID, "plum"); !ok || v != "2" {
		t.Errorf("删 pear 不应当影响 plum，得到 %q（有=%v）", v, ok)
	}
}

func TestThreeNodesAgreeAndKeepWorkingWhenOneRestarts(t *testing.T) {
	ctx := context.Background()
	r := newRoster()
	a1, a2, a3 := freeAddr(t), freeAddr(t), freeAddr(t)
	peers := []InitialPeer{{ID: "n1", Addr: a1}, {ID: "n2", Addr: a2}, {ID: "n3", Addr: a3}}
	n1 := newNode(t, r, "n1", a1, t.TempDir(), peers, true)
	n2 := newNode(t, r, "n2", a2, t.TempDir(), peers, true)
	n3 := newNode(t, r, "n3", a3, t.TempDir(), peers, true)
	all := []*node{n1, n2, n3}
	openShard(t, letters, all...)

	// 每个节点都发起过写入：不是主节点的那个要自己把命令转给主节点。
	for i := 0; i < 18; i++ {
		put(t, all[i%3].m, letters.ID, fmt.Sprintf("s%02d", i), fmt.Sprint(i))
	}
	has := func(n *node, key string) func() bool {
		return func() bool {
			_, ok := localValue(t, n.m, letters.ID, key)
			return ok
		}
	}
	waitUntil(t, "三个节点都有最后一条", func() bool {
		return has(n1, "s17")() && has(n2, "s17")() && has(n3, "s17")()
	})
	for i := 0; i < 18; i++ {
		key, want := fmt.Sprintf("s%02d", i), fmt.Sprint(i)
		for _, n := range all {
			if v, ok := localValue(t, n.m, letters.ID, key); !ok || v != want {
				t.Fatalf("%s 上的 %s 应当是 %q，得到 %q（有=%v）", n.id, key, want, v, ok)
			}
		}
	}

	// 排最前的那个节点关掉重开：它要靠日志把停机期间的东西追上，然后照常工作。
	n1.close()
	put(t, n2.m, letters.ID, "while-away", "kept")
	waitUntil(t, "n2、n3 有停机期间写的那条", func() bool { return has(n2, "while-away")() && has(n3, "while-away")() })
	n1.open(t, r, peers)
	if err := n1.m.Ensure(letters, true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "n1 追上停机期间写的那条", has(n1, "while-away"))
	put(t, n1.m, letters.ID, "w-after-back", "1")
	waitUntil(t, "三个节点都有 n1 回来之后写的那条", func() bool {
		return has(n1, "w-after-back")() && has(n2, "w-after-back")() && has(n3, "w-after-back")()
	})

	// 去掉一个副本：剩下的两个照常读写。
	if err := n2.m.ChangeMember(ctx, letters.ID, MemberChange{Action: "remove", ID: "n3"}); err != nil {
		t.Fatal(err)
	}
	put(t, n1.m, letters.ID, "without-n3", "1")
	waitUntil(t, "n2 有去掉 n3 之后写的那条", has(n2, "without-n3"))
	if g := n1.m.Group(letters.ID); g == nil {
		t.Fatal("分区在 n1 上应当还开着")
	} else if p := g.Peers(); len(p) != 2 {
		t.Errorf("去掉一个之后应当剩 2 个成员，得到 %d 个（%v）", len(p), p)
	}
}

func TestSplitShrinksTheShardAndHandsTheRightHalfToANewOne(t *testing.T) {
	n := newNode(t, newRoster(), "n1", freeAddr(t), t.TempDir(), nil, true)
	openShard(t, letters, n)
	put(t, n.m, letters.ID, "q", "1")
	put(t, n.m, letters.ID, "u", "2")
	put(t, n.m, letters.ID, "y", "3")

	// 把末尾收到 t：这一步和别的命令一样走日志，所以每个副本都是在同一个位置切开的。
	if _, err := n.m.Propose(context.Background(), letters.ID, model.Command{Op: opShrink, Data: []byte("t")}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "分区的末尾收成 t", func() bool { return string(n.m.Group(letters.ID).Range().End) == "t" })
	if v, ok := readValue(t, n.m, letters.ID, "q"); !ok || v != "1" {
		t.Fatalf("切开之后左边这半的 q 应当还在，得到 %q（有=%v）", v, ok)
	}
	if _, ok := readValue(t, n.m, letters.ID, "y"); ok {
		t.Error("右边那半的键不应当再从旧分区读到")
	}

	// 右边那半个分区：数据本来就在同一个库里，开一个组就能用，不用搬。
	right := Range{ID: 8, Kind: "kv", Start: []byte("t"), End: []byte("z")}
	openShard(t, right, n)
	for key, want := range map[string]string{"u": "2", "y": "3"} {
		if v, ok := readValue(t, n.m, right.ID, key); !ok || v != want {
			t.Errorf("新的分区里 %s 应当是 %q，得到 %q（有=%v）", key, want, v, ok)
		}
	}
	put(t, n.m, right.ID, "x", "4")
	if v, _ := readValue(t, n.m, right.ID, "x"); v != "4" {
		t.Errorf("新的分区里写的 x 读出来是 %q", v)
	}
	if _, ok := readValue(t, n.m, letters.ID, "x"); ok {
		t.Error("旧分区里不应当看到写到新分区的键")
	}
}

func TestNodeThatStartsAloneLaterJoinsTheOthers(t *testing.T) {
	r := newRoster()
	n1 := newNode(t, r, "n1", freeAddr(t), t.TempDir(), nil, true)
	openShard(t, letters, n1)
	put(t, n1.m, letters.ID, "yearly", "1")

	// 第二个节点自己起、然后被加进来：它要先把整个分区的现状拿过去，再接着收日志。
	a2 := freeAddr(t)
	n2 := newNode(t, r, "n2", a2, t.TempDir(), nil, true)
	if err := n2.m.Ensure(letters, true); err != nil {
		t.Fatal(err)
	}
	if err := n1.m.ChangeMember(context.Background(), letters.ID, MemberChange{Action: "add", ID: "n2", Addr: a2, Voter: true}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "n2 拿到了加入之前写的那条", has(t, n2, letters.ID, "yearly"))
	put(t, n2.m, letters.ID, "yak", "2")
	waitUntil(t, "n1 有 n2 加进来之后写的那条", has(t, n1, letters.ID, "yak"))
}

func has(t *testing.T, n *node, shard uint64, key string) func() bool {
	return func() bool {
		_, ok := localValue(t, n.m, shard, key)
		return ok
	}
}

// 引擎里的键范围是定死的：根分区是 "o" 之前的整段，对象分区是 ["o", 0xC0) 里它自己那一段。
// 状态机要写范围之外的键会被当成「这个副本不可信」而停机，所以范围本身要在这里试清楚。
func TestRangeCovers(t *testing.T) {
	left := Range{ID: 7, Kind: "kv", Start: []byte("p"), End: []byte("t")}
	right := Range{ID: 8, Kind: "kv", Start: []byte("t"), End: []byte("z")}
	for key, want := range map[string]bool{"pear": true, "pt": true, "p": true, "apple": false, "t": false, "zz": false} {
		if got := left.has([]byte(key)); got != want {
			t.Errorf("左边那半管不管 %q：应当是 %v，得到 %v", key, want, got)
		}
	}
	for key, want := range map[string]bool{"t": true, "yak": true, "pear": false, "z": false, "\xff\x00": false} {
		if got := right.has([]byte(key)); got != want {
			t.Errorf("右边那半管不管 %q：应当是 %v，得到 %v", key, want, got)
		}
	}
	root := Range{ID: Root, Kind: model.ShardRoot}
	for key, want := range map[string]bool{"admin": true, "n9": true, "\x00": true, "pear": false, "o1": false} {
		if got := root.has([]byte(key)); got != want {
			t.Errorf("根分区管不管 %q：应当是 %v，得到 %v", key, want, got)
		}
	}
	// 分区的范围再宽，也不能伸到根分区或者内部记录那一段里。
	wide := Range{ID: 9, Kind: "kv", Start: []byte("a"), End: []byte("\xff")}
	for key, want := range map[string]bool{"oak": true, "pear": true, "\xbf\xff": true, "apple": false, "\xc0\x00": false, "\xd0\x00": false} {
		if got := wide.has([]byte(key)); got != want {
			t.Errorf("范围写得很宽的分区管不管 %q：应当是 %v，得到 %v", key, want, got)
		}
	}
}

func TestDirectoryIsLockedWhileOpen(t *testing.T) {
	dir := t.TempDir()
	newNode(t, newRoster(), "n1", freeAddr(t), dir, nil, true)
	a2 := freeAddr(t)
	takeAddr(a2)
	_, err := Open(Options{ID: "n2", Listen: a2, Advert: "127.0.0.1:1", Token: "x", Root: dir, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err == nil {
		t.Fatal("同一个目录被打开着的时候，再打开一次应当被拒绝")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

// openThree 起三个节点、打开 letters 这个分区，写进去一条。
func openThree(t *testing.T) (peers []InitialPeer, all []*node) {
	t.Helper()
	r := newRoster()
	a1, a2, a3 := freeAddr(t), freeAddr(t), freeAddr(t)
	peers = []InitialPeer{{ID: "n1", Addr: a1}, {ID: "n2", Addr: a2}, {ID: "n3", Addr: a3}}
	all = []*node{
		newNode(t, r, "n1", a1, t.TempDir(), peers, true),
		newNode(t, r, "n2", a2, t.TempDir(), peers, true),
		newNode(t, r, "n3", a3, t.TempDir(), peers, true),
	}
	openShard(t, letters, all...)
	put(t, all[0].m, letters.ID, "sk", "v")
	return peers, all
}

// readFastOnFollowers 让每个从节点读三次，每次都必须马上读到，不白等对齐。
func readFastOnFollowers(t *testing.T, all []*node, what string) {
	t.Helper()
	for round := 0; round < 3; round++ {
		for _, n := range all {
			if g := n.m.Group(letters.ID); g == nil || g.isLeader() {
				continue
			}
			t0 := time.Now()
			if v, ok := readValue(t, n.m, letters.ID, "sk"); !ok || v != "v" {
				t.Fatalf("%s 上应当读到 v，得到 %q（有=%v）", n.id, v, ok)
			}
			if d := time.Since(t0); d > 500*time.Millisecond {
				t.Fatalf("%s（%s之后）是从节点，第 %d 次读花了 %v：对齐在白等", n.id, what, round+1, d)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// 成员变更的日志不是命令，库对它不调 Apply。它排在最后的时候，从节点上的读对齐必须马上过去。
func TestReadsOnFollowersDoNotWaitAfterAMembershipChange(t *testing.T) {
	_, all := openThree(t)
	// n3 降成不投票的：之后它照常收日志、照常读，这条变更就是日志里的最后一条
	if err := all[1].m.ChangeMember(context.Background(), letters.ID, MemberChange{Action: "demote", ID: "n3"}); err != nil {
		t.Fatal(err)
	}
	readFastOnFollowers(t, all, "成员变更")
	if g := all[2].m.Group(letters.ID); g == nil {
		t.Fatal("分区在 n3 上应当还开着")
	} else if p := g.Peers(); len(p) != 3 {
		t.Errorf("降级不摘成员，应当还是 3 个，得到 %d 个（%v）", len(p), p)
	}
}

// 新主节点一上台会先补一条空日志，库不把它交给状态机。它排在最后的时候，从节点上的读对齐同样必须马上过去。
func TestReadsOnFollowersDoNotWaitAfterALeaderChange(t *testing.T) {
	_, all := openThree(t)
	var leader, other *node
	for _, n := range all {
		if g := n.m.Group(letters.ID); g != nil && g.isLeader() {
			leader = n
		}
	}
	if leader == nil {
		t.Fatal("应当有一个主节点")
	}
	leader.close()
	waitUntil(t, "剩下的两个选出了新主节点", func() bool {
		for _, n := range all {
			if n != leader {
				if g := n.m.Group(letters.ID); g != nil && g.isLeader() {
					other = n
				}
			}
		}
		return other != nil
	})
	// 日志里最后一条现在是新主节点补的那条空日志
	readFastOnFollowers(t, all, "换主节点")
}

// 库把一批日志交给应用线程，转头就把它记成「已应用」，本机的状态机这时还没动。从节点上的读对齐不能
// 信库记的那个位置：不然刚写到主节点的数据，马上从从节点读会读到旧的。这里让从节点的应用线程先
// 停住，写完再从它读：读必须等到状态机真的应用了才回话。
func TestReadOnAFollowerWaitsForTheStateMachineNotForTheLibrary(t *testing.T) {
	_, all := openThree(t)
	var follower *node
	for _, n := range all {
		if g := n.m.Group(letters.ID); g != nil && !g.isLeader() {
			follower = n
			break
		}
	}
	if follower == nil {
		t.Fatal("应当有从节点")
	}
	hold := make(chan struct{})
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(hold) }) }) // 先放开再关节点，不然关节点会等应用线程
	follower.m.Group(letters.ID).testHold.Store(&hold)
	put(t, all[0].m, letters.ID, "pk", "yes")

	type answer struct {
		v   string
		ok  bool
		err error
	}
	got := make(chan answer, 1)
	go func() {
		var a answer
		a.err = follower.m.Read(context.Background(), letters.ID, func(r *Reader) error {
			v, has, err := r.Get([]byte("pk"))
			a.v, a.ok = string(v), has
			return err
		})
		got <- a
	}()
	select {
	case a := <-got:
		t.Fatalf("从节点的状态机还没应用，它就回了话（%q，有=%v，%v）：读到的是旧数据", a.v, a.ok, a.err)
	case <-time.After(300 * time.Millisecond):
	}
	release.Do(func() { close(hold) })
	select {
	case a := <-got:
		if a.err != nil || !a.ok || a.v != "yes" {
			t.Fatalf("状态机应用之后应当读到 yes，得到 %q（有=%v，%v）", a.v, a.ok, a.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("放开之后读还没有回来")
	}
}

// 对齐不上的时候不能拿本机的数据回话：主节点没了、剩下的一台选不出新的主节点，它上的读要明说
// 「本机现在读不了」（ErrNotReady），由上面去请别的节点读。本机那份可能是旧的，回出去客户端就会把
// 刚写完的对象当成不存在。
func TestReadOnAFollowerThatCannotAlignIsRefused(t *testing.T) {
	r := newRoster()
	a1, a2 := freeAddr(t), freeAddr(t)
	peers := []InitialPeer{{ID: "n1", Addr: a1}, {ID: "n2", Addr: a2}}
	n1 := newNode(t, r, "n1", a1, t.TempDir(), peers, true)
	n2 := newNode(t, r, "n2", a2, t.TempDir(), peers, true)
	openShard(t, letters, n1, n2)
	put(t, n1.m, letters.ID, "pk", "yes")

	read := func(m *Manager) (string, bool, error) {
		var got string
		var ok bool
		err := m.Read(context.Background(), letters.ID, func(rd *Reader) error {
			v, has, err := rd.Get([]byte("pk"))
			got, ok = string(v), has
			return err
		})
		return got, ok, err
	}
	var leader, follower *node
	for _, n := range []*node{n1, n2} {
		if n.m.Group(letters.ID).isLeader() {
			leader = n
		} else {
			follower = n
		}
	}
	if leader == nil {
		t.Fatal("两台里找不到主节点")
	}
	// 主节点还在的时候，从节点对齐之后读得到刚写进去的
	waitUntil(t, "从节点拿到数据", func() bool {
		v, ok := localValue(t, follower.m, letters.ID, "pk")
		return ok && v == "yes"
	})
	if v, ok, err := read(follower.m); err != nil || !ok || v != "yes" {
		t.Fatalf("主节点还在，从节点上该读到 yes：得 %q（有=%v，%v）", v, ok, err)
	}

	// 主节点没了：本机那份明明有这个键，也不能拿它回话
	leader.close()
	if v, ok, err := read(follower.m); !errors.Is(err, ErrNotReady) {
		t.Fatalf("主节点没了，从节点该回「本机现在读不了」，却回了 %q（有=%v，%v）", v, ok, err)
	}
}

// 主节点一上台会在日志末尾补空日志。库不把空日志交给状态机，状态机的进度停在它前一条；
// 给人看的进度（控制台「集群节点」页的「本机这份」）不能因此一直显示落后几条。
func TestProgressCountsNoopsAtTheTailAsApplied(t *testing.T) {
	r := newRoster()
	a1, a2, a3 := freeAddr(t), freeAddr(t), freeAddr(t)
	peers := []InitialPeer{{ID: "n1", Addr: a1}, {ID: "n2", Addr: a2}, {ID: "n3", Addr: a3}}
	n1 := newNode(t, r, "n1", a1, t.TempDir(), peers, true)
	n2 := newNode(t, r, "n2", a2, t.TempDir(), peers, true)
	n3 := newNode(t, r, "n3", a3, t.TempDir(), peers, true)
	openShard(t, letters, n1, n2, n3)
	put(t, n1.m, letters.ID, "pk", "yes")

	var leader *node
	for _, n := range []*node{n1, n2, n3} {
		if n.m.Group(letters.ID).isLeader() {
			leader = n
		}
	}
	if leader == nil {
		t.Fatal("三台里找不到主节点")
	}
	// 主节点没了，剩下两台里选出一台：它先把主节点留下的那条应用掉，再在日志末尾补上空日志
	leader.close()
	var g *Group
	waitUntil(t, "另一台当选、应用完原来那条并在日志末尾补上空日志", func() bool {
		for _, n := range []*node{n1, n2, n3} {
			c := n.m.Group(letters.ID)
			if c == nil || !c.isLeader() || c.r.CommitIndex() < c.r.LastIndex() {
				continue
			}
			if v, ok := localValue(t, n.m, letters.ID, "pk"); ok && v == "yes" {
				g = c
				return true
			}
		}
		return false
	})
	if fsm := g.applied.Load(); fsm >= g.r.LastIndex() {
		t.Fatalf("主节点上台补的空日志该留在日志末尾：状态机到了第 %d 条，日志最后一条是第 %d 条", fsm, g.r.LastIndex())
	}
	applied, last := g.Progress()
	if applied != last {
		t.Fatalf("末尾只剩空日志时进度该是跟上的，却报应用到了第 %d 条、日志到最后第 %d 条", applied, last)
	}
}
