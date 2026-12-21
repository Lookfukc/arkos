package root

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"sort"
	"time"

	"arkos/internal/model"
	"arkos/internal/shard"
)

// 根分区存的是整个集群共用的那部分：账号、用户组、密钥、会话、桶目录、节点名册、分区表、卷表、设置、日志、流量。
// 键的第一个字节说明这条是什么（都不和对象分区的 'o' 撞）：
//
//	B<桶名>0                        桶
//	I<桶编号>                       桶名（按编号找桶）
//	A<账号编号>    N<登录名>          账号、按登录名找账号
//	G<组编号>    g<组名>              用户组、按组名找用户组
//	M<组编号><账号编号>               组成员
//	m<账号编号><组编号>               某个人在哪些组
//	K<AK>                           访问密钥
//	S<会话号>     c<账号编号><会话号>  会话、某个人的会话
//	C<设置名>                       设置
//	D<节点名>                       节点
//	H<分区号>     V<卷号>            分区、卷
//	L<倒序键>     l<账号编号><倒序键>  登录记录、某人的登录记录
//	O<倒序键>     b<账号编号><倒序键>  操作记录、某人的操作记录
//	T<小时>                         流量
//	f<小时>0<桶名>0<操作名>          流量明细（某个桶的某种操作）
//	U<上传号>                       上传号 → 桶编号 + 对象名
//	#<名字>                         计数器（编号自增）
//
// 根分区管的键范围是 [0x00, 'o')：这里的第一个字节都必须小于 'o'（见 TestKeyPrefixesStayInRootRange）。
const (
	kBucket    = 'B'
	kBName     = 'I'
	kAdmin     = 'A'
	kAName     = 'N'
	kGroup     = 'G'
	kGName     = 'g'
	kMember    = 'M'
	kInGroup   = 'm'
	kKey       = 'K'
	kSession   = 'S'
	kSessBy    = 'c'
	kSetting   = 'C'
	kNode      = 'D'
	kShard     = 'H'
	kVolume    = 'V'
	kLogin     = 'L'
	kLoginBy   = 'l'
	kOp        = 'O'
	kOpBy      = 'b'
	kTraffic   = 'T'
	kTrafficBy = 'f'
	kUpload    = 'U'
	kCount     = '#'
)

const hourLayout = "2006-01-02T15"

// ---- 键的拼法 ----

func strKey(kind byte, s string) []byte { return append([]byte{kind}, s...) }

func idKey(kind byte, id uint64) []byte { return model.PutId([]byte{kind}, id) }

func pairKey(kind byte, a, b uint64) []byte { return model.PutId(idKey(kind, a), b) }

// span 是键的一段 [Lo, Hi)。
type span struct{ Lo, Hi []byte }

func rangeOf(kind byte) span { return span{[]byte{kind}, []byte{kind + 1}} }

func bucketKey(name string) []byte     { return append(strKey(kBucket, name), 0) }
func bNameKey(id uint64) []byte        { return idKey(kBName, id) }
func adminKey(id int64) []byte         { return idKey(kAdmin, uint64(id)) }
func adminNameKey(name string) []byte  { return strKey(kAName, name) }
func groupKey(id int64) []byte         { return idKey(kGroup, uint64(id)) }
func groupNameKey(name string) []byte  { return strKey(kGName, name) }
func memberKey(gid, uid int64) []byte  { return pairKey(kMember, uint64(gid), uint64(uid)) }
func inGroupKey(uid, gid int64) []byte { return pairKey(kInGroup, uint64(uid), uint64(gid)) }
func keyKey(ak string) []byte          { return strKey(kKey, ak) }
func sessionKey(id string) []byte      { return strKey(kSession, id) }
func settingKey(name string) []byte    { return strKey(kSetting, name) }
func nodeKey(id string) []byte         { return strKey(kNode, id) }
func shardKey(id uint64) []byte        { return idKey(kShard, id) }
func volumeKey(id string) []byte       { return strKey(kVolume, id) }
func counterKey(name string) []byte    { return strKey(kCount, name) }
func uploadKey(id string) []byte       { return strKey(kUpload, id) }

// sessByKey：「某个人的会话」的索引键。
func sessByKey(admin int64, sid string) []byte { return append(idKey(kSessBy, uint64(admin)), sid...) }

func rangeOfMember(kind byte, admin int64) span {
	return span{idKey(kind, uint64(admin)), idKey(kind, uint64(admin)+1)}
}

func rangeOfGroup(gid int64) span {
	return span{idKey(kMember, uint64(gid)), idKey(kMember, uint64(gid)+1)}
}

// ---- 日志的键 ----

// 倒序键共 16 字节：大端的（MaxInt64 - 纳秒时间）接大端的（MaxInt64 - 编号）。
// 时间越晚越靠前，同一时间里编号越大越靠前——升序扫出来就是「时间倒序、编号倒序」。
func descKey(t time.Time, id int64) []byte {
	k := model.PutId(nil, uint64(math.MaxInt64-t.UnixNano()))
	return model.PutId(k, uint64(math.MaxInt64-id))
}

func logKey(kind byte, t time.Time, id int64) []byte {
	return append([]byte{kind}, descKey(t, id)...)
}

// logKeyFrom 给出某一类日志里「时间不早于 t」的那一段的起点。
func logKeyFrom(kind byte, t time.Time) []byte {
	k := model.PutId([]byte{kind}, uint64(math.MaxInt64-t.UnixNano()))
	return model.PutId(k, math.MaxInt64)
}

// logTime / logSeq 从一条日志记录的键（1 + 16 字节）里还原出时间和编号。
func logTime(k []byte) time.Time {
	return time.Unix(0, int64(math.MaxInt64-binary.BigEndian.Uint64(k[1:9])))
}

func logSeq(k []byte) int64 { return int64(math.MaxInt64 - binary.BigEndian.Uint64(k[9:17])) }

// logByKey 是「某个人的」索引键：种类 + 账号编号 + 记录键里那 16 字节。
func logByKey(kind byte, admin int64, t time.Time, id int64) []byte {
	return append(idKey(kind, uint64(admin)), descKey(t, id)...)
}

// ---- 取一条 ----

func getJSON[T any](r *shard.Reader, key []byte) (v T, ok bool, err error) {
	raw, ok, err := r.Get(key)
	if err != nil || !ok {
		return v, ok, err
	}
	err = json.Unmarshal(raw, &v)
	return v, err == nil, err
}

// each 按顺序走访一段记录，全部解出来放进 out。
func each[T any](r *shard.Reader, s span) (out []T, err error) {
	err = r.Scan(s.Lo, s.Hi, func(_ []byte, val func() []byte) (bool, error) {
		var v T
		if err := json.Unmarshal(val(), &v); err != nil {
			return false, model.Fatal(err)
		}
		out = append(out, v)
		return true, nil
	})
	return out, err
}

// SessionRec 是会话记录：会话本身加上刷新令牌的哈希（Session 类型不序列化它）。
type SessionRec struct {
	model.Session
	Hash string `json:"th"`
}

// ---- 账号 ----

// GetAdmin 按编号取账号。
func GetAdmin(r *shard.Reader, id int64) (model.AdminRec, bool, error) {
	return getJSON[model.AdminRec](r, adminKey(id))
}

// GetAdminByName 按登录名取账号。
func GetAdminByName(r *shard.Reader, name string) (model.AdminRec, bool, error) {
	id, ok, err := getJSON[int64](r, adminNameKey(name))
	if err != nil || !ok {
		return model.AdminRec{}, false, err
	}
	return GetAdmin(r, id)
}

// ListAdmins 列出全部账号，按编号升序。
func ListAdmins(r *shard.Reader) ([]model.AdminRec, error) {
	return each[model.AdminRec](r, rangeOf(kAdmin))
}

// CountAdmins 数有多少个账号。
func CountAdmins(r *shard.Reader) (int64, error) {
	var n int64
	s := rangeOf(kAdmin)
	err := r.Scan(s.Lo, s.Hi, func(_ []byte, _ func() []byte) (bool, error) { n++; return true, nil })
	return n, err
}

// GetSession 取一次会话。
func GetSession(r *shard.Reader, sid string) (SessionRec, bool, error) {
	return getJSON[SessionRec](r, sessionKey(sid))
}

// ---- 密钥 ----

// GetKey 取一把密钥。
func GetKey(r *shard.Reader, ak string) (model.AccessKey, bool, error) {
	return getJSON[model.AccessKey](r, keyKey(ak))
}

// ListKeys 列出全部密钥：建得晚的在前。
func ListKeys(r *shard.Reader) ([]model.AccessKey, error) {
	out, err := each[model.AccessKey](r, rangeOf(kKey))
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].AccessKey < out[j].AccessKey
	})
	return out, err
}

// ---- 用户组 ----

func membersOf(r *shard.Reader, gid int64) ([]int64, error) {
	s := rangeOfGroup(gid)
	var ids []int64
	err := r.Scan(s.Lo, s.Hi, func(k []byte, _ func() []byte) (bool, error) {
		ids = append(ids, int64(binary.BigEndian.Uint64(k[9:])))
		return true, nil
	})
	return ids, err
}

// GetGroup 取一个用户组（带成员清单，按编号升序）。
func GetGroup(r *shard.Reader, id int64) (model.UserGroup, bool, error) {
	g, ok, err := getJSON[model.UserGroup](r, groupKey(id))
	if err != nil || !ok {
		return g, false, err
	}
	if g.MemberIDs, err = membersOf(r, id); err != nil {
		return g, false, err
	}
	return g, true, nil
}

// ListGroups 列出全部用户组，按编号升序（各带成员清单）。
func ListGroups(r *shard.Reader) ([]model.UserGroup, error) {
	out, err := each[model.UserGroup](r, rangeOf(kGroup))
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].MemberIDs, err = membersOf(r, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListUserGroups 列出一个人所在的全部用户组，按编号升序。
func ListUserGroups(r *shard.Reader, uid int64) ([]model.UserGroup, error) {
	s := rangeOfMember(kInGroup, uid)
	var out []model.UserGroup
	err := r.Scan(s.Lo, s.Hi, func(k []byte, _ func() []byte) (bool, error) {
		g, ok, err := GetGroup(r, int64(binary.BigEndian.Uint64(k[9:])))
		if err != nil {
			return false, err
		}
		if ok {
			out = append(out, g)
		}
		return true, nil
	})
	return out, err
}

// ---- 设置 ----

// GetSetting 取一项设置；没有就返回 model.ErrSettingNotFound。
func GetSetting(r *shard.Reader, name string) (string, error) {
	v, ok, err := r.Get(settingKey(name))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", model.ErrSettingNotFound
	}
	return string(v), nil
}

// ---- 桶目录 ----

// GetBucket 按名字取桶。
func GetBucket(r *shard.Reader, name string) (model.Bucket, bool, error) {
	return getJSON[model.Bucket](r, bucketKey(name))
}

// FindBucket 按编号取桶。
func FindBucket(r *shard.Reader, id uint64) (model.Bucket, bool, error) {
	name, ok, err := getJSON[string](r, bNameKey(id))
	if err != nil || !ok {
		return model.Bucket{}, false, err
	}
	return GetBucket(r, name)
}

// ListBuckets 按名字升序列出全部桶。
func ListBuckets(r *shard.Reader) ([]model.Bucket, error) {
	return each[model.Bucket](r, rangeOf(kBucket))
}

// ---- 节点、分区、卷 ----

// GetNode 取一个节点。
func GetNode(r *shard.Reader, id string) (model.Node, bool, error) {
	return getJSON[model.Node](r, nodeKey(id))
}

// ListNodes 列出全部节点，按编号升序。
func ListNodes(r *shard.Reader) ([]model.Node, error) { return each[model.Node](r, rangeOf(kNode)) }

// GetShard 取一个分区的记录。
func GetShard(r *shard.Reader, id uint64) (model.Shard, bool, error) {
	return getJSON[model.Shard](r, shardKey(id))
}

// ListShards 列出全部分区，按编号升序。
func ListShards(r *shard.Reader) ([]model.Shard, error) { return each[model.Shard](r, rangeOf(kShard)) }

// GetVolume 取一个卷的记录。
func GetVolume(r *shard.Reader, id string) (model.Volume, bool, error) {
	return getJSON[model.Volume](r, volumeKey(id))
}

// ListVolumes 列出全部卷，按编号升序。
func ListVolumes(r *shard.Reader) ([]model.Volume, error) {
	return each[model.Volume](r, rangeOf(kVolume))
}

// UploadIndex 是「上传号 → 桶 + 对象名」。上传记录本身在对象分区里，按「桶 + 对象名 + 上传号」存。
type UploadIndex struct {
	B   uint64 `json:"b"`
	Key string `json:"k"`
}

// GetUploadIndex 按上传号找到它在哪个桶的哪个对象名下。
func GetUploadIndex(r *shard.Reader, id string) (UploadIndex, bool, error) {
	return getJSON[UploadIndex](r, uploadKey(id))
}

// ---- 日志 ----

func normPage(page, size int) (int, int) {
	if size <= 0 {
		size = 20
	}
	if page <= 0 {
		page = 1
	}
	return page, size
}

func finishPage[T any](p model.Page[T], size int) model.Page[T] {
	if p.Rows == nil {
		p.Rows = []T{}
	}
	p.Pages = (p.Total + int64(size) - 1) / int64(size)
	return p
}

// pageOf 翻一页：从 s.Lo 到 s.Hi 顺序数 Total 条，跳过前 (page-1)*size 条，取 size 条。
func pageOf[T any](r *shard.Reader, s span, page, size int) (model.Page[T], error) {
	var p model.Page[T]
	page, size = normPage(page, size)
	skip := (page - 1) * size
	err := r.Scan(s.Lo, s.Hi, func(_ []byte, val func() []byte) (bool, error) {
		if p.Total >= int64(skip) && len(p.Rows) < size {
			var row T
			if err := json.Unmarshal(val(), &row); err != nil {
				return false, model.Fatal(err)
			}
			p.Rows = append(p.Rows, row)
		}
		p.Total++
		return true, nil
	})
	return finishPage(p, size), err
}

// pageBy 翻一页「某个人」的日志：索引键里带着记录的键，记录本身再取一次。
func pageBy[T any](r *shard.Reader, s span, page, size int, kind byte) (model.Page[T], error) {
	var p model.Page[T]
	page, size = normPage(page, size)
	skip := (page - 1) * size
	err := r.Scan(s.Lo, s.Hi, func(k []byte, _ func() []byte) (bool, error) {
		if p.Total >= int64(skip) && len(p.Rows) < size {
			raw, ok, err := r.Get(logKey(kind, logTime(k), logSeq(k)))
			if err != nil {
				return false, err
			}
			if ok {
				var row T
				if err := json.Unmarshal(raw, &row); err != nil {
					return false, model.Fatal(err)
				}
				p.Rows = append(p.Rows, row)
			}
		}
		p.Total++
		return true, nil
	})
	return finishPage(p, size), err
}

// ListLoginLogs 翻登录记录：时间倒序。adminID 为 0 查全部人。
func ListLoginLogs(r *shard.Reader, adminID int64, page, size int) (model.Page[model.LoginLog], error) {
	if adminID == 0 {
		return pageOf[model.LoginLog](r, rangeOf(kLogin), page, size)
	}
	return pageBy[model.LoginLog](r, rangeOfMember(kLoginBy, adminID), page, size, kLogin)
}

// ListOpLogs 翻操作记录：时间倒序。adminID 为 0 查全部人。
func ListOpLogs(r *shard.Reader, adminID int64, page, size int) (model.Page[model.OpLog], error) {
	if adminID == 0 {
		return pageOf[model.OpLog](r, rangeOf(kOp), page, size)
	}
	return pageBy[model.OpLog](r, rangeOfMember(kOpBy, adminID), page, size, kOp)
}

// QueryTraffic 取 since 之后的流量，按小时升序。
func QueryTraffic(r *shard.Reader, since time.Time) ([]model.TrafficBucket, error) {
	s := rangeOf(kTraffic)
	if !since.IsZero() {
		s.Lo = strKey(kTraffic, since.UTC().Format(hourLayout))
	}
	return each[model.TrafficBucket](r, s)
}

// trafficByKey 是一条流量明细的键：种类、小时、桶名、操作名，中间各隔一个 0（桶名里不会有 0）。
func trafficByKey(hour, bucket, op string) []byte {
	k := strKey(kTrafficBy, hour)
	for _, s := range []string{bucket, op} {
		k = append(append(k, 0), s...)
	}
	return k
}

// QueryTrafficDetail 取 since 之后每个「小时 · 桶 · 操作」的流量，按小时升序。
func QueryTrafficDetail(r *shard.Reader, since time.Time) ([]model.TrafficDetail, error) {
	s := rangeOf(kTrafficBy)
	if !since.IsZero() {
		s.Lo = strKey(kTrafficBy, since.UTC().Format(hourLayout))
	}
	return each[model.TrafficDetail](r, s)
}

// eachLog 按时间倒序走访某一类日志里时间落在 [from, until) 的记录。
// adminID 为 0 走访所有人的；否则只看这个人的——那要顺着「某个人的」索引走，
// 索引里只有键、没有值，记录本身拿键里那 16 字节回到主键去取。
func eachLog[T any](r *shard.Reader, kind, by byte, adminID int64, from, until time.Time, fn func(T)) error {
	prefix := []byte{kind}
	if adminID != 0 {
		prefix = idKey(by, uint64(adminID))
	}
	// 倒序键里时间越晚越靠前：这一段从「until 前一纳秒」的键起，到「from 前一纳秒」的键止（不含）
	s := span{logKeyAt(prefix, until.Add(-time.Nanosecond)), logKeyAt(prefix, from.Add(-time.Nanosecond))}
	return r.Scan(s.Lo, s.Hi, func(k []byte, val func() []byte) (bool, error) {
		var (
			v   T
			err error
		)
		if adminID == 0 {
			err = json.Unmarshal(val(), &v)
		} else {
			raw, ok, e := r.Get(append([]byte{kind}, k[len(prefix):]...))
			if e != nil {
				err = e
			} else if ok {
				err = json.Unmarshal(raw, &v)
			} else {
				return true, nil // 记录已经被清掉了
			}
		}
		if err != nil {
			return false, model.Fatal(err)
		}
		fn(v)
		return true, nil
	})
}

// logKeyAt 是 prefix 这一段里「时间正好是 t、编号最小」的键。1970 年以前的时间按最早算。
func logKeyAt(prefix []byte, t time.Time) []byte {
	n := t.UnixNano()
	if n <= 0 {
		n = 1
	}
	k := model.PutId(append([]byte(nil), prefix...), uint64(math.MaxInt64-n))
	return model.PutId(k, 0)
}

// CountLogins 数 from（含）到 until（不含）之间的登录记录，按 offset 指定的时区（相对 UTC 的秒数）分天。
// 没有登录的日子不列。adminID 为 0 数所有人的，否则只数这个人的。
func CountLogins(r *shard.Reader, adminID int64, from, until time.Time, offset int) ([]model.LoginCount, error) {
	loc := time.FixedZone("", offset)
	days := map[string]*model.LoginCount{}
	err := eachLog(r, kLogin, kLoginBy, adminID, from, until, func(l model.LoginLog) {
		day := l.CreatedAt.In(loc).Format("2006-01-02")
		c := days[day]
		if c == nil {
			c = &model.LoginCount{Day: day}
			days[day] = c
		}
		c.Total++
		if l.Status != 1 {
			c.Failed++
		}
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.LoginCount, 0, len(days))
	for _, c := range days {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Day < out[j].Day })
	return out, nil
}

// CountActions 数 from（含）到 until（不含）之间管理口的每种操作各出现了多少次，按次数从多到少。
// adminID 为 0 数所有人的，否则只数这个人的。
func CountActions(r *shard.Reader, adminID int64, from, until time.Time) ([]model.ActionCount, error) {
	counts := map[string]int64{}
	err := eachLog(r, kOp, kOpBy, adminID, from, until, func(l model.OpLog) { counts[l.Action]++ })
	if err != nil {
		return nil, err
	}
	out := make([]model.ActionCount, 0, len(counts))
	for action, n := range counts {
		out = append(out, model.ActionCount{Action: action, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Action < out[j].Action
	})
	return out, nil
}
