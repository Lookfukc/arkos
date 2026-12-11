package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Engine 管理一个数据目录：
//
//	/data
//	  arkos.db        元数据库（SQLite，含 -wal/-shm）
//	  objects/xx/id   对象内容，按随机 id 存放；桶名和对象名只在数据库里
//	  uploads/id/N    分片上传暂存
//	  tmp/            正在写入的文件，写完改名进 objects
type Engine struct {
	root    string
	dbPath  string
	objects string
	tmp     string
	uploads string
	// Meta 是元数据读写口，管理接口与 S3 接口通过它拿账号、密钥、日志等数据。
	Meta Meta
	log  *slog.Logger
	lock *os.File
}

// Open 打开（必要时初始化）数据目录。同一个目录同时只允许一个 arkos 进程使用。
func Open(dir string, log *slog.Logger) (*Engine, error) {
	if log == nil {
		log = slog.Default()
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	e := &Engine{
		root:    root,
		dbPath:  filepath.Join(root, "arkos.db"),
		objects: filepath.Join(root, "objects"),
		tmp:     filepath.Join(root, "tmp"),
		uploads: filepath.Join(root, "uploads"),
		log:     log,
	}
	for _, d := range []string{root, e.objects, e.tmp, e.uploads} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if err := e.acquireLock(); err != nil {
		return nil, err
	}
	if err := e.openMeta(); err != nil {
		e.releaseLock()
		return nil, err
	}
	if err := e.cleanup(); err != nil {
		e.Meta.Close()
		e.releaseLock()
		return nil, err
	}
	return e, nil
}

// Close 关闭元数据库并释放目录锁。
func (e *Engine) Close() error {
	var first error
	if e.Meta != nil {
		if err := e.Meta.Close(); err != nil {
			first = err
		}
		e.Meta = nil
	}
	if err := e.releaseLock(); err != nil && first == nil {
		first = err
	}
	return first
}

func (e *Engine) acquireLock() error {
	f, err := os.OpenFile(filepath.Join(e.root, ".arkos.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return errors.New("数据目录 " + e.root + " 已被另一个 arkos 进程使用")
	}
	e.lock = f
	return nil
}

func (e *Engine) releaseLock() error {
	if e.lock == nil {
		return nil
	}
	err := e.lock.Close()
	e.lock = nil
	return err
}

// cleanup 清掉上次异常退出留下的半成品：tmp 里的临时文件、数据库里已不存在的分片上传目录。
func (e *Engine) cleanup() error {
	ctx := context.Background()
	if ents, err := os.ReadDir(e.tmp); err != nil {
		return err
	} else {
		for _, ent := range ents {
			if err := os.RemoveAll(filepath.Join(e.tmp, ent.Name())); err != nil {
				return err
			}
		}
	}
	live, err := e.Meta.ListUploadIDs(ctx)
	if err != nil {
		return err
	}
	ents, err := os.ReadDir(e.uploads)
	if err != nil {
		return err
	}
	for _, ent := range ents {
		if !live[ent.Name()] {
			if err := os.RemoveAll(filepath.Join(e.uploads, ent.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Housekeeping 每小时清一次过期登录会话与超过保留期的日志，直到 ctx 结束。
func (e *Engine) Housekeeping(ctx context.Context) {
	const logRetention = 180 * 24 * time.Hour
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if _, err := e.Meta.DeleteExpiredSessions(ctx, now); err != nil {
				e.log.Warn("清理过期会话失败", "err", err)
			}
			if _, err := e.Meta.PruneLogs(ctx, now.Add(-logRetention)); err != nil {
				e.log.Warn("清理旧日志失败", "err", err)
			}
		}
	}
}

// Dir 返回数据目录（/data）。管理口用它查磁盘用量。
func (e *Engine) Dir() string { return e.root }

func (e *Engine) objectPath(id string) string {
	return filepath.Join(e.objects, id[:2], id)
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// isID 判断 s 是不是本引擎生成的 id（32 位十六进制）。客户端传来的 id 用进文件路径之前先过它。
func isID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func now() time.Time { return time.Now().UTC().Truncate(time.Millisecond) }

// S3Error 是带 HTTP 状态与 S3 错误码的错误。
type S3Error struct {
	Status  int
	Code    string
	Message string
}

func (e *S3Error) Error() string { return e.Code + ": " + e.Message }

func s3Error(status int, code, msg string) *S3Error {
	return &S3Error{Status: status, Code: code, Message: msg}
}

// AsS3Error 取出错误里的 S3 语义；不是引擎错误时按内部错误处理。
func AsS3Error(err error) *S3Error {
	var se *S3Error
	if errors.As(err, &se) {
		return se
	}
	return &S3Error{Status: http.StatusInternalServerError, Code: "InternalError", Message: "We encountered an internal error"}
}
