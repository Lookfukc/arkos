package common

// 定义 BusinessType 枚举

type BusinessType int

const (
	// 其它
	Other BusinessType = iota
	// 新增
	Insert
	// 修改
	Update
	// 删除
	Delete
	// 浏览
	List
	// 导出
	Export
	// 导入
	Import
	// 批量删除
	BatchDelete
	// 上传
	Upload
	// 执行（SSH 命令执行、巡检手动执行等）
	Exec
	// 重置密码
	ResetPwd
	// 处理（告警处理等）
	Resolve
)

// BusinessTypeStringMap 将 BusinessType 转换为字符串描述
var BusinessTypeStringMap = map[BusinessType]string{
	Other:       "OTHER",
	Insert:      "INSERT",
	Update:      "UPDATE",
	Delete:      "DELETE",
	List:        "LIST",
	Export:      "EXPORT",
	Import:      "IMPORT",
	BatchDelete: "BATCHDELETE",
	Upload:      "UPLOAD",
	Exec:        "EXEC",
	ResetPwd:    "RESETPWD",
	Resolve:     "RESOLVE",
}

// String 返回 BusinessType 的字符串描述
func (bt BusinessType) String() string {
	return BusinessTypeStringMap[bt]
}

// 直接创建一个映射的字符串常量，简化访问

var (
	BusinessTypeOther    = BusinessType(Other).String()
	BusinessTypeInsert   = BusinessType(Insert).String()
	BusinessTypeUpdate   = BusinessType(Update).String()
	BusinessTypeDelete   = BusinessType(Delete).String()
	BusinessTypeList     = BusinessType(List).String()
	BusinessTypeExport   = BusinessType(Export).String()
	BusinessTypeImport   = BusinessType(Import).String()
	BusinessTypeBatchDel = BusinessType(BatchDelete).String()
	BusinessTypeUpload   = BusinessType(Upload).String()
	BusinessTypeExec     = BusinessType(Exec).String()
	BusinessTypeResetPwd = BusinessType(ResetPwd).String()
	BusinessTypeResolve  = BusinessType(Resolve).String()
)
