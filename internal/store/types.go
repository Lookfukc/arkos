package store

import (
	"context"
	"time"

	"arkos/internal/model"
	"arkos/internal/objmeta"
	"arkos/internal/volume"
)

// 对外只认这些名字；定义都在 model 里（控制台和 S3 接口拿到的 JSON 也是 model 里的字段名）。
type (
	Bucket        = model.Bucket
	Object        = model.Object
	Upload        = model.Upload
	Part          = model.Part
	Node          = model.Node
	Usage         = model.Usage
	Admin         = model.Admin
	UserGroup     = model.UserGroup
	Session       = model.Session
	Grant         = model.Grant
	AccessKey     = model.AccessKey
	LoginLog      = model.LoginLog
	OpLog         = model.OpLog
	Page[T any]   = model.Page[T]
	TrafficBucket = model.TrafficBucket
	TrafficDetail = model.TrafficDetail
	LoginCount    = model.LoginCount
	ActionCount   = model.ActionCount
	ListResult    = model.ListResult
	S3Error       = model.S3Error
	QuotaError    = model.QuotaError
	Shard         = model.Shard
	Volume        = model.Volume
)

const (
	RoleSuperAdmin = model.RoleSuperAdmin
	RoleUser       = model.RoleUser
	MaxParts       = model.MaxParts
	MaxKeySize     = model.MaxKeySize
	MinPartSize    = model.MinPartSize
	MaxObjectSize  = model.MaxObjectSize
	MaxInlineSize  = objmeta.InlineMax  // 不超过它的对象直接存进元数据
	MaxBlockSize   = volume.MaxBlock    // 进卷的对象按它切块
	VolumeSize     = 4 << 30            // 一个卷写到这么大就封口
	ShardSize      = 1 << 30            // 一个对象分区的元数据超过这么大就分裂
	AbandonAfter   = 7 * 24 * time.Hour // 分片上传这么久没有新动作就放弃
)

var (
	ErrNotFound        = model.ErrNotFound
	ErrNameTaken       = model.ErrNameTaken
	ErrSettingNotFound = model.ErrSettingNotFound
	ErrMoved           = model.ErrMoved
	ErrNotReady        = model.ErrNotReady
	ErrUnavailable     = model.ErrUnavailable

	ErrInvalidBucketName     = model.ErrInvalidBucketName
	ErrInvalidArgument       = model.ErrInvalidArgument
	ErrNoSuchBucket          = model.ErrNoSuchBucket
	ErrBucketAlreadyOwned    = model.ErrBucketAlreadyOwned
	ErrBucketNotEmpty        = model.ErrBucketNotEmpty
	ErrNoSuchKey             = model.ErrNoSuchKey
	ErrNoSuchUpload          = model.ErrNoSuchUpload
	ErrInvalidPart           = model.ErrInvalidPart
	ErrInvalidPartOrder      = model.ErrInvalidPartOrder
	ErrEntityTooSmall        = model.ErrEntityTooSmall
	ErrBadDigest             = model.ErrBadDigest
	ErrIncompleteBody        = model.ErrIncompleteBody
	ErrContentSHA256Mismatch = model.ErrContentSHA256Mismatch
	ErrQuotaExceeded         = model.ErrQuotaExceeded
)

func ValidateBucketName(name string) error { return model.ValidateBucketName(name) }
func ValidateObjectKey(key string) error   { return model.ValidateObjectKey(key) }

// BootstrapPasswordKey 是「系统自动生成的初始密码还没改」这条设置的键。
const BootstrapPasswordKey = "bootstrap_password"

// Checksum 是一次写入要核对的校验值：任一项非空就核对该项。
type Checksum struct {
	MD5    []byte // Content-MD5 头 base64 解码后的 16 字节
	SHA256 string // x-amz-content-sha256 头的明文十六进制（不是 UNSIGNED-PAYLOAD / STREAMING-*）
}

// ClusterHealth 是集群概况。UnderReplicated / Unavailable 是分区里「副本少于目标数」和「一个在线副本都没有」的个数，
// VolumesUnderReplicated / VolumesUnavailable 是卷里同样的两个数，
// VolumesBehind 是「名单里写着有这份、实际却比主副本短」的卷数（按在线节点自己报上来的数加起来）。
type ClusterHealth struct {
	Total                  int64  `json:"total"`
	Online                 int64  `json:"online"`
	Leader                 string `json:"leader"`
	Replicas               int    `json:"replicas"`
	Shards                 int    `json:"shards"`
	UnderReplicated        int    `json:"underReplicated"`
	Unavailable            int    `json:"unavailable"`
	Volumes                int    `json:"volumes"`
	VolumesUnderReplicated int    `json:"volumesUnderReplicated"`
	VolumesUnavailable     int    `json:"volumesUnavailable"`
	VolumesBehind          int    `json:"volumesBehind"`
}

// ShardView 是分区表里的一条，加上被问到的这台节点当时看到的情况：它认出的主节点（刚换人、还在选的时候是空）、
// 它的状态机应用到了哪一条、它的日志最后一条是哪一条（两者的差是它还差多少条没应用）、它存不存这个分区。
// 别的节点看到的可能不一样。
type ShardView struct {
	model.Shard
	Leader  string `json:"leader"`
	Applied uint64 `json:"applied"`
	Last    uint64 `json:"last"`
	Here    bool   `json:"here"`
}

// VolumeView 是卷表里的一条，加上被问到的这台节点上这一份的情况。
type VolumeView struct {
	model.Volume
	Here   bool  `json:"here"`   // 这台节点上有这个卷的文件
	Length int64 `json:"length"` // 这一份现在有多长
}

// countArgs 是数日志的参数：ID 为 0 数所有人的，否则只数这个人的；时间范围是 [From, Until)。
type countArgs struct {
	ID          int64
	From, Until time.Time
	Offset      int
}

// Meta 是元数据的读写口。上层（S3 接口、管理接口）只认这个接口，不碰 Raft，也不碰卷。
//
// 写在哪台节点上调用都行：命令会被送到对应分区的主节点上；读之前自动对齐，调用方不用关心自己在哪个节点上。
// 方法要么只读、要么只写；参数和返回值都要能转成 JSON。
type Meta interface {
	InsertBucket(ctx context.Context, b Bucket) error
	DeleteBucket(ctx context.Context, name string) error
	GetBucket(ctx context.Context, name string) (Bucket, error)
	ListBuckets(ctx context.Context) ([]Bucket, error)
	SetBucketPublic(ctx context.Context, name string, public bool) error
	SetBucketQuota(ctx context.Context, name string, quotaBytes int64) error
	CountObjects(ctx context.Context, bucket, prefix string) (int64, error)
	PutObject(ctx context.Context, bucket, key string, o Object, runs []model.Run, inline []byte) (freed []model.Run, err error)
	GetObject(ctx context.Context, bucket, key string) (o Object, runs []model.Run, inline []byte, ok bool, err error)
	DeleteObject(ctx context.Context, bucket, key string) (freed []model.Run, ok bool, err error)
	DeleteObjects(ctx context.Context, bucket string, keys []string) (n int, freed []model.Run, err error)
	ListObjects(ctx context.Context, bucket, prefix, delimiter, after, token string, maxKeys int) (*ListResult, error)
	BucketUsage(ctx context.Context) (map[string]Usage, error)
	PrefixUsage(ctx context.Context, bucket string, prefixes []string) (Usage, error)
	NewUpload(ctx context.Context, u Upload) (Upload, error)
	GetUpload(ctx context.Context, id string) (Upload, error)
	ListUploads(ctx context.Context, bucket, prefix string) ([]Upload, error)
	PutPart(ctx context.Context, u Upload, n int, size int64, etag string, runs []model.Run, inline []byte) (Part, []model.Run, error)
	ListParts(ctx context.Context, u Upload) ([]Part, []model.Run, error)
	CompleteUpload(ctx context.Context, u Upload, parts []Part, contentType string, meta map[string]string) (Object, []model.Run, error)
	AbortUpload(ctx context.Context, u Upload) (freed []model.Run, err error)

	CountAdmins(ctx context.Context) (int64, error)
	BootstrapAdmin(ctx context.Context, name, hash, initial string) (password string, created bool, err error)
	InsertAdmin(ctx context.Context, a *Admin) error
	GetAdmin(ctx context.Context, id int64) (Admin, error)
	GetAdminByName(ctx context.Context, name string) (Admin, error)
	ListAdmins(ctx context.Context) ([]Admin, error)
	UpdateAdminRoleGrants(ctx context.Context, id int64, role string, grants []Grant) error
	UpdateAdminStatus(ctx context.Context, id int64, status int) error
	UpdateAdminPassword(ctx context.Context, id int64, hash string, mustChange bool) error
	SetAdminLastLogin(ctx context.Context, id int64, t time.Time) error
	DeleteAdmin(ctx context.Context, id int64) error
	InsertSession(ctx context.Context, s Session) error
	GetSession(ctx context.Context, id string) (Session, error)
	RotateSession(ctx context.Context, id, tokenHash string, expiresAt time.Time) error
	DeleteSession(ctx context.Context, id string) error
	DeleteAdminSessions(ctx context.Context, adminID int64, except string) error
	DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error)
	InsertKey(ctx context.Context, k *AccessKey) error
	GetKey(ctx context.Context, accessKey string) (AccessKey, error)
	ListKeys(ctx context.Context) ([]AccessKey, error)
	UpdateKey(ctx context.Context, k *AccessKey) error
	DeleteKey(ctx context.Context, accessKey string) error
	DisableKeysByOwner(ctx context.Context, ownerID int64) (int64, error)
	InsertGroup(ctx context.Context, g *UserGroup) error
	GetGroup(ctx context.Context, id int64) (UserGroup, error)
	ListGroups(ctx context.Context) ([]UserGroup, error)
	UpdateGroup(ctx context.Context, g *UserGroup) error
	DeleteGroup(ctx context.Context, id int64) error
	ListUserGroups(ctx context.Context, userID int64) ([]UserGroup, error)
	InsertLoginLog(ctx context.Context, l LoginLog) error
	ListLoginLogs(ctx context.Context, adminID int64, page, pageSize int) (Page[LoginLog], error)
	InsertOpLog(ctx context.Context, l OpLog) error
	ListOpLogs(ctx context.Context, page, pageSize int) (Page[OpLog], error)
	ListOpLogsByAdmin(ctx context.Context, adminID int64, page, pageSize int) (Page[OpLog], error)
	PruneLogs(ctx context.Context, before time.Time) (int64, error)
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
	// 没有这个设置才写入，返回库里最后留下的值
	EnsureSetting(ctx context.Context, key, value string) (string, error)
	DeleteSetting(ctx context.Context, key string) error
	TouchKey(ctx context.Context, accessKey string, t time.Time) error
	// RecordTraffic 把一次 S3 请求的字节数记到「这个小时」和「这个小时的这个桶的这种操作」两处。
	// 查流量都只看 since（CountLogs 是 from 含、until 不含）之后的记录；offset 是分天用的时区相对 UTC 的秒数。
	RecordTraffic(ctx context.Context, at time.Time, bucket, op string, ingressBytes, egressBytes int64) error
	QueryTraffic(ctx context.Context, since time.Time) ([]TrafficBucket, error)
	QueryTrafficDetail(ctx context.Context, since time.Time) ([]TrafficDetail, error)
	CountLogins(ctx context.Context, adminID int64, from, until time.Time, offset int) ([]LoginCount, error)
	CountActions(ctx context.Context, adminID int64, from, until time.Time) ([]ActionCount, error)
	UpsertNode(ctx context.Context, n Node) error
	GetNode(ctx context.Context, id string) (Node, error)
	ListNodes(ctx context.Context) ([]Node, error)
	Heartbeat(ctx context.Context, id string, diskTotal, diskFree, volBytes int64) error
	ClusterHealth(ctx context.Context) (ClusterHealth, error)
	ShardTable(ctx context.Context) ([]ShardView, error)
	VolumeTable(ctx context.Context) ([]VolumeView, error)
	Close() error
}
