package store

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"slices"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/root"
	"github.com/Lookfukc/arkos/internal/shard"
)

// 这个文件里的数据都在根分区上：账号、用户组、会话、密钥、设置、日志、流量、名册。

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand 读不了说明系统已经不正常了
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func adminView(rec model.AdminRec) Admin {
	a := rec.Admin
	a.PasswordHash, a.TokenVersion = rec.PasswordHash, rec.TokenVersion
	return a
}

// adminRec 是 adminView 的反面：口令哈希和令牌版本不随 Admin 走 JSON，要单独放进记录里。
func adminRec(a Admin) model.AdminRec {
	return model.AdminRec{Admin: a, PasswordHash: a.PasswordHash, TokenVersion: a.TokenVersion}
}

// ---- 账号 ----

func (m *meta) CountAdmins(ctx context.Context) (int64, error) {
	return queryRoot[struct{}, int64](ctx, m.e, "CountAdmins", &struct{}{})
}

// BootstrapAdmin 建第一个管理员（只在还没有任何账号时生效）。initial 非空就是随机生成的初始密码原文，
// 这个账号首次登录后必须改密码；空表示密码来自配置，不强制改。
// 返回值里的 password 是初始密码；created 为假说明账号早就有了，什么都没做。
func (m *meta) BootstrapAdmin(ctx context.Context, name, hash, initial string) (string, bool, error) {
	// initial 是随机生成的那个密码的原文；空表示密码来自配置，这时只传哈希。
	// 这里不能再随手补一个：补出来的那个既没有生效，又会被当成「初始密码」写进启动日志。
	var res root.Res
	err := proposeRoot(ctx, m.e, root.OpBootstrap, root.BootstrapHead{Name: name, Hash: hash, Password: initial, Initial: initial != ""}, &res)
	if err != nil {
		return "", false, err
	}
	if res.Created {
		return initial, true, nil
	}
	// 已经有账号了。要是同一时刻别的节点也来建、它先建成，密码是它生成的那个。
	stored, _ := m.GetSetting(ctx, model.BootstrapPasswordKey)
	return stored, false, nil
}

func (m *meta) InsertAdmin(ctx context.Context, a *Admin) error {
	var res root.Res
	err := proposeRoot(ctx, m.e, root.OpInsertAdmin, root.AdminHead{A: adminRec(*a)}, &res)
	if err != nil {
		return err
	}
	a.ID = res.ID
	return nil
}

func (m *meta) GetAdmin(ctx context.Context, id int64) (Admin, error) {
	rec, err := get[IDArgs, model.AdminRec](ctx, m.e, "GetAdmin", &IDArgs{ID: id})
	return adminView(rec), err
}

func (m *meta) GetAdminByName(ctx context.Context, name string) (Admin, error) {
	rec, err := get[NameArgs, model.AdminRec](ctx, m.e, "GetAdminByName", &NameArgs{ID: name})
	return adminView(rec), err
}

func (m *meta) ListAdmins(ctx context.Context) ([]Admin, error) {
	recs, err := queryRoot[struct{}, []model.AdminRec](ctx, m.e, "ListAdmins", &struct{}{})
	if err != nil {
		return nil, err
	}
	out := make([]Admin, 0, len(recs))
	for _, r := range recs {
		out = append(out, adminView(r))
	}
	return out, nil
}

func (m *meta) UpdateAdminRoleGrants(ctx context.Context, id int64, role string, grants []Grant) error {
	return proposeRoot(ctx, m.e, root.OpUpdateAdminRoleGrants, root.RoleGrantsHead{ID: id, Role: role, Grants: grants}, nil)
}

func (m *meta) UpdateAdminStatus(ctx context.Context, id int64, status int) error {
	return proposeRoot(ctx, m.e, root.OpUpdateAdminStatus, root.StatusHead{ID: id, Status: status}, nil)
}

func (m *meta) UpdateAdminPassword(ctx context.Context, id int64, hash string, mustChange bool) error {
	return proposeRoot(ctx, m.e, root.OpUpdateAdminPassword, root.PasswordHead{ID: id, Hash: hash, MustChange: mustChange}, nil)
}

func (m *meta) SetAdminLastLogin(ctx context.Context, id int64, t time.Time) error {
	return proposeRoot(ctx, m.e, root.OpSetAdminLastLogin, root.AtHead{ID: id, At: t}, nil)
}

func (m *meta) DeleteAdmin(ctx context.Context, id int64) error {
	return proposeRoot(ctx, m.e, root.OpDeleteAdmin, root.IDHead{ID: id}, nil)
}

// ---- 会话 ----

func (m *meta) InsertSession(ctx context.Context, s Session) error {
	return proposeRoot(ctx, m.e, root.OpInsertSession, root.SessionHead{S: root.SessionRec{Session: s, Hash: s.TokenHash}}, nil)
}

func (m *meta) GetSession(ctx context.Context, id string) (Session, error) {
	rec, err := get[NameArgs, root.SessionRec](ctx, m.e, "GetSession", &NameArgs{ID: id})
	s := rec.Session
	s.TokenHash = rec.Hash
	return s, err
}

// RotateSession 把会话里的刷新令牌哈希换成 tokenHash。会话现在的哈希不是 expect 时返回 model.ErrStale，会话不变。
func (m *meta) RotateSession(ctx context.Context, id, expect, tokenHash string, expiresAt time.Time) error {
	return proposeRoot(ctx, m.e, root.OpRotateSession, root.RotateHead{ID: id, Hash: tokenHash, Expect: expect, Expires: expiresAt}, nil)
}

func (m *meta) DeleteSession(ctx context.Context, id string) error {
	return proposeRoot(ctx, m.e, root.OpDeleteSession, root.SIDHead{ID: id}, nil)
}

func (m *meta) DeleteAdminSessions(ctx context.Context, adminID int64, except string) error {
	return proposeRoot(ctx, m.e, root.OpDeleteAdminSessions, root.SessionsHead{ID: adminID, Except: except}, nil)
}

func (m *meta) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	var res root.Res
	err := proposeRoot(ctx, m.e, root.OpDeleteExpiredSessions, root.ExpiredHead{Now: now}, &res)
	return int64(res.N), err
}

// ---- 密钥 ----

func (m *meta) InsertKey(ctx context.Context, k *AccessKey) error {
	return proposeRoot(ctx, m.e, root.OpInsertKey, root.KeyHead{K: *k}, nil)
}

func (m *meta) GetKey(ctx context.Context, accessKey string) (AccessKey, error) {
	return get[NameArgs, model.AccessKey](ctx, m.e, "GetKey", &NameArgs{ID: accessKey})
}

func (m *meta) ListKeys(ctx context.Context) ([]AccessKey, error) {
	return queryRoot[struct{}, []model.AccessKey](ctx, m.e, "ListKeys", &struct{}{})
}

func (m *meta) UpdateKey(ctx context.Context, k *AccessKey) error {
	return proposeRoot(ctx, m.e, root.OpUpdateKey, root.KeyHead{K: *k}, nil)
}

func (m *meta) DeleteKey(ctx context.Context, accessKey string) error {
	return proposeRoot(ctx, m.e, root.OpDeleteKey, root.AKHead{AK: accessKey}, nil)
}

func (m *meta) DisableKeysByOwner(ctx context.Context, ownerID int64) (int64, error) {
	var res root.Res
	err := proposeRoot(ctx, m.e, root.OpDisableKeysByOwner, root.IDHead{ID: ownerID}, &res)
	return int64(res.N), err
}

// ---- 用户组 ----

func (m *meta) InsertGroup(ctx context.Context, g *UserGroup) error {
	var res root.Res
	err := proposeRoot(ctx, m.e, root.OpInsertGroup, root.GroupHead{G: *g, SetMembers: true, SetRestrictions: true}, &res)
	if err != nil {
		return err
	}
	g.ID = res.ID
	return nil
}

func (m *meta) GetGroup(ctx context.Context, id int64) (UserGroup, error) {
	return get[IDArgs, model.UserGroup](ctx, m.e, "GetGroup", &IDArgs{ID: id})
}

func (m *meta) ListGroups(ctx context.Context) ([]UserGroup, error) {
	return queryRoot[struct{}, []model.UserGroup](ctx, m.e, "ListGroups", &struct{}{})
}

func (m *meta) UpdateGroup(ctx context.Context, g *UserGroup) error {
	// 成员和界面限制传 nil 表示不改（管理接口的约定），所以只有带了内容才整体替换。
	return proposeRoot(ctx, m.e, root.OpUpdateGroup, root.GroupHead{G: *g, SetMembers: g.MemberIDs != nil, SetRestrictions: g.Restrictions != nil}, nil)
}

func (m *meta) DeleteGroup(ctx context.Context, id int64) error {
	return proposeRoot(ctx, m.e, root.OpDeleteGroup, root.IDHead{ID: id}, nil)
}

func (m *meta) ListUserGroups(ctx context.Context, userID int64) ([]UserGroup, error) {
	return queryRoot[IDArgs, []model.UserGroup](ctx, m.e, "ListUserGroups", &IDArgs{ID: userID})
}

// ---- 日志、设置、流量 ----

func (m *meta) InsertLoginLog(ctx context.Context, l LoginLog) error {
	return proposeRoot(ctx, m.e, root.OpInsertLoginLog, root.LoginLogHead{L: l}, nil)
}

func (m *meta) ListLoginLogs(ctx context.Context, adminID int64, page, pageSize int) (Page[LoginLog], error) {
	return queryRoot[PageArgs, model.Page[model.LoginLog]](ctx, m.e, "ListLoginLogs", &PageArgs{ID: adminID, Page: page, Size: pageSize})
}

func (m *meta) InsertOpLog(ctx context.Context, l OpLog) error {
	return proposeRoot(ctx, m.e, root.OpInsertOpLog, root.OpLogHead{L: l}, nil)
}

func (m *meta) ListOpLogs(ctx context.Context, page, pageSize int) (Page[OpLog], error) {
	return queryRoot[PageArgs, model.Page[model.OpLog]](ctx, m.e, "ListOpLogs", &PageArgs{Page: page, Size: pageSize})
}

func (m *meta) ListOpLogsByAdmin(ctx context.Context, adminID int64, page, pageSize int) (Page[OpLog], error) {
	return queryRoot[PageArgs, model.Page[model.OpLog]](ctx, m.e, "ListOpLogs", &PageArgs{ID: adminID, Page: page, Size: pageSize})
}

func (m *meta) PruneLogs(ctx context.Context, before time.Time) (int64, error) {
	var res root.Res
	err := proposeRoot(ctx, m.e, root.OpPruneLogs, root.PruneHead{Before: before}, &res)
	return int64(res.N), err
}

func (m *meta) PruneTraffic(ctx context.Context, before time.Time) (int64, error) {
	var res root.Res
	err := proposeRoot(ctx, m.e, root.OpPruneTraffic, root.PruneHead{Before: before}, &res)
	return int64(res.N), err
}

func (m *meta) GetSetting(ctx context.Context, key string) (string, error) {
	return queryRoot[NameArgs, string](ctx, m.e, "GetSetting", &NameArgs{ID: key})
}

func (m *meta) SetSetting(ctx context.Context, key, value string) error {
	return proposeRoot(ctx, m.e, root.OpSetSetting, root.SettingHead{Name: key, Value: value}, nil)
}

// EnsureSetting 没有这个设置才写入；返回的是库里最后留下的值（已有的，或者自己写进去的）。
// 几个节点同时第一次启动时用它，不会各写各的。
func (m *meta) EnsureSetting(ctx context.Context, key, value string) (string, error) {
	var kept string
	err := proposeRoot(ctx, m.e, root.OpEnsureSetting, root.SettingHead{Name: key, Value: value}, &kept)
	return kept, err
}

func (m *meta) DeleteSetting(ctx context.Context, key string) error {
	return proposeRoot(ctx, m.e, root.OpDeleteSetting, root.NameHead{Name: key}, nil)
}

func (m *meta) QueryTrafficDetail(ctx context.Context, since time.Time) ([]TrafficDetail, error) {
	return queryRoot[struct{ Since time.Time }, []model.TrafficDetail](ctx, m.e, "QueryTrafficDetail", &struct{ Since time.Time }{Since: since})
}

func (m *meta) QueryTraffic(ctx context.Context, since time.Time) ([]TrafficBucket, error) {
	return queryRoot[struct{ Since time.Time }, []model.TrafficBucket](ctx, m.e, "QueryTraffic", &struct{ Since time.Time }{Since: since})
}

// ---- 名册 ----

func (m *meta) UpsertNode(ctx context.Context, n Node) error {
	return proposeRoot(ctx, m.e, root.OpUpsertNode, root.NodeHead{N: n}, nil)
}

func (m *meta) GetNode(ctx context.Context, id string) (Node, error) {
	return get[NameArgs, model.Node](ctx, m.e, "GetNode", &NameArgs{ID: id})
}

func (m *meta) ListNodes(ctx context.Context) ([]Node, error) {
	return queryRoot[struct{}, []model.Node](ctx, m.e, "ListNodes", &struct{}{})
}

// ShardTable 是给控制台看的分区表：根分区排在最前，后面是分区表里的对象分区，每一条都带上本机此刻看到的情况。
// 根分区不在分区表里（分区表本身就是它存的），所以这里单独列出来。
func (m *meta) ShardTable(ctx context.Context) ([]ShardView, error) {
	list, err := queryRoot[struct{}, []model.Shard](ctx, m.e, "ListShards", &struct{}{})
	if err != nil {
		return nil, err
	}
	out := make([]ShardView, 0, len(list)+1)
	rootRow := ShardView{Shard: model.Shard{ID: "root", Kind: model.ShardRoot, State: model.ShardReady}}
	if g := m.e.m.Group(shard.Root); g != nil {
		for _, p := range g.Peers() {
			if p.Voter {
				rootRow.Replicas = append([]string{p.ID}, rootRow.Replicas...)
				rootRow.Voters++
			} else {
				rootRow.Replicas = append(rootRow.Replicas, p.ID)
			}
		}
		rootRow.Leader, rootRow.Here = g.Leader(), true
		rootRow.Applied, rootRow.Last = g.Progress()
	}
	out = append(out, rootRow)
	for _, s := range list {
		v := ShardView{Shard: s}
		if g := m.e.m.Group(shardID(s)); g != nil {
			v.Leader, v.Here = g.Leader(), true
			v.Applied, v.Last = g.Progress()
		}
		out = append(out, v)
	}
	return out, nil
}

// VolumeTable 是给控制台看的卷表，新的排前面，每一条带上本机这一份的情况。
func (m *meta) VolumeTable(ctx context.Context) ([]VolumeView, error) {
	list, err := queryRoot[struct{}, []model.Volume](ctx, m.e, "ListVolumes", &struct{}{})
	if err != nil {
		return nil, err
	}
	out := make([]VolumeView, len(list))
	for i, v := range list {
		out[i] = VolumeView{Volume: v}
		if f, ok := m.e.vols.Get(v.ID); ok {
			out[i].Here, out[i].Length = true, f.Length()
		}
	}
	slices.SortStableFunc(out, func(a, b VolumeView) int { return b.Created.Compare(a.Created) })
	return out, nil
}

func (m *meta) Heartbeat(ctx context.Context, id string, diskTotal, diskFree, volBytes int64) error {
	return proposeRoot(ctx, m.e, root.OpHeartbeat, root.HeartbeatHead{ID: id, DiskTotal: diskTotal, DiskFree: diskFree, VolBytes: volBytes}, nil)
}

// ClusterHealth 算集群概况：名册里几个在线、几个分区副本不够、几个分区一个在线副本都没有、几份卷比主副本短、
// 几份卷副本不够、几份卷一个在线副本都没有。
func (m *meta) ClusterHealth(ctx context.Context) (ClusterHealth, error) {
	nodes, err := m.ListNodes(ctx)
	if err != nil {
		return ClusterHealth{}, err
	}
	shards, err := m.e.loadShards(ctx)
	if err != nil {
		return ClusterHealth{}, err
	}
	vols, err := queryRoot[struct{}, []model.Volume](ctx, m.e, "ListVolumes", &struct{}{})
	if err != nil {
		return ClusterHealth{}, err
	}
	online := map[string]bool{}
	h := ClusterHealth{Leader: m.e.rootLeader(), Replicas: m.e.Replicas(), Shards: len(shards), Volumes: len(vols)}
	for _, n := range nodes {
		if n.Status == model.NodeRemoving || n.Status == model.NodeRemoved {
			continue
		}
		h.Total++
		if n.Status == model.NodeOnline {
			h.Online++
			online[n.ID] = true
			h.VolumesBehind += n.Behind // 每台自己报上来：它当副本的卷里有几个比主副本短（见 checkTail）
		}
	}
	// 目标份数拿不到时按拿得到的算：分区最多留 3 份（见 shardCopies），卷按目标副本数和节点数里小的那个。
	// 节点不够造成的「少」不是故障，加节点之后后台会补齐，不算进缺副本的数里。
	total := int(h.Total)
	wantShards := m.e.shardCopies(total)
	wantVols := min(h.Replicas, total)
	for _, s := range shards {
		if s.Kind != model.ShardObject {
			continue
		}
		n := 0
		for _, id := range s.Replicas {
			if online[id] {
				n++
			}
		}
		if n == 0 {
			h.Unavailable++
		} else if n < wantShards || len(s.Replicas) < wantShards {
			h.UnderReplicated++
		}
	}
	// 卷也一样数：还在写的和封了口的都算，正在压实、已经可以删的不算。欠着的副本由 repairVolumes 补。
	for _, v := range vols {
		if v.State == model.VolRetiring || v.State == model.VolCompacting {
			continue
		}
		n := 0
		for _, id := range v.Replicas {
			if online[id] {
				n++
			}
		}
		if n == 0 {
			h.VolumesUnavailable++
		} else if n < wantVols || len(v.Replicas) < wantVols {
			h.VolumesUnderReplicated++
		}
	}
	return h, nil
}

var _ Meta = (*meta)(nil)
var _ = shard.Root
