package vo

// UserItemVO 用户列表项，含档案与脱敏联系方式
type UserItemVO struct {
	ID                    uint64 `json:"id,string"`
	UserName              string `json:"userName"`
	RealName              string `json:"realName"`
	NickName              string `json:"nickName"`
	Avatar                string `json:"avatar"`
	Gender                int8   `json:"gender"`
	Bio                   string `json:"bio"`
	Age                   int    `json:"age"` // 由 birthday 实时计算，未填为 0
	JobNo                 string `json:"jobNo"`
	HireDate              string `json:"hireDate"`
	Birthday              string `json:"birthday"`
	Education             string `json:"education"`
	Phone                 string `json:"phone"`   // 脱敏 138****8000
	Email                 string `json:"email"`   // 脱敏 t***@x.com
	IDCard                string `json:"idCard"`  // 脱敏 110101********1234
	Address               string `json:"address"` // 脱敏 北京市朝阳区***
	EmergencyContactName  string `json:"emergencyContactName"`
	EmergencyContactPhone string `json:"emergencyContactPhone"` // 脱敏 139****9000
	Enabled               int8   `json:"enabled"`
	Remark                string `json:"remark"`
	CreateTime            string `json:"createTime"`
}

// UserSensitiveVO 敏感信息完整值，走 GetSensitive 接口返回
type UserSensitiveVO struct {
	ID                    uint64 `json:"id,string"`
	UserName              string `json:"userName"`
	RealName              string `json:"realName"`
	Phone                 string `json:"phone"`
	Email                 string `json:"email"`
	IDCard                string `json:"idCard"`
	Address               string `json:"address"`
	EmergencyContactName  string `json:"emergencyContactName"`
	EmergencyContactPhone string `json:"emergencyContactPhone"`
}

// GetInfoVO getInfo：当前用户信息，前端初始化用
type GetInfoVO struct {
	ID            uint64   `json:"id,string"`
	UserName      string   `json:"userName"`
	NickName      string   `json:"nickName"`
	Avatar        string   `json:"avatar"`
	Gender        int8     `json:"gender"`
	Bio           string   `json:"bio"`
	MustChangePwd bool     `json:"mustChangePwd"`
	Roles         []string `json:"roles"`       // 无权限模板固定空列表
	Permissions   []string `json:"permissions"` // 无权限模板固定空列表
}
