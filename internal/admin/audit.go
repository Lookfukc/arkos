package admin

import (
	"context"
	"encoding/json"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/store"
)

// 操作记录里「做了什么」存固定的代码，「涉及了什么」存 JSON 数据（授权、字节数、目标路径……），
// 控制台按查看者当时用的语言现拼文案。以前这里直接存拼好的中文句子，英文界面只能原样显示。
// 代码上线后不再改名：存量记录靠它认。
const (
	actPasswordChange    = "password.change"
	actUserCreate        = "user.create"
	actUserUpdate        = "user.update"
	actUserResetPassword = "user.resetPassword"
	actUserDelete        = "user.delete"
	actBucketCreate      = "bucket.create"
	actBucketUpdate      = "bucket.update"
	actBucketDelete      = "bucket.delete"
	actKeyCreate         = "key.create"
	actKeyUpdate         = "key.update"
	actKeyDelete         = "key.delete"
	actGroupCreate       = "group.create"
	actGroupUpdate       = "group.update"
	actGroupDelete       = "group.delete"
	actObjectDelete      = "object.delete"
	actObjectsDelete     = "objects.delete"
	actFolderCreate      = "folder.create"
	actObjectCopy        = "object.copy"
	actShareLink         = "shareLink.create"
	actObjectUpload      = "object.upload"
	actUploadStart       = "upload.start"
	actUploadComplete    = "upload.complete"
	actUploadAbort       = "upload.abort"
)

// auditChange 是「改了哪一项、改成了什么」。修改用户、修改存储桶的详情是一串它。
// V 不加 omitempty：停用用户记的是 status=0，0 被省掉的话控制台就分不清「停用」和「没写」。
type auditChange struct {
	K string `json:"k"`
	V any    `json:"v"`
}

// maxAuditDetail 是详情的上限。正常操作远用不到；授权条目极多时会超，超了就只留一句说明。
const maxAuditDetail = 2048

// audit 把一次关键操作记进操作记录（谁、在哪、做了什么）。
// detail 是这次操作涉及的数据，序列化成 JSON 存下来；传 nil 表示没有要记的细节。
func (s *Server) audit(c *gin.Context, action, target string, detail any) {
	a := currentAdmin(c)
	text := ""
	if detail != nil {
		if b, err := json.Marshal(detail); err != nil {
			s.log.Warn("操作记录详情序列化失败", "action", action, "err", err)
		} else if len(b) > maxAuditDetail {
			text = `{"truncated":true}`
		} else {
			text = string(b)
		}
	}
	err := s.e.Meta.InsertOpLog(context.WithoutCancel(c.Request.Context()), store.OpLog{
		AdminID: a.ID, UserName: a.UserName, Action: action, Target: truncate(target, 256),
		Detail: text, IP: clientIP(c), CreatedAt: s.now(),
	})
	if err != nil {
		s.log.Warn("写操作日志失败", "err", err)
	}
}
