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

// Object 是一个对象的元数据。内容不在结构体里，按 ID 落在 objects/ 下。
type Object struct {
	ID           string    `json:"-"`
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

// Meta 是全部元数据的读写口。现在只有 SQLite 一个实现（sqlite.go）；
// 将来换 MySQL/PostgreSQL 只需再提供一个实现，上层（引擎、S3 接口、管理接口）不碰 SQL。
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
	PutObject(ctx context.Context, o Object) (prevID string, err error)
	GetObject(ctx context.Context, bucket, key string) (Object, error)
	DeleteObject(ctx context.Context, bucket, key string) (id string, ok bool, err error)
	// ScanObjects 按对象名升序扫出 (lo, hi) 或 [lo, hi) 内的对象，最多 limit 条，逐条回调。
	ScanObjects(ctx context.Context, bucket, lo string, loIncl bool, hi string, limit int, fn func(Object) error) error
	BucketUsage(ctx context.Context) (map[string]Usage, error)
	// PrefixUsage 统计一个桶里落在任意一条前缀下的对象数和总大小；前缀之间有重叠时同一个对象只算一次。
	PrefixUsage(ctx context.Context, bucket string, prefixes []string) (Usage, error)

	// 分片上传
	InsertUpload(ctx context.Context, u Upload) error
	GetUpload(ctx context.Context, id string) (Upload, error)
	ListUploadIDs(ctx context.Context) (map[string]bool, error)
	ListUploads(ctx context.Context, bucket, prefix string) ([]Upload, error)
	PutPart(ctx context.Context, p Part) error
	ListParts(ctx context.Context, uploadID string) ([]Part, error)
	// CommitUpload 登记对象并清掉这次上传及其分片记录，两步在一个事务里。
	CommitUpload(ctx context.Context, uploadID string, o Object) (prevID string, err error)
	AbortUpload(ctx context.Context, uploadID string) error

	// 管理员与会话
	CountAdmins(ctx context.Context) (int64, error)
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

	// 流量统计（按小时桶聚合）
	RecordTraffic(ctx context.Context, at time.Time, ingressBytes, egressBytes, requests int64) error
	QueryTraffic(ctx context.Context, since time.Time) ([]TrafficBucket, error)

	Close() error
}

// TrafficBucket 表示单个小时桶的 S3 流量与请求聚合统计。
type TrafficBucket struct {
	Hour         string `json:"hour"` // UTC 小时键，格式 2006-01-02T15
	IngressBytes int64  `json:"ingressBytes"`
	EgressBytes  int64  `json:"egressBytes"`
	Requests     int64  `json:"requests"`
}
