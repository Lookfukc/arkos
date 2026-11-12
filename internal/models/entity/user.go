package entity

import "arkos/pkg/common"

// User 用户表，登录账号
// 登录走 /api/v1/auth/*，token 用 jwt.secret 签发，subject 形如 sys:<id>
// 账号凭证与人事档案同表分语义区，敏感联系方式在 user_credential
type User struct {
	// 账号凭证区
	ID            uint64 `gorm:"column:id;primaryKey" json:"id,string"`
	UserName      string `gorm:"column:user_name;type:varchar(64);not null;comment:登录名" json:"userName"`
	Password      string `gorm:"column:password;type:varchar(128);comment:密码哈希" json:"-"`
	Enabled       int8   `gorm:"column:enabled;type:tinyint;default:0;comment:状态 0-正常 1-禁用" json:"enabled"`
	MustChangePwd int8   `gorm:"column:must_change_pwd;type:tinyint;default:0;comment:强制改密 0-否 1-是（引导创建/被重置密码后置1，改密后归0）" json:"mustChangePwd"`
	Remark        string `gorm:"column:remark;type:varchar(255);comment:备注" json:"remark"`

	// 人事档案区，明文，敏感联系类字段见 user_credential
	RealName             string  `gorm:"column:real_name;type:varchar(64);comment:真实姓名，明文，列表搜索与展示用" json:"realName"`
	NickName             string  `gorm:"column:nick_name;type:varchar(64);comment:昵称" json:"nickName"`
	Avatar               *string `gorm:"column:avatar;type:varchar(255);default:'avatar/header.png';comment:头像OSS对象key" json:"avatar"`
	Gender               int8    `gorm:"column:gender;type:tinyint;default:0;comment:性别 0-未知 1-男 2-女" json:"gender"`
	Bio                  string  `gorm:"column:bio;type:varchar(255);comment:个人简介" json:"bio"`
	JobNo                string  `gorm:"column:job_no;type:varchar(32);comment:工号" json:"jobNo"`
	HireDate             string  `gorm:"column:hire_date;type:varchar(10);comment:入职日期 yyyy-MM-dd" json:"hireDate"`
	Birthday             string  `gorm:"column:birthday;type:varchar(10);comment:生日 yyyy-MM-dd，年龄由接口实时计算" json:"birthday"`
	Education            string  `gorm:"column:education;type:varchar(32);comment:学历，取字典 sys_education 的 value" json:"education"`
	EmergencyContactName string  `gorm:"column:emergency_contact_name;type:varchar(64);comment:紧急联系人姓名，明文" json:"emergencyContactName"`

	common.BaseTM
}

func (User) TableName() string {
	return "user"
}
func (User) SnowflakePrimaryKey() {}
