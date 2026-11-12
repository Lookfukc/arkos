package vo

// DictItemVO 字典数据项，缓存/取值接口的轻量形态
type DictItemVO struct {
	Label     string `json:"label"`
	Value     string `json:"value"`
	Sort      int    `json:"sort"`
	ListClass string `json:"listClass"` // 标签样式 default/primary/success/warning/danger
	IsDefault bool   `json:"isDefault"`
}
