package entity

import "arkos/pkg/common"

// =========================================================
// 字典
// 归属约定：只放管理端展示枚举与跨模块通用枚举，性别/状态样式/举报类型等；
// 业务字典，衣物类别/颜色/风格等归各自业务模块的表，不进全局字典；
// 代码逻辑绑定的枚举，如 Enabled 判断用 Go 常量，永不进字典
// =========================================================

// DictType 字典类型
type DictType struct {
	ID       uint64 `gorm:"column:id;primaryKey" json:"id,string"`
	DictType string `gorm:"column:dict_type;type:varchar(100);not null;index:idx_dict_type;comment:类型标识 如 sys_gender" json:"dictType"`
	DictName string `gorm:"column:dict_name;type:varchar(100);not null;comment:类型名称" json:"dictName"`
	Enabled  int8   `gorm:"column:enabled;type:tinyint;default:0;comment:状态 0-正常 1-停用" json:"enabled"`
	Remark   string `gorm:"column:remark;type:varchar(255);comment:备注" json:"remark"`
	common.BaseTM
}

func (DictType) TableName() string {
	return "dict_type"
}
func (DictType) SnowflakePrimaryKey() {}

// DictType 内置字典类型，不可删，dict_type 变更前后端强依赖
var BuiltinDictTypes = map[string]bool{"sys_gender": true, "sys_enable_status": true}

// DictData 字典数据项
type DictData struct {
	ID        uint64 `gorm:"column:id;primaryKey" json:"id,string"`
	DictType  string `gorm:"column:dict_type;type:varchar(100);not null;index:idx_dict_data_type;comment:所属类型标识" json:"dictType"`
	DictLabel string `gorm:"column:dict_label;type:varchar(100);not null;comment:展示标签 如 男" json:"dictLabel"`
	DictValue string `gorm:"column:dict_value;type:varchar(100);not null;comment:存储值 如 1" json:"dictValue"`
	Sort      int    `gorm:"column:dict_sort;default:0;comment:排序 越小越靠前" json:"dictSort"`
	ListClass string `gorm:"column:list_class;type:varchar(50);comment:标签样式 default/primary/success/warning/danger" json:"listClass"`
	IsDefault int8   `gorm:"column:is_default;type:tinyint;default:0;comment:默认选中 0-否 1-是" json:"isDefault"`
	Enabled   int8   `gorm:"column:enabled;type:tinyint;default:0;comment:状态 0-正常 1-停用" json:"enabled"`
	Remark    string `gorm:"column:remark;type:varchar(255);comment:备注" json:"remark"`
	common.BaseTM
}

func (DictData) TableName() string {
	return "dict_data"
}
func (DictData) SnowflakePrimaryKey() {}
