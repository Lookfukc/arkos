package entity

import "arkos/pkg/common"

// AttachmentType 附件媒体类型
type AttachmentType string

const (
	AttachmentTypeImage AttachmentType = "image" // 图片
	AttachmentTypeVideo AttachmentType = "video" // 视频
	AttachmentTypeAudio AttachmentType = "audio" // 音频
	AttachmentTypeFile  AttachmentType = "file"  // 文档等其他文件
)

// 附件的业务类型，登记时标记文件属于哪个业务，新业务落地时在此补常量
const (
	BizTypeAvatar = "avatar" // 头像
	BizTypeFile   = "file"   // 通用附件
)

// Attachment 通用附件登记表，上传的文件都登记在此
// 归属按 user_id 定位，业务按 biz_type + biz_id 关联，直传先传后关联场景 biz_id 为 0，业务保存时回填
type Attachment struct {
	ID       uint64         `gorm:"column:id;primaryKey" json:"id,string"`
	UserID   uint64         `gorm:"column:user_id;type:bigint;not null;index:idx_owner;comment:归属者ID user.id" json:"userId,string"`
	BizType  string         `gorm:"column:biz_type;type:varchar(32);not null;index:idx_biz;comment:业务类型 avatar/file" json:"bizType"`
	BizID    uint64         `gorm:"column:biz_id;type:bigint;not null;default:0;index:idx_biz;comment:业务ID，直传先传后关联时为0，关联后回填" json:"bizId,string"`
	Type     AttachmentType `gorm:"column:type;type:varchar(16);not null;comment:媒体类型 image/video/audio/file" json:"type"`
	OssKey   string         `gorm:"column:oss_key;type:varchar(512);not null;comment:MinIO对象key" json:"ossKey"`
	Filename string         `gorm:"column:file_name;type:varchar(255);not null;comment:原始文件名" json:"fileName"`
	Mime     string         `gorm:"column:mime;type:varchar(128);comment:MIME类型" json:"mime"`
	Size     int64          `gorm:"column:size;type:bigint;comment:文件大小字节" json:"size"`
	common.BaseDB
}

func (Attachment) TableName() string {
	return "attachment"
}
func (Attachment) SnowflakePrimaryKey() {}
