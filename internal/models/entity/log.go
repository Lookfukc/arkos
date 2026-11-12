package entity

import "arkos/pkg/common"

// 登录日志状态，语义是进出会话流水：谁什么时候进来、什么时候出去
// 登录日志状态，纯成败语义；登录还是登出由 Operation 字段表达
const (
	LoginStatusSuccess int8 = 0 // 成功
	LoginStatusFail    int8 = 1 // 失败
)

// 登录日志动作文本
const (
	LoginOpLogin  = "登录"
	LoginOpLogout = "登出"
)

// LoginLog 登录日志，登录成功失败与登出都记录
type LoginLog struct {
	ID            uint64 `gorm:"column:id;primaryKey" json:"id,string"`
	UserID        uint64 `gorm:"column:user_id;type:bigint;index;comment:用户ID，失败时可能为0" json:"userId,string"`
	UserName      string `gorm:"column:user_name;type:varchar(64);index;comment:尝试登录的登录名" json:"userName"`
	SourceType    string `gorm:"column:source_type;type:varchar(50);comment:登录来源" json:"sourceType"`
	IP            string `gorm:"column:ip;type:varchar(64);comment:登录IP" json:"ip"`
	LoginLocation string `gorm:"column:login_location;type:varchar(50);comment:登录归属地" json:"loginLocation"`
	DeviceName    string `gorm:"column:device_name;type:varchar(50);comment:登录设备" json:"deviceName"`
	Browser       string `gorm:"column:browser;type:varchar(64);comment:浏览器，由UA解析 如 Chrome 120" json:"browser"`
	Platform      string `gorm:"column:platform;type:varchar(64);comment:操作系统，由UA解析 如 Windows" json:"platform"`
	Operation     string `gorm:"column:operation;type:text;comment:操作内容" json:"operation"`
	RequestStatus int    `gorm:"column:request_status;comment:'请求状态'" json:"requestStatus"`
	Status        int8   `gorm:"column:status;type:tinyint;default:0;comment:状态 0-登录成功 1-登录失败" json:"status"`
	ErrorMsg      string `gorm:"column:error_msg;type:varchar(255);comment:失败原因" json:"errorMsg"`
	common.BaseDS
}

func (LoginLog) TableName() string {
	return "login_log"
}
func (LoginLog) SnowflakePrimaryKey() {}

// OperationLog 操作日志，记录写操作请求
type OperationLog struct {
	ID       uint64 `gorm:"column:id;primaryKey" json:"id,string"`
	UserID   uint64 `gorm:"column:user_id;type:bigint;index;comment:操作用户ID" json:"userId,string"`
	UserName string `gorm:"column:user_name;type:varchar(64);comment:操作用户登录名" json:"userName"`
	Method   string `gorm:"column:method;type:varchar(10);comment:HTTP 方法" json:"method"`
	Path     string `gorm:"column:path;type:varchar(255);index;comment:请求路径" json:"path"`
	Params   string `gorm:"column:params;type:text;comment:请求参数，密码类字段已打码" json:"params"`
	IP       string `gorm:"column:ip;type:varchar(64);comment:操作IP" json:"ip"`
	Status   int    `gorm:"column:status;comment:HTTP 响应码" json:"status"`
	CostMs   int    `gorm:"column:cost_ms;comment:耗时毫秒" json:"costMs"`
	ErrorMsg string `gorm:"column:error_msg;type:varchar(500);comment:错误信息" json:"errorMsg"`
	common.BaseDS
}

func (OperationLog) TableName() string {
	return "operation_log"
}
func (OperationLog) SnowflakePrimaryKey() {}
