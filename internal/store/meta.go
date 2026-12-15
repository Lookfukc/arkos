package store

import (
	"context"
	"time"
)

// Bucket 是一个存储桶。QuotaBytes 为 0 表示不限制容量。
type Bucket struct {
	Name       string    `json:"name"`
	PublicRead bool      `json:"publicRead"`
	QuotaBytes int64     `json:"quotaBytes"`
	CreatedAt  time.Time `json:"createTime"`
}

// Object 是一个对象的元数据。内容不在结构体里：ID 是内容编号，按数据块存在各节点的 chunks/ 下。
type Object struct {
	ID           string    `json:"id,omitempty"`
	Bucket       string    `json:"bucket"`
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	ETag         string    `json:"etag"`
	ContentType  string    `json:"contentType"`
	LastModified time.Time `json:"lastModified"`
	// Meta 是写入时保存下来、读取时原样回传的响应头：cache-control、content-disposition、x-amz-meta-* 等。
	Meta map[string]string `json:"meta,omitempty"`
}

// Upload 是一次进行中的分片上传。
type Upload struct {
	ID          string            `json:"id"`
	Bucket      string            `json:"bucket"`
	Key         string            `json:"key"`
	ContentType string            `json:"contentType"`
	Meta        map[string]string `json:"meta,omitempty"`
	Initiated   time.Time         `json:"initiated"`
}

// Part 是已上传的一个分片。
type Part struct {
	UploadID     string    `json:"uploadId"`
	PartNumber   int       `json:"partNumber"`
	Size         int64     `json:"size"`
	ETag         string    `json:"etag"`
	LastModified time.Time `json:"lastModified"`
	// ContentID 是这个分片对应的内容编号；分片的数据块清单挂在它下面。
	ContentID string `json:"contentId,omitempty"`
}

// ChunkSpec 是刚写好的一块数据：编号（内容 SHA-256 的十六进制）和在内容里的位置。
type ChunkSpec struct {
	ID     string `json:"id"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
}

// NewContent 是一份刚写完的内容：由哪些块按顺序组成、这些块已经写到了哪些节点上。
// 写对象时交给 PutObject / PutPart，元数据提交后才算数；提交失败，引擎负责把刚写的块删掉。
type NewContent struct {
	Chunks []ChunkSpec `json:"chunks,omitempty"`
	Nodes  []string    `json:"nodes,omitempty"` // 这些块写到了哪些节点（每一块都写到了这里列出的每个节点）
	// Reuse 表示这份内容已经在库里（同一份数据别人传过），这次只是再引用一次，没有再写块。
	// 状态机应用时发现内容其实不在了，会回 ErrContentMismatch，让调用方真写一遍再提交。
	Reuse bool `json:"reuse,omitempty"`
}

// FreedChunk 是一份内容彻底删掉后不再需要的块：编号 + 刚才存放在哪些节点上。
// 每个节点应用同一条日志时都会拿到同一份清单，各自删掉自己磁盘上的那一份。
type FreedChunk struct {
	ID    string   `json:"id"`
	Nodes []string `json:"nodes,omitempty"`
}

// ContentRef 是读一个内容需要的信息：每一块的位置、长度和它现在存放的节点（本机排第一）。
type ContentRef struct {
	ID     string
	Offset int64
	Size   int64
	Nodes  []string
}

// Placement 是一块数据的副本清单。
type Placement struct {
	Chunk string
	Nodes []string
}

// 节点状态。
const (
	NodeOnline   = "online"
	NodeOffline  = "offline"
	NodeRemoving = "removing"
)

// Node 是集群名册里的一个节点。名册本身也是元数据，每个节点都有完整的一份。
type Node struct {
	ID         string    `json:"id"`
	Addr       string    `json:"addr"` // 内部地址 host:port
	Hostname   string    `json:"hostname"`
	Version    string    `json:"version"`
	StartedAt  time.Time `json:"startTime"`
	LastSeen   time.Time `json:"lastSeen"`
	Status     string    `json:"status"` // online | offline | removing
	Voter      bool      `json:"voter"`  // 有元数据的投票权
	DiskTotal  int64     `json:"diskTotal"`
	DiskFree   int64     `json:"diskFree"`
	ChunkBytes int64     `json:"chunkBytes"`
}

// Usage 是一个桶的用量。
type Usage struct {
	Objects int64 `json:"objects"`
	Size    int64 `json:"size"`
}

const (
	RoleSuperAdmin = "super_admin"
	RoleUser       = "user"
)

// Admin 是管理口（控制台）的登录账号（支持超级管理员 super_admin 与普通用户 user）。
type Admin struct {
	ID           int64   `json:"id"`
	UserName     string  `json:"userName"`
	PasswordHash string  `json:"-"`
	Role         string  `json:"role"`   // super_admin | user
	Grants       []Grant `json:"grants"` // 普通用户的直接授权；超级管理员忽略此字段
	// EffectiveGrants 只在登录、刷新、个人资料的响应里带出：直接授权加上所属用户组的授权。
	// 前端靠它决定给密钥选哪些桶、文件页要不要显示写操作；不落库。
	EffectiveGrants []Grant `json:"effectiveGrants,omitempty"`
	// Restrictions 是最终生效的控制台限制（所属各用户组关掉的操作取并集），和 EffectiveGrants 一样
	// 只在登录、刷新、个人资料的响应里带出，不落库。
	Restrictions  []string   `json:"restrictions,omitempty"`
	Status        int        `json:"status"` // 1 启用，0 停用
	MustChangePwd bool       `json:"mustChangePwd"`
	TokenVersion  int        `json:"-"`
	CreatedAt     time.Time  `json:"createTime"`
	LastLoginAt   *time.Time `json:"lastLoginTime"`
}

// IsSuperAdmin 判断该账号是否为超级管理员（兼容历史空值按超级管理员处理）。
func (a Admin) IsSuperAdmin() bool {
	return a.Role == "" || a.Role == RoleSuperAdmin
}

// UserGroup 是用户组：组内成员继承该组的所有授权规则。
type UserGroup struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Grants      []Grant `json:"grants"`
	MemberIDs   []int64 `json:"memberIds"`
	// Restrictions 是这个组关掉的控制台操作（upload、mkdir、delete、share、upload_link、copy）：
	// 组内成员在控制台里看不到对应的按钮，管理接口也一并拒绝。
	// 它只管控制台，不影响成员名下的密钥走 S3 接口。
	Restrictions []string  `json:"restrictions"`
	CreatedAt    time.Time `json:"createTime"`
}

// Session 是管理口的一次登录。refresh token 的哈希存在这里，登出即删。
type Session struct {
	ID        string    `json:"id"`
	AdminID   int64     `json:"adminId"`
	TokenHash string    `json:"-"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"userAgent"`
	CreatedAt time.Time `json:"createTime"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Grant 是一条授权：某个桶（"*" 表示全部桶）的某个前缀下，给什么权限。
type Grant struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
	Perm   string `json:"perm"` // readonly | readwrite | admin
}

// AccessKey 是程序访问 S3 接口用的一对密钥及其授权。
type AccessKey struct {
	AccessKey  string     `json:"accessKey"`
	SecretKey  string     `json:"secretKey,omitempty"` // 只在创建时回显一次
	Name       string     `json:"name"`
	Grants     []Grant    `json:"grants"`
	Enabled    bool       `json:"enabled"`
	ExpiresAt  *time.Time `json:"expiresAt"`
	OwnerID    int64      `json:"ownerId"`
	CreatedBy  string     `json:"createdBy"`
	CreatedAt  time.Time  `json:"createTime"`
	LastUsedAt *time.Time `json:"lastUsedTime"`
}

// LoginLog 是一条管理口登录记录。
type LoginLog struct {
	ID        int64     `json:"id"`
	AdminID   int64     `json:"adminId"`
	UserName  string    `json:"userName"`
	IP        string    `json:"ip"`
	Browser   string    `json:"browser"`
	Platform  string    `json:"platform"`
	Status    int       `json:"status"` // 1 成功，0 失败
	ErrorMsg  string    `json:"errorMsg"`
	CreatedAt time.Time `json:"createTime"`
}

// OpLog 是一条管理操作记录。
type OpLog struct {
	ID        int64     `json:"id"`
	AdminID   int64     `json:"adminId"`
	UserName  string    `json:"userName"`
	Action    string    `json:"action"`
	Target    string    `json:"target"`
	Detail    string    `json:"detail"`
	IP        string    `json:"ip"`
	CreatedAt time.Time `json:"createTime"`
}

// Page 是一页查询结果。
type Page[T any] struct {
	Total int64
	Pages int64
	Rows  []T
}

// Meta 是全部元数据的读写口。上层（引擎、S3 接口、管理接口）只认这个接口，不碰 SQL。
//
// 有两个实现：sqliteMeta 是状态机（SQL 都在 sqlite_*.go 里，读走只读连接、写走 write()）；
// clusterMeta 把它包成集群版——写提交成一条 Raft 日志，读之前先对齐。约定见 docs/design-cluster.md 第 10 节。
//
// 改这个接口时注意：方法要么只读、要么只写（写方法里可以读，但必须在同一个事务里）；
// 参数和返回值都要能转成 JSON；改完跑 `go generate ./internal/store/` 重新生成转发代码。

//go:generate go run ./genmeta -in meta.go -out cluster_gen.go

type Meta interface {
	// 桶
	InsertBucket(ctx context.Context, b Bucket) error
	DeleteBucket(ctx context.Context, name string) error
	GetBucket(ctx context.Context, name string) (Bucket, error)
	ListBuckets(ctx context.Context) ([]Bucket, error)
	SetBucketPublic(ctx context.Context, name string, public bool) error
	SetBucketQuota(ctx context.Context, name string, quotaBytes int64) error
	CountObjects(ctx context.Context, bucket, prefix string) (int64, error)

	// 对象
	// PutObject 登记对象（同一个键就是覆盖）。c 是这份内容的块清单和它们已经写到的节点；
	// 被覆盖的旧内容引用数减一，减到 0 的内容删掉，它的块记进 freed。
	PutObject(ctx context.Context, o Object, c NewContent) (freed []FreedChunk, err error)
	GetObject(ctx context.Context, bucket, key string) (Object, error)
	DeleteObject(ctx context.Context, bucket, key string) (freed []FreedChunk, ok bool, err error)

	// DeleteObjects 一次删掉一批对象，返回实际删掉的个数；不存在的跳过。整批一个事务、一条日志，
	// 一千个对象名不必一千次提交。调用方一次给的对象名不要太多（两百个左右），日志的大小和事务的时长都要有上限。
	DeleteObjects(ctx context.Context, bucket string, keys []string) (n int, err error)
	// ListObjects 按对象名升序列出 (lo, hi) 或 [lo, hi) 内的对象，最多 limit 条。
	ListObjects(ctx context.Context, bucket, lo string, loIncl bool, hi string, limit int) ([]Object, error)
	// ContentRef 给出读一个内容要用的块清单，self 是本机节点名（它的副本排在最前）。
	ContentRef(ctx context.Context, content, self string) ([]ContentRef, error)
	// ContentExists 判断一份内容是否已经登记在库（同一份数据别人传过就不用再写一遍块）。
	ContentExists(ctx context.Context, id string) (bool, error)
	BucketUsage(ctx context.Context) (map[string]Usage, error)
	// PrefixUsage 统计一个桶里落在任意一条前缀下的对象数和总大小；前缀之间有重叠时同一个对象只算一次。
	PrefixUsage(ctx context.Context, bucket string, prefixes []string) (Usage, error)

	// 分片上传
	InsertUpload(ctx context.Context, u Upload) error
	GetUpload(ctx context.Context, id string) (Upload, error)
	ListUploads(ctx context.Context, bucket, prefix string) ([]Upload, error)
	PutPart(ctx context.Context, p Part, c NewContent) (freed []FreedChunk, err error)
	ListParts(ctx context.Context, uploadID string) ([]Part, error)
	// CommitUpload 把各分片的块清单拼成对象的内容、登记对象、清掉这次上传及其分片记录，全部在一个事务里。
	CommitUpload(ctx context.Context, uploadID string, o Object) (freed []FreedChunk, err error)
	AbortUpload(ctx context.Context, uploadID string) (freed []FreedChunk, err error)

	// 管理员与会话
	CountAdmins(ctx context.Context) (int64, error)
	// BootstrapAdmin 建首个管理员；库里已经有管理员时什么都不建。
	// initial 是随机生成的密码原文（密码来自配置时为空），非空时和建管理员写在同一笔里存进设置表（BootstrapPasswordKey）。
	// 返回现在存着的初始密码原文（没有则为空），以及这次调用有没有真的建了管理员。
	BootstrapAdmin(ctx context.Context, name, hash, initial string) (password string, created bool, err error)
	InsertAdmin(ctx context.Context, a *Admin) error
	GetAdmin(ctx context.Context, id int64) (Admin, error)
	GetAdminByName(ctx context.Context, name string) (Admin, error)
	ListAdmins(ctx context.Context) ([]Admin, error)
	UpdateAdminRoleGrants(ctx context.Context, id int64, role string, grants []Grant) error
	UpdateAdminStatus(ctx context.Context, id int64, status int) error
	// UpdateAdminPassword 改密码并让该账号已签发的全部 token 失效。
	UpdateAdminPassword(ctx context.Context, id int64, hash string, mustChange bool) error
	SetAdminLastLogin(ctx context.Context, id int64, t time.Time) error
	DeleteAdmin(ctx context.Context, id int64) error
	InsertSession(ctx context.Context, s Session) error
	GetSession(ctx context.Context, id string) (Session, error)
	RotateSession(ctx context.Context, id, tokenHash string, expiresAt time.Time) error
	DeleteSession(ctx context.Context, id string) error
	DeleteAdminSessions(ctx context.Context, adminID int64, except string) error
	DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error)

	// S3 访问密钥
	InsertKey(ctx context.Context, k *AccessKey) error
	GetKey(ctx context.Context, accessKey string) (AccessKey, error)
	ListKeys(ctx context.Context) ([]AccessKey, error)
	UpdateKey(ctx context.Context, k *AccessKey) error
	DeleteKey(ctx context.Context, accessKey string) error
	DisableKeysByOwner(ctx context.Context, ownerID int64) (int64, error)
	TouchKey(ctx context.Context, accessKey string, t time.Time) error

	// 用户组
	InsertGroup(ctx context.Context, g *UserGroup) error
	GetGroup(ctx context.Context, id int64) (UserGroup, error)
	ListGroups(ctx context.Context) ([]UserGroup, error)
	// UpdateGroup 改名称、说明和授权；g.MemberIDs 不为 nil 时连成员一起整体替换；
	// g.Restrictions 不为 nil 时连界面限制一起整体替换，为 nil 表示不改。
	UpdateGroup(ctx context.Context, g *UserGroup) error
	DeleteGroup(ctx context.Context, id int64) error
	ListUserGroups(ctx context.Context, userID int64) ([]UserGroup, error)

	// 日志与设置
	InsertLoginLog(ctx context.Context, l LoginLog) error
	// ListLoginLogs 按时间倒序分页；adminID 为 0 时查全部。
	ListLoginLogs(ctx context.Context, adminID int64, page, pageSize int) (Page[LoginLog], error)
	InsertOpLog(ctx context.Context, l OpLog) error
	ListOpLogs(ctx context.Context, page, pageSize int) (Page[OpLog], error)
	ListOpLogsByAdmin(ctx context.Context, adminID int64, page, pageSize int) (Page[OpLog], error)
	PruneLogs(ctx context.Context, before time.Time) (int64, error)
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
	// DeleteSetting 删掉一个设置；本来就没有也算成功。
	DeleteSetting(ctx context.Context, key string) error

	// 流量统计（按小时桶聚合）
	RecordTraffic(ctx context.Context, at time.Time, ingressBytes, egressBytes, requests int64) error
	QueryTraffic(ctx context.Context, since time.Time) ([]TrafficBucket, error)

	// 节点名册与心跳
	UpsertNode(ctx context.Context, n Node) error
	GetNode(ctx context.Context, id string) (Node, error)
	ListNodes(ctx context.Context) ([]Node, error)
	Heartbeat(ctx context.Context, id string, diskTotal, diskFree, chunkBytes int64) error
	SetNodeStatus(ctx context.Context, id, status string) error
	SetNodeVoter(ctx context.Context, id string, voter bool) error
	DeleteNode(ctx context.Context, id string) error

	// 数据块的副本清单
	PlaceChunk(ctx context.Context, id, node string) error
	UnplaceChunk(ctx context.Context, id, node string) error
	UnplaceChunks(ctx context.Context, ids []string, node string) error
	// UnderReplicated 按编号升序列出在线副本数少于 want 的块（离线节点上的不算）、编号大于 after 的前 limit 条。
	UnderReplicated(ctx context.Context, want int, after string, limit int) ([]Placement, error)
	// OverReplicated 列出在线副本数多于 want 的块，顺序和范围同上。
	OverReplicated(ctx context.Context, want int, after string, limit int) ([]Placement, error)
	// ChunkSize 返回一块的长度（它所属的任何内容都记着同一个长度）；没人引用的块查不到。
	ChunkSize(ctx context.Context, id string) (int64, error)
	// ChunkNodes 按名册返回一块登记在哪些节点上；self 排第一，本机有就先读本机。
	ChunkNodes(ctx context.Context, id, self string) ([]string, error)
	// UnplaceNode 摘掉一个节点上全部块的登记（节点被移出集群时用），返回摘掉的条数。
	UnplaceNode(ctx context.Context, node string) (int64, error)
	// ChunksOnNode 按编号升序列出存放在 node 上、编号大于 after 的块，最多 limit 条。
	ChunksOnNode(ctx context.Context, node, after string, limit int) ([]string, error)
	// PlacedOn 判断名册里是否登记着「块 id 存放在 node 上」。
	PlacedOn(ctx context.Context, id, node string) (bool, error)
	// ClusterHealth 统计集群里的数据块健康状况：总块数、在线副本数少于 want 的块数、没有任何在线副本的块数。
	ClusterHealth(ctx context.Context, want int) (ClusterHealth, error)

	Close() error
}

// ClusterHealth 是集群数据块的健康汇总。
type ClusterHealth struct {
	TotalChunks     int64 `json:"totalChunks"`
	UnderReplicated int64 `json:"underReplicated"`
	Unavailable     int64 `json:"unavailable"`
}

// TrafficBucket 表示单个小时桶的 S3 流量与请求聚合统计。
type TrafficBucket struct {
	Hour         string `json:"hour"` // UTC 小时键，格式 2006-01-02T15
	IngressBytes int64  `json:"ingressBytes"`
	EgressBytes  int64  `json:"egressBytes"`
	Requests     int64  `json:"requests"`
}
