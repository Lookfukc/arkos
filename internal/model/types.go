package model

import "time"

// Bucket 是一个存储桶。QuotaBytes 为 0 表示不限制容量。ID 是桶的编号，对象分区按它排序。
type Bucket struct {
	ID         uint64    `json:"id,string"`
	Name       string    `json:"name"`
	PublicRead bool      `json:"publicRead"`
	QuotaBytes int64     `json:"quotaBytes"`
	CreatedAt  time.Time `json:"createTime"`
	// Deleting 表示桶正在删除：对外已经不存在，后台在清它的对象。
	Deleting bool `json:"deleting,omitempty"`
}

// Object 是一个对象的元数据。内容不在结构体里：内联的对象内容在记录里，其余的按 Run 列出在卷里的位置。
type Object struct {
	ID           string    `json:"id,omitempty"` // 版本号，每次写入换一个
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
	// Touched 是最近一次收发（建上传、传分片）的时间：过了 AbandonAfter 还没有新动作的上传会被放弃。
	Touched time.Time `json:"touched"`
}

// Part 是已上传的一个分片。
type Part struct {
	UploadID     string    `json:"uploadId"`
	PartNumber   int       `json:"partNumber"`
	Size         int64     `json:"size"`
	ETag         string    `json:"etag"`
	LastModified time.Time `json:"lastModified"`
}

// Run 是一段数据在某个卷里的位置。一个对象由若干段按顺序拼起来。
type Run struct {
	Vol string `json:"v"` // 卷编号
	Off int64  `json:"o"` // 卷内偏移（数据本身，不含记录头）
	Len int64  `json:"l"` // 数据长度
	Crc uint32 `json:"c"` // 这段数据的校验值（CRC-32C），读的时候核对
}

// NodeStatus 是节点在名册里的状态。
const (
	NodeOnline   = "online"
	NodeOffline  = "offline"
	NodeRemoving = "removing"
	NodeRemoved  = "removed" // 手上的数据已经全部挪走；名册里留一行，它自己重启后据此拒绝启动
)

// Node 是集群名册里的一个节点。名册本身也是元数据，每个节点都有完整的一份。
type Node struct {
	ID        string    `json:"id"`
	Addr      string    `json:"addr"` // 内部地址 host:port
	Hostname  string    `json:"hostname"`
	Version   string    `json:"version"`
	StartedAt time.Time `json:"startTime"`
	LastSeen  time.Time `json:"lastSeen"`
	Status    string    `json:"status"` // online | offline | removing
	Voter     bool      `json:"voter"`  // 根分区的投票权
	DiskTotal int64     `json:"diskTotal"`
	DiskFree  int64     `json:"diskFree"`
	VolBytes  int64     `json:"volBytes"` // 本机数据目录里卷占的字节数
	Behind    int       `json:"behind"`   // 本机当副本、却比主副本短的卷数（见 store 的 checkTail）
}

// Usage 是一个桶的用量。
type Usage struct {
	Objects int64 `json:"objects"`
	Size    int64 `json:"size"`
}

// ListResult 是一次列举的结果。Prefixes 是按分隔符合并出来的「目录」（以分隔符结尾）。
type ListResult struct {
	Objects   []Object
	Prefixes  []string
	Truncated bool
	NextToken string
}

// 分片上传的限制（与 S3 一致）。
const (
	MaxParts      = 10000
	MinPartSize   = 5 << 20
	MaxObjectSize = 5 << 30 // 单次 PUT 和单个分片的上限；更大的对象走分片上传
)

// 分区的种类与状态。
const (
	ShardRoot   = "root"
	ShardObject = "object"

	ShardOpening = "opening"
	ShardReady   = "ready"
	// ShardSplitting：分区是从另一个分区切出来的，右边登记好了，可左边那半还没真的切开。
	ShardSplitting = "splitting"
)

// Shard 是一个元数据分区：键落在 [Start, End) 里的记录都归它，由 Replicas 里的节点各存一份。
type Shard struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"` // root | object
	Start    []byte   `json:"start"`
	End      []byte   `json:"end"`
	Replicas []string `json:"replicas"` // 存这个分区的节点；前 Voters 个有投票权
	Voters   int      `json:"voters"`
	State    string   `json:"state"`   // opening | ready
	Objects  int64    `json:"objects"` // 最近一次统计的对象数，控制台用
	Bytes    int64    `json:"bytes"`   // 最近一次统计的元数据字节数
	Rev      uint64   `json:"rev"`     // 这一行被改过几次：整行提交的时候带上读到它的那一刻的值，对不上会被拒绝
}

// 卷的状态。
const (
	VolOpen       = "open"       // 还在往里写
	VolSealed     = "sealed"     // 写满了或者出了故障，不再写；等压实
	VolCompacting = "compacting" // 正在把活着的记录搬走
	VolRetiring   = "retiring"   // 可以删了
)

// Volume 是一个数据卷：只追加的文件，在 Replicas 列的节点上各有一份，Primary 负责往里写。
type Volume struct {
	ID       string    `json:"id"`
	Primary  string    `json:"primary"`
	Replicas []string  `json:"replicas"` // 副本所在的节点，含主
	Size     int64     `json:"size"`     // 封口后的长度；没封口时是 0
	Live     int64     `json:"live"`     // 最近一次统计的活数据字节数，控制台用
	State    string    `json:"state"`
	Created  time.Time `json:"createTime"`
	SealedAt time.Time `json:"sealedAt,omitempty"` // 封口的时刻：压实要等一等，让当时还在传的对象先把元数据提交上去
}

// Release 是一条「这些数据段没人要了」的通知：由分区的领头节点发给卷的每个副本，各删各的那一份。
type Release struct {
	Runs []Run
	Wait []string // 还没确认的副本节点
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

// AdminRec 是账号在库里的样子：比对外展示的多出口令哈希和令牌版本。
type AdminRec struct {
	Admin
	PasswordHash string `json:"ph"`
	TokenVersion int    `json:"tv"`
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
	Total int64 `json:"total"`
	Pages int64 `json:"pages"`
	Rows  []T   `json:"rows"`
}

// TrafficBucket 是一个小时的流量合计。
type TrafficBucket struct {
	Hour         string `json:"hour"`
	IngressBytes int64  `json:"ingressBytes"`
	EgressBytes  int64  `json:"egressBytes"`
	Requests     int64  `json:"requests"`
}

// TrafficDetail 是一个小时里「某个存储桶的某种操作」的流量合计。
// Bucket 为空表示这个请求不针对任何桶（列出存储桶等）。
type TrafficDetail struct {
	Hour         string `json:"hour"`
	Bucket       string `json:"bucket"`
	Op           string `json:"op"`
	IngressBytes int64  `json:"ingressBytes"`
	EgressBytes  int64  `json:"egressBytes"`
	Requests     int64  `json:"requests"`
}

// LoginCount 是某一天的登录次数：Total 含失败的，Failed 是其中失败的。
type LoginCount struct {
	Day    string `json:"day"` // 2006-01-02
	Total  int64  `json:"total"`
	Failed int64  `json:"failed"`
}

// ActionCount 是管理口的某个操作在一段时间里出现的次数。
type ActionCount struct {
	Action string `json:"action"`
	Count  int64  `json:"count"`
}
