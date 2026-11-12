package dto

// DictTypeSaveDTO 新增/编辑字典类型，ID=0 新增
type DictTypeSaveDTO struct {
	ID       uint64 `json:"id,string"`
	DictType string `json:"dictType" binding:"required"`
	DictName string `json:"dictName" binding:"required"`
	Enabled  int8   `json:"enabled" binding:"omitempty,oneof=0 1"`
	Remark   string `json:"remark"`
}

// DictDataSaveDTO 新增/编辑字典数据项，ID=0 新增
type DictDataSaveDTO struct {
	ID        uint64 `json:"id,string"`
	DictType  string `json:"dictType" binding:"required"`
	DictLabel string `json:"dictLabel" binding:"required"`
	DictValue string `json:"dictValue" binding:"required"`
	Sort      int    `json:"sort"`
	ListClass string `json:"listClass" binding:"omitempty,oneof=default primary success warning danger info"`
	IsDefault int8   `json:"isDefault" binding:"omitempty,oneof=0 1"`
	Enabled   int8   `json:"enabled" binding:"omitempty,oneof=0 1"`
	Remark    string `json:"remark"`
}
