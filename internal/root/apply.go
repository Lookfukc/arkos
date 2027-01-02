package root

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Lookfukc/arkos/internal/model"
	"github.com/Lookfukc/arkos/internal/shard"
)

// 操作码。根分区是一台只认这些命令的状态机，每个副本照同样的顺序执行一遍。
const (
	OpBootstrap = model.OpRootBase + iota // 还没有账号时建第一个管理员，并把初始密码记下来
	OpInsertAdmin
	OpUpdateAdminRoleGrants
	OpUpdateAdminStatus
	OpUpdateAdminPassword
	OpSetAdminLastLogin
	OpDeleteAdmin
	OpInsertSession
	OpRotateSession
	OpDeleteSession
	OpDeleteAdminSessions
	OpDeleteExpiredSessions
	OpInsertKey
	OpUpdateKey
	OpDeleteKey
	OpDisableKeysByOwner
	OpTouchKeys
	OpInsertGroup
	OpUpdateGroup
	OpDeleteGroup
	OpInsertLoginLog
	OpInsertOpLog
	OpPruneLogs
	OpSetSetting
	OpDeleteSetting
	OpAddTraffic
	OpUpsertNode
	OpHeartbeat
	OpSetNodeStatus
	OpSetNodeVoter
	OpDeleteNode
	OpPutShard
	OpPutVolume
	OpCreateBucket
	OpUpdateBucket
	OpDeleteBucket
	OpPutUploadIndex
	OpDelUploadIndex
	OpDeleteVolume // 卷里的数据全部搬走、文件也删了：记录一并删掉
	// 没有才写：几个节点同时第一次启动时各带一个值来，留下最先到的那一个，后来的拿到库里已有的值
	OpEnsureSetting
	// 删掉太旧的流量记录（按小时的合计和明细一起删）
	OpPruneTraffic
)

// ---- 命令头 ----

type BootstrapHead struct {
	Name     string `json:"name"`
	Hash     string `json:"hash"`
	Password string `json:"pw,omitempty"` // 自动生成的初始密码，改掉之前每次启动照样打印
	Initial  bool   `json:"initial,omitempty"`
}

type AdminHead struct {
	A model.AdminRec `json:"a"`
}

type RoleGrantsHead struct {
	ID     int64         `json:"id"`
	Role   string        `json:"role"`
	Grants []model.Grant `json:"grants"`
}

type StatusHead struct {
	ID     int64 `json:"id"`
	Status int   `json:"status"`
}

type PasswordHead struct {
	ID            int64  `json:"id"`
	Hash          string `json:"hash"`
	MustChange    bool   `json:"must,omitempty"`
	ForgetInitial bool   `json:"forget,omitempty"` // 改掉了初始密码：把记下来的那份删掉
}

type AtHead struct {
	ID int64     `json:"id"`
	At time.Time `json:"at"`
}

type IDHead struct {
	ID int64 `json:"id"`
}

type SessionHead struct {
	S SessionRec `json:"s"`
}

type RotateHead struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
	// Expect 是会话此刻的哈希：对不上说明这个刷新令牌已经用过或者作废了，这次轮换不生效。
	Expect  string    `json:"expect,omitempty"`
	Expires time.Time `json:"expires"`
}

type SIDHead struct {
	ID string `json:"id"`
}

type SessionsHead struct {
	ID     int64  `json:"id"`
	Except string `json:"except,omitempty"` // 这个会话不动
}

type ExpiredHead struct {
	Now time.Time `json:"now"`
}

type KeyHead struct {
	K model.AccessKey `json:"k"`
}

type AKHead struct {
	AK string `json:"ak"`
}

type TouchHead struct {
	Items []TouchItem `json:"items"`
}

// TouchItem 是「这把密钥在这个时间用过」。
type TouchItem struct {
	Key string    `json:"key"`
	At  time.Time `json:"at"`
}

type GroupHead struct {
	G               model.UserGroup `json:"g"`
	SetMembers      bool            `json:"members,omitempty"`  // 按 G.MemberIDs 整体替换成员
	SetRestrictions bool            `json:"restrict,omitempty"` // 按 G.Restrictions 改限制
}

type LoginLogHead struct {
	L model.LoginLog `json:"l"`
}
type OpLogHead struct {
	L model.OpLog `json:"l"`
}

type PruneHead struct {
	Before time.Time `json:"before"`
}

type SettingHead struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type NameHead struct {
	Name string `json:"name"`
}

type TrafficHead struct {
	Buckets []model.TrafficBucket `json:"b"`
	Details []model.TrafficDetail `json:"d"`
}

type NodeHead struct {
	N model.Node `json:"n"`
}

type HeartbeatHead struct {
	ID        string `json:"id"`
	DiskTotal int64  `json:"total"`
	DiskFree  int64  `json:"free"`
	VolBytes  int64  `json:"vol"`
	Behind    int    `json:"behind"` // 本机当副本、却比主副本短的卷数
}

type NodeStatusHead struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type VoterHead struct {
	ID    string `json:"id"`
	Voter bool   `json:"voter"`
}

type ShardHead struct {
	ID uint64      `json:"id"`
	S  model.Shard `json:"s"`
}
type VolumeHead struct {
	V model.Volume `json:"v"`
}
type BucketHead struct {
	B model.Bucket `json:"b"`
}

type UploadIndexHead struct {
	ID  string `json:"id"`
	B   uint64 `json:"b"`
	Key string `json:"k"`
}

type UploadIndexesHead struct {
	IDs []string `json:"ids"`
}

// Res 是写命令的返回值，哪个字段有用看是哪条命令。
type Res struct {
	ID      int64 `json:"id,omitempty"`
	N       int   `json:"n,omitempty"`
	Created bool  `json:"created,omitempty"`
	Deleted bool  `json:"deleted,omitempty"`
}

// Applier 是根分区的状态机。
type Applier struct{}

func NewApplier() *Applier { return &Applier{} }

func head[T any](cmd model.Command) (T, error) {
	var h T
	err := cmd.HeadJSON(&h)
	return h, err
}

func badHead(err error) error { return model.Fatal(err) }

func unknownOp(op uint32) error { return fmt.Errorf("根分区不认识这个操作码：%d", op) }

// Apply 执行一条命令。返回的 error 是「这件事办不成」的业务结果；库坏了才返回带 model.Fatal 的错误。
func (*Applier) Apply(tx *shard.Tx, _ uint64, cmd model.Command) (any, error) {
	switch cmd.Op {
	case OpBootstrap:
		h, err := head[BootstrapHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		if n, err := countRange(tx, rangeOf(kAdmin)); err != nil {
			return nil, err
		} else if n > 0 {
			return Res{}, nil
		}
		id, err := nextID(tx, "admin")
		if err != nil {
			return nil, err
		}
		a := model.AdminRec{Admin: model.Admin{
			ID: id, UserName: h.Name, Role: model.RoleSuperAdmin, Status: 1,
			MustChangePwd: h.Initial, CreatedAt: cmd.At,
		}, PasswordHash: h.Hash, TokenVersion: 1}
		if err := putAdmin(tx, a); err != nil {
			return nil, err
		}
		if h.Initial {
			if err := tx.Put(settingKey(model.BootstrapPasswordKey), []byte(h.Password)); err != nil {
				return nil, err
			}
		}
		return Res{ID: id, Created: true}, nil

	case OpInsertAdmin:
		h, err := head[AdminHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		if free, err := nameFree(tx, kAName, h.A.UserName); err != nil {
			return nil, err
		} else if !free {
			return nil, model.ErrNameTaken
		}
		if h.A.ID, err = nextID(tx, "admin"); err != nil {
			return nil, err
		}
		if h.A.CreatedAt.IsZero() {
			h.A.CreatedAt = cmd.At
		}
		if h.A.TokenVersion == 0 {
			h.A.TokenVersion = 1
		}
		return Res{ID: h.A.ID}, putAdmin(tx, h.A)

	case OpUpdateAdminRoleGrants:
		h, err := head[RoleGrantsHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		a, err := loadAdmin(tx, h.ID)
		if err != nil {
			return nil, err
		}
		a.Role, a.Grants = h.Role, h.Grants
		if a.Role == "" {
			a.Role = model.RoleUser
		}
		return nil, putAdmin(tx, a)

	case OpUpdateAdminStatus:
		h, err := head[StatusHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		a, err := loadAdmin(tx, h.ID)
		if err != nil {
			return nil, err
		}
		a.Status = h.Status
		if err := putAdmin(tx, a); err != nil {
			return nil, err
		}
		if h.Status == 0 {
			return Res{}, dropSessions(tx, h.ID, "")
		}
		return nil, nil

	case OpUpdateAdminPassword:
		h, err := head[PasswordHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		a, err := loadAdmin(tx, h.ID)
		if err != nil {
			return nil, err
		}
		a.PasswordHash, a.MustChangePwd, a.TokenVersion = h.Hash, h.MustChange, a.TokenVersion+1
		if err := putAdmin(tx, a); err != nil {
			return nil, err
		}
		if err := dropSessions(tx, h.ID, ""); err != nil {
			return nil, err
		}
		if h.ForgetInitial {
			if err := tx.Del(settingKey(model.BootstrapPasswordKey)); err != nil {
				return nil, err
			}
		}
		return nil, nil

	case OpSetAdminLastLogin:
		h, err := head[AtHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		a, err := loadAdmin(tx, h.ID)
		if err != nil {
			return nil, err
		}
		a.LastLoginAt = &h.At
		return nil, putAdmin(tx, a)

	case OpDeleteAdmin:
		h, err := head[IDHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		a, err := loadAdmin(tx, h.ID)
		if err != nil {
			return nil, err
		}
		if err := tx.Del(adminKey(h.ID)); err != nil {
			return nil, err
		}
		if err := tx.Del(adminNameKey(a.UserName)); err != nil {
			return nil, err
		}
		if err := dropSessions(tx, h.ID, ""); err != nil {
			return nil, err
		}
		if err := forgetMemberships(tx, h.ID); err != nil {
			return nil, err
		}
		// 账号没了，它名下的密钥跟着删（停用账号才是只停用密钥）。
		return Res{}, deleteKeysByOwner(tx, h.ID)

	case OpInsertSession:
		h, err := head[SessionHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		if err := save(tx, sessionKey(h.S.ID), h.S); err != nil {
			return nil, err
		}
		return nil, tx.Put(sessByKey(h.S.AdminID, h.S.ID), nil)

	case OpRotateSession:
		h, err := head[RotateHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		s, err := loadSession(tx, h.ID)
		if err != nil {
			return nil, err
		}
		// 刷新令牌只用一次：哈希已经不是读出来的那一个，说明同一令牌已经被另一个请求换过，这次不生效。
		if h.Expect != "" && s.Hash != h.Expect {
			return nil, model.ErrStale
		}
		s.Hash, s.ExpiresAt = h.Hash, h.Expires
		return nil, save(tx, sessionKey(h.ID), s)

	case OpDeleteSession:
		h, err := head[SIDHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		return Res{Deleted: true}, delSession(tx, h.ID)

	case OpDeleteAdminSessions:
		h, err := head[SessionsHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		return nil, dropSessions(tx, h.ID, h.Except)

	case OpDeleteExpiredSessions:
		h, err := head[ExpiredHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		var dead []string
		s := rangeOf(kSession)
		err = tx.Scan(s.Lo, s.Hi, func(k []byte, val func() []byte) (bool, error) {
			var s SessionRec
			if err := json.Unmarshal(val(), &s); err != nil {
				return false, model.Fatal(err)
			}
			if s.ExpiresAt.Before(h.Now) {
				dead = append(dead, s.ID)
			}
			return true, nil
		})
		if err != nil {
			return nil, err
		}
		for _, sid := range dead {
			if err := delSession(tx, sid); err != nil {
				return nil, err
			}
		}
		return Res{N: len(dead)}, nil

	case OpInsertKey:
		h, err := head[KeyHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		if free, err := nameFree(tx, kKey, h.K.AccessKey); err != nil {
			return nil, err
		} else if !free {
			return nil, model.ErrNameTaken
		}
		if h.K.CreatedAt.IsZero() {
			h.K.CreatedAt = cmd.At
		}
		return nil, save(tx, keyKey(h.K.AccessKey), h.K)

	case OpUpdateKey:
		h, err := head[KeyHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		k, ok, err := load[model.AccessKey](tx, keyKey(h.K.AccessKey))
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, model.ErrNotFound
		}
		k.Name, k.Grants, k.Enabled, k.ExpiresAt = h.K.Name, h.K.Grants, h.K.Enabled, h.K.ExpiresAt
		k.DisabledBy, k.ExpiresBy = h.K.DisabledBy, h.K.ExpiresBy
		return nil, save(tx, keyKey(h.K.AccessKey), k)

	case OpDeleteKey:
		h, err := head[AKHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		if _, ok, err := load[model.AccessKey](tx, keyKey(h.AK)); err != nil {
			return nil, err
		} else if !ok {
			return nil, model.ErrNotFound
		}
		return nil, tx.Del(keyKey(h.AK))

	case OpDisableKeysByOwner:
		h, err := head[IDHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		n, err := setKeysByOwner(tx, h.ID, false)
		if err != nil {
			return nil, err
		}
		return Res{N: n}, nil

	case OpTouchKeys:
		h, err := head[TouchHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		for _, it := range h.Items {
			k, ok, err := load[model.AccessKey](tx, keyKey(it.Key))
			if err != nil {
				return nil, err
			}
			if !ok || (k.LastUsedAt != nil && !k.LastUsedAt.Before(it.At)) {
				continue
			}
			at := it.At
			k.LastUsedAt = &at
			if err := save(tx, keyKey(it.Key), k); err != nil {
				return nil, err
			}
		}
		return nil, nil

	case OpInsertGroup:
		h, err := head[GroupHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		if free, err := nameFree(tx, kGName, h.G.Name); err != nil {
			return nil, err
		} else if !free {
			return nil, model.ErrNameTaken
		}
		if h.G.ID, err = nextID(tx, "group"); err != nil {
			return nil, err
		}
		if h.G.CreatedAt.IsZero() {
			h.G.CreatedAt = cmd.At
		}
		members := h.G.MemberIDs
		h.G.MemberIDs = nil
		if err := putGroup(tx, h.G); err != nil {
			return nil, err
		}
		if err := setMembers(tx, h.G.ID, members); err != nil {
			return nil, err
		}
		return Res{ID: h.G.ID}, nil

	case OpUpdateGroup:
		h, err := head[GroupHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		g, err := loadGroup(tx, h.G.ID)
		if err != nil {
			return nil, err
		}
		if g.Name != h.G.Name {
			if free, err := nameFree(tx, kGName, h.G.Name); err != nil {
				return nil, err
			} else if !free {
				return nil, model.ErrNameTaken
			}
			if err := tx.Del(groupNameKey(g.Name)); err != nil {
				return nil, err
			}
		}
		g.Name, g.Description, g.Grants = h.G.Name, h.G.Description, h.G.Grants
		if h.SetRestrictions {
			g.Restrictions = h.G.Restrictions
		}
		if err := putGroup(tx, g); err != nil {
			return nil, err
		}
		if h.SetMembers {
			if err := setMembers(tx, g.ID, h.G.MemberIDs); err != nil {
				return nil, err
			}
		}
		return nil, nil

	case OpDeleteGroup:
		h, err := head[IDHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		g, err := loadGroup(tx, h.ID)
		if err != nil {
			return nil, err
		}
		if err := setMembers(tx, g.ID, nil); err != nil {
			return nil, err
		}
		if err := tx.Del(groupKey(g.ID)); err != nil {
			return nil, err
		}
		return nil, tx.Del(groupNameKey(g.Name))

	case OpInsertLoginLog:
		h, err := head[LoginLogHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		return Res{}, insertLog(tx, kLogin, kLoginBy, &h.L.ID, &h.L.CreatedAt, h.L, cmd.At)

	case OpInsertOpLog:
		h, err := head[OpLogHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		return Res{}, insertLog(tx, kOp, kOpBy, &h.L.ID, &h.L.CreatedAt, h.L, cmd.At)

	case OpPruneLogs:
		h, err := head[PruneHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		n := 0
		for _, kind := range []byte{kLogin, kOp} {
			c, err := pruneKind(tx, kind, h.Before)
			if err != nil {
				return nil, err
			}
			n += c
		}
		return Res{N: n}, nil

	case OpPruneTraffic:
		h, err := head[PruneHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		n, err := pruneTraffic(tx, h.Before)
		if err != nil {
			return nil, err
		}
		return Res{N: n}, nil

	case OpSetSetting:
		h, err := head[SettingHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		return nil, tx.Put(settingKey(h.Name), []byte(h.Value))

	case OpEnsureSetting:
		h, err := head[SettingHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		if v, ok, err := tx.Get(settingKey(h.Name)); err != nil {
			return nil, err
		} else if ok {
			return string(v), nil
		}
		if err := tx.Put(settingKey(h.Name), []byte(h.Value)); err != nil {
			return nil, err
		}
		return h.Value, nil

	case OpDeleteSetting:
		h, err := head[NameHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		return nil, tx.Del(settingKey(h.Name))

	case OpAddTraffic:
		h, err := head[TrafficHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		for i := range h.Buckets {
			b := h.Buckets[i]
			key := strKey(kTraffic, b.Hour)
			if old, ok, err := load[model.TrafficBucket](tx, key); err != nil {
				return nil, err
			} else if ok {
				b.IngressBytes += old.IngressBytes
				b.EgressBytes += old.EgressBytes
				b.Requests += old.Requests
			}
			if err := save(tx, key, b); err != nil {
				return nil, err
			}
		}
		for i := range h.Details {
			d := h.Details[i]
			key := trafficByKey(d.Hour, d.Bucket, d.Op)
			if old, ok, err := load[model.TrafficDetail](tx, key); err != nil {
				return nil, err
			} else if ok {
				d.IngressBytes += old.IngressBytes
				d.EgressBytes += old.EgressBytes
				d.Requests += old.Requests
			}
			if err := save(tx, key, d); err != nil {
				return nil, err
			}
		}
		return nil, nil

	case OpUpsertNode:
		h, err := head[NodeHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		n := h.N
		if old, ok, err := load[model.Node](tx, nodeKey(n.ID)); err != nil {
			return nil, err
		} else if ok {
			if n.StartedAt.IsZero() {
				n.StartedAt = old.StartedAt
			}
		}
		if n.LastSeen.IsZero() {
			n.LastSeen = cmd.At
		}
		if n.StartedAt.IsZero() {
			n.StartedAt = n.LastSeen
		}
		return nil, save(tx, nodeKey(n.ID), n)

	case OpHeartbeat:
		h, err := head[HeartbeatHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		n, err := loadNode(tx, h.ID)
		if err != nil {
			return nil, err
		}
		n.LastSeen = cmd.At
		n.DiskTotal, n.DiskFree, n.VolBytes, n.Behind = h.DiskTotal, h.DiskFree, h.VolBytes, h.Behind
		if n.Status != model.NodeRemoving && n.Status != model.NodeRemoved {
			n.Status = model.NodeOnline
		}
		return nil, save(tx, nodeKey(n.ID), n)

	case OpSetNodeStatus:
		h, err := head[NodeStatusHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		n, err := loadNode(tx, h.ID)
		if err != nil {
			return nil, err
		}
		n.Status = h.Status
		return nil, save(tx, nodeKey(n.ID), n)

	case OpSetNodeVoter:
		h, err := head[VoterHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		n, err := loadNode(tx, h.ID)
		if err != nil {
			return nil, err
		}
		n.Voter = h.Voter
		return nil, save(tx, nodeKey(n.ID), n)

	case OpDeleteNode:
		h, err := head[NameHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		if _, ok, err := load[model.Node](tx, nodeKey(h.Name)); err != nil {
			return nil, err
		} else if !ok {
			return nil, model.ErrNotFound
		}
		return nil, tx.Del(nodeKey(h.Name))

	case OpPutShard:
		h, err := head[ShardHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		h.S.ID = model.ShardID(h.ID)
		// 整行提交要带上读到它的时候的版本号。量大小的、补副本的、改状态的、切范围的都会改这一行：
		// 谁拿着旧行整行写回来，就把别人刚写的盖掉了（比如把刚补上的副本抹掉）。对不上就拒绝，让提交的人重读再提交。
		cur, found, lerr := load[model.Shard](tx, shardKey(h.ID))
		if lerr != nil {
			return nil, lerr
		}
		if found && cur.Rev != h.S.Rev {
			return nil, model.ErrStale
		}
		if !found && h.S.Rev != 0 {
			return nil, model.ErrNotFound // 这一行已经不在了
		}
		h.S.Rev++
		return nil, save(tx, shardKey(h.ID), h.S)

	case OpPutVolume:
		h, err := head[VolumeHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		// 整行提交要带上读到它的时候的版本号。改状态的、换副本的、封口的、退场的都会改这一行：
		// 拿着旧行整行写回来，就把别人刚写的盖掉了（比如把已经退场删掉的行写回来）。对不上就拒绝，让提交的人重读再提交。
		cur, found, lerr := load[model.Volume](tx, volumeKey(h.V.ID))
		if lerr != nil {
			return nil, lerr
		}
		if found && cur.Rev != h.V.Rev {
			return nil, model.ErrStale
		}
		if !found && h.V.Rev != 0 {
			return nil, model.ErrNotFound // 这一行已经不在了
		}
		h.V.Rev++
		return nil, save(tx, volumeKey(h.V.ID), h.V)

	case OpCreateBucket:
		h, err := head[BucketHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		if err := model.ValidateBucketName(h.B.Name); err != nil {
			return nil, err
		}
		if h.B.ID == 0 {
			return nil, model.ErrInvalidArgument
		}
		if free, err := nameFree(tx, kBucket, h.B.Name); err != nil {
			return nil, err
		} else if !free {
			return nil, model.ErrBucketAlreadyOwned
		}
		if _, taken, err := load[string](tx, bNameKey(h.B.ID)); err != nil {
			return nil, err
		} else if taken {
			return nil, model.ErrNameTaken // 编号撞上了（随机的），换个编号再来
		}
		b := h.B
		b.CreatedAt, b.Deleting = cmd.At, false
		if err := save(tx, bucketKey(b.Name), b); err != nil {
			return nil, err
		}
		return nil, save(tx, bNameKey(b.ID), b.Name)

	case OpUpdateBucket:
		h, err := head[BucketHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		b, ok, err := load[model.Bucket](tx, bucketKey(h.B.Name))
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, model.ErrNoSuchBucket
		}
		b.PublicRead, b.QuotaBytes, b.Deleting = h.B.PublicRead, h.B.QuotaBytes, h.B.Deleting
		return nil, save(tx, bucketKey(b.Name), b)

	case OpDeleteBucket:
		h, err := head[NameHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		b, ok, err := load[model.Bucket](tx, bucketKey(h.Name))
		if err != nil || !ok {
			return Res{Deleted: false}, err
		}
		if err := tx.Del(bucketKey(b.Name)); err != nil {
			return nil, err
		}
		return Res{Deleted: true}, tx.Del(bNameKey(b.ID))

	case OpPutUploadIndex:
		h, err := head[UploadIndexHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		return nil, save(tx, uploadKey(h.ID), UploadIndex{B: h.B, Key: h.Key})

	case OpDelUploadIndex:
		h, err := head[UploadIndexesHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		for _, id := range h.IDs {
			if err := tx.Del(uploadKey(id)); err != nil {
				return nil, err
			}
		}
		return nil, nil

	case OpDeleteVolume:
		h, err := head[NameHead](cmd)
		if err != nil {
			return nil, badHead(err)
		}
		return nil, tx.Del(volumeKey(h.Name))
	}
	return nil, model.Fatal(unknownOp(cmd.Op))
}

// ---- 小工具：事务里的读写 ----

func load[T any](tx *shard.Tx, key []byte) (T, bool, error) {
	var v T
	raw, ok, err := tx.Get(key)
	if err != nil || !ok {
		return v, false, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, false, model.Fatal(err)
	}
	return v, true, nil
}

func save(tx *shard.Tx, key []byte, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return model.Fatal(err)
	}
	return tx.Put(key, raw)
}

func countRange(tx *shard.Tx, s span) (int64, error) {
	var n int64
	err := tx.Scan(s.Lo, s.Hi, func(_ []byte, _ func() []byte) (bool, error) { n++; return true, nil })
	return n, err
}

// nextID 把一个计数器加一，返回新值。
func nextID(tx *shard.Tx, name string) (int64, error) {
	var cur int64
	if v, ok, err := tx.Get(counterKey(name)); err != nil {
		return 0, err
	} else if ok && len(v) == 8 {
		cur = int64(binary.BigEndian.Uint64(v))
	}
	cur++
	return cur, tx.Put(counterKey(name), model.PutId(nil, uint64(cur)))
}

// nameFree 看「这类记录里有没有叫这个名字的」。
func nameFree(tx *shard.Tx, kind byte, name string) (bool, error) {
	key := strKey(kind, name)
	if kind == kBucket {
		key = bucketKey(name)
	}
	_, ok, err := tx.Get(key)
	return !ok, err
}

func loadAdmin(tx *shard.Tx, id int64) (model.AdminRec, error) {
	a, ok, err := load[model.AdminRec](tx, adminKey(id))
	if err != nil {
		return a, err
	}
	if !ok {
		return a, model.ErrNotFound
	}
	return a, nil
}

// putAdmin 写账号记录和「登录名 → 编号」。
func putAdmin(tx *shard.Tx, a model.AdminRec) error {
	if err := save(tx, adminKey(a.ID), a); err != nil {
		return err
	}
	return save(tx, adminNameKey(a.UserName), a.ID)
}

func loadSession(tx *shard.Tx, sid string) (SessionRec, error) {
	s, ok, err := load[SessionRec](tx, sessionKey(sid))
	if err != nil {
		return s, err
	}
	if !ok {
		return s, model.ErrNotFound
	}
	return s, nil
}

func loadNode(tx *shard.Tx, id string) (model.Node, error) {
	n, ok, err := load[model.Node](tx, nodeKey(id))
	if err != nil {
		return n, err
	}
	if !ok {
		return n, model.ErrNotFound
	}
	return n, nil
}

func delSession(tx *shard.Tx, sid string) error {
	s, err := loadSession(tx, sid)
	if err != nil {
		return err
	}
	if err := tx.Del(sessionKey(sid)); err != nil {
		return err
	}
	return tx.Del(sessByKey(s.AdminID, sid))
}

// dropSessions 删掉某个账号的全部会话（except 那一个留着）。
func dropSessions(tx *shard.Tx, admin int64, except string) error {
	s := rangeOfMember(kSessBy, admin)
	var dead []string
	err := tx.Scan(s.Lo, s.Hi, func(k []byte, _ func() []byte) (bool, error) {
		sid := string(k[9:])
		if sid != except {
			dead = append(dead, sid)
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	for _, sid := range dead {
		if err := delSession(tx, sid); err != nil {
			return err
		}
	}
	return nil
}

// deleteKeysByOwner 删掉某个账号名下的全部密钥。
func deleteKeysByOwner(tx *shard.Tx, owner int64) error {
	s := rangeOf(kKey)
	var dead [][]byte
	err := tx.Scan(s.Lo, s.Hi, func(k []byte, val func() []byte) (bool, error) {
		var ak model.AccessKey
		if err := json.Unmarshal(val(), &ak); err != nil {
			return false, model.Fatal(err)
		}
		if ak.OwnerID == owner {
			dead = append(dead, append([]byte(nil), k...))
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	for _, k := range dead {
		if err := tx.Del(k); err != nil {
			return err
		}
	}
	return nil
}

// setKeysByOwner 把某个账号名下还开着的密钥全部停用（enable 为真时反过来全部启用，目前用不到）。
func setKeysByOwner(tx *shard.Tx, owner int64, enable bool) (int, error) {
	type change struct {
		key string
		k   model.AccessKey
	}
	var changes []change
	s := rangeOf(kKey)
	err := tx.Scan(s.Lo, s.Hi, func(k []byte, val func() []byte) (bool, error) {
		var ak model.AccessKey
		if err := json.Unmarshal(val(), &ak); err != nil {
			return false, model.Fatal(err)
		}
		if ak.OwnerID == owner && ak.Enabled != enable {
			ak.Enabled = enable
			changes = append(changes, change{string(k[1:]), ak})
		}
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	for _, c := range changes {
		if err := save(tx, keyKey(c.key), c.k); err != nil {
			return 0, err
		}
	}
	return len(changes), nil
}

func loadGroup(tx *shard.Tx, id int64) (model.UserGroup, error) {
	g, ok, err := load[model.UserGroup](tx, groupKey(id))
	if err != nil {
		return g, err
	}
	if !ok {
		return g, model.ErrNotFound
	}
	return g, nil
}

// putGroup 写用户组记录和「组名 → 编号」。
func putGroup(tx *shard.Tx, g model.UserGroup) error {
	if err := save(tx, groupKey(g.ID), g); err != nil {
		return err
	}
	return save(tx, groupNameKey(g.Name), g.ID)
}

// setMembers 把一个组的成员整体换成 members（两边各写一条：组 → 成员、人 → 组）。
func setMembers(tx *shard.Tx, gid int64, members []int64) error {
	var gone [][]byte
	s := rangeOfGroup(gid)
	err := tx.Scan(s.Lo, s.Hi, func(k []byte, _ func() []byte) (bool, error) {
		uid := binary.BigEndian.Uint64(k[9:])
		gone = append(gone, append([]byte(nil), k...), inGroupKey(int64(uid), gid))
		return true, nil
	})
	if err != nil {
		return err
	}
	for _, k := range gone {
		if err := tx.Del(k); err != nil {
			return err
		}
	}
	for _, uid := range members {
		if err := tx.Put(memberKey(gid, uid), nil); err != nil {
			return err
		}
		if err := tx.Put(inGroupKey(uid, gid), nil); err != nil {
			return err
		}
	}
	return nil
}

// forgetMemberships 把一个人从所有组里拿掉。
func forgetMemberships(tx *shard.Tx, uid int64) error {
	s := rangeOfMember(kInGroup, uid)
	var gone [][]byte
	err := tx.Scan(s.Lo, s.Hi, func(k []byte, _ func() []byte) (bool, error) {
		gid := int64(binary.BigEndian.Uint64(k[9:]))
		gone = append(gone, append([]byte(nil), k...), memberKey(gid, uid))
		return true, nil
	})
	if err != nil {
		return err
	}
	for _, k := range gone {
		if err := tx.Del(k); err != nil {
			return err
		}
	}
	return nil
}

// insertLog 写一条日志：记录本身放在 kind 那一类里，再加上「某个人的」索引（放在 by 那一类里，值为空）。
// 编号和时间为空时现取。
func insertLog(tx *shard.Tx, kind, by byte, id *int64, at *time.Time, rec any, now time.Time) error {
	var err error
	if *id, err = nextID(tx, "log"); err != nil {
		return err
	}
	if at.IsZero() {
		*at = now
	}
	admin := int64(0)
	switch r := rec.(type) {
	case model.LoginLog:
		admin = r.AdminID
	case model.OpLog:
		admin = r.AdminID
	}
	if err := save(tx, logKey(kind, *at, *id), rec); err != nil {
		return err
	}
	return tx.Put(logByKey(by, admin, *at, *id), nil)
}

// pruneKind 删掉某一类日志里时间早于 before 的（记录和「某个人的」索引一起删），返回删了几条。
func pruneKind(tx *shard.Tx, kind byte, before time.Time) (int, error) {
	by := byte(kLoginBy)
	if kind == kOp {
		by = kOpBy
	}
	type one struct{ main, index []byte }
	var dead []one
	lo, hi := logKeyFrom(kind, before), []byte{kind + 1}
	err := tx.Scan(lo, hi, func(k []byte, val func() []byte) (bool, error) {
		var who struct {
			AdminID int64 `json:"adminId"`
		}
		if err := json.Unmarshal(val(), &who); err != nil {
			return false, model.Fatal(err)
		}
		dead = append(dead, one{
			main:  append([]byte(nil), k...),
			index: logByKey(by, who.AdminID, logTime(k), logSeq(k)),
		})
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	for _, d := range dead {
		if err := tx.Del(d.main); err != nil {
			return 0, err
		}
		if err := tx.Del(d.index); err != nil {
			return 0, err
		}
	}
	return len(dead), nil
}

// pruneTrafficMax 是一次最多删几条流量记录。头一回清的时候可能已经积了很多，分几次删，
// 一次别把根分区占太久。
const pruneTrafficMax = 20000

// pruneTraffic 删掉时间早于 before 的流量记录，返回删了几条。
// 按小时的合计和「小时 · 桶 · 操作」的明细一起删：只删一样，报表里合计和明细就对不上。
// 键都是「种类 + 小时」开头的，所以按小时比大小就是按时间。删到 pruneTrafficMax 条就停，剩下的下一次再删。
func pruneTraffic(tx *shard.Tx, before time.Time) (int, error) {
	n := 0
	for _, kind := range []byte{kTraffic, kTrafficBy} {
		// 从这个种类最小的键到 before 那个小时，正好是比 before 早的那些。
		lo, hi := strKey(kind, ""), strKey(kind, before.UTC().Format(hourLayout))
		var dead [][]byte
		err := tx.Scan(lo, hi, func(k []byte, _ func() []byte) (bool, error) {
			if n+len(dead) >= pruneTrafficMax {
				return false, nil
			}
			dead = append(dead, append([]byte(nil), k...))
			return true, nil
		})
		if err != nil {
			return 0, err
		}
		for _, k := range dead {
			if err := tx.Del(k); err != nil {
				return 0, err
			}
		}
		n += len(dead)
	}
	return n, nil
}
