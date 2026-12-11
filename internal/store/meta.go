package store

import (
	"context"
	"time"
)

// Bucket 是一个存储桶。
type Bucket struct {
	Name       string    `json:"name"`
	PublicRead bool      `json:"publicRead"`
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

// Admin 是管理口（控制台）的登录账号。只有一种角色，不细分权限。
type Admin struct {
	ID            int64      `json:"id"`
	UserName      string     `json:"userName"`
	PasswordHash  string     `json:"-"`
	NickName      string     `json:"nickName"`
	RealName      string     `json:"realName"`
	Avatar        string     `json:"avatar"`
	Status        int        `json:"status"` // 1 启用，0 停用
	MustChangePwd bool       `json:"mustChangePwd"`
	TokenVersion  int        `json:"-"`
	CreatedAt     time.Time  `json:"createTime"`
	LastLoginAt   *time.Time `json:"lastLoginTime"`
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
	CountObjects(ctx context.Context, bucket, prefix string) (int64, error)

	// 对象
	PutObject(ctx context.Context, o Object) (prevID string, err error)
	GetObject(ctx context.Context, bucket, key string) (Object, error)
	DeleteObject(ctx context.Context, bucket, key string) (id string, ok bool, err error)
	// ScanObjects 按对象名升序扫出 (lo, hi) 或 [lo, hi) 内的对象，最多 limit 条，逐条回调。
	ScanObjects(ctx context.Context, bucket, lo string, loIncl bool, hi string, limit int, fn func(Object) error) error
	BucketUsage(ctx context.Context) (map[string]Usage, error)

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
	UpdateAdminProfile(ctx context.Context, id int64, nickName, realName, avatar string) error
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
	TouchKey(ctx context.Context, accessKey string, t time.Time) error

	// 日志与设置
	InsertLoginLog(ctx context.Context, l LoginLog) error
	// ListLoginLogs 按时间倒序分页；adminID 为 0 时查全部。
	ListLoginLogs(ctx context.Context, adminID int64, page, pageSize int) (Page[LoginLog], error)
	InsertOpLog(ctx context.Context, l OpLog) error
	ListOpLogs(ctx context.Context, page, pageSize int) (Page[OpLog], error)
	PruneLogs(ctx context.Context, before time.Time) (int64, error)
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error

	Close() error
}
