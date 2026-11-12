package vo

// AttachmentItemVO 文件列表项，不暴露软删字段
// 与 entity.Attachment 一对一同名映射，由 PageConverter 反射转换
type AttachmentItemVO struct {
	ID         uint64 `json:"id,string"`
	BizType    string `json:"bizType"`
	BizID      uint64 `json:"bizId,string"`
	Type       string `json:"type"`
	OssKey     string `json:"ossKey"`
	Filename   string `json:"fileName"`
	Mime       string `json:"mime"`
	Size       int64  `json:"size"`
	CreateTime string `json:"createTime"`
}
