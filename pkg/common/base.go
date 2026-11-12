package common

import "time"

type BaseDO struct {
	CreatedAt LocalDate `gorm:"column:create_time;comment:'创建时间'" json:"createTime" swaggertype:"string"`
	UpdatedAt LocalDate `gorm:"column:update_time;comment:'修改时间'" json:"updateTime"`
	DeleteAt  LocalDate `gorm:"column:delete_time;comment:'注销时间'" json:"deleteTime"`
	//ModifyUser  string    `gorm:"column:modify_user;comment:修改人" json:"-"`
	//DelFlag     bool      `gorm:"column:del_flag,comment:是否删除" json:"-"`
}

type BaseDB struct {
	CreatedAt LocalDate `gorm:"column:create_time;type:datetime;default:CURRENT_TIMESTAMP;comment:创建时间" json:"createTime" swaggertype:"string"`
	UpdatedAt LocalDate `gorm:"column:update_time;type:datetime;default:CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP;comment:修改时间" json:"updateTime" swaggertype:"string"`
	IsDeleted *int      `gorm:"column:is_deleted;default:0;comment:'是否删除：0-否，1-是'" json:"isDeleted"`
}

type BaseDS struct {
	CreatedAt LocalDate `gorm:"column:create_time;type:datetime;default:CURRENT_TIMESTAMP;comment:创建时间" json:"createTime" swaggertype:"string"`
	UpdatedAt LocalDate `gorm:"column:update_time;type:datetime;default:CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP;comment:修改时间" json:"updateTime" swaggertype:"string"`
}

type BaseTM struct {
	CreatedAt  LocalDate `gorm:"column:create_time;type:datetime;default:CURRENT_TIMESTAMP;comment:创建时间" json:"createTime" swaggertype:"string"`
	UpdatedAt  LocalDate `gorm:"column:update_time;type:datetime;default:CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP;comment:修改时间" json:"updateTime" swaggertype:"string"`
	IsDeleted  *int      `gorm:"column:is_deleted;default:0;comment:'是否删除：0-否，1-是'" json:"isDeleted"`
	DeleteTime LocalDate `gorm:"column:delete_time;comment:'注销时间'" json:"deleteTime"`
}

type BaseAuditAnSql struct {
	CreatedBy  uint64    `gorm:"column:created_by;type:bigint;comment:创建人ID" json:"createdBy,string"`
	UpdatedBy  uint64    `gorm:"column:updated_by;type:bigint;comment:修改人ID" json:"updatedBy,string"`
	CreateTime LocalDate `gorm:"column:create_time;type:datetime;default:CURRENT_TIMESTAMP;comment:创建时间" json:"createTime" swaggertype:"string"`
	UpdateTime LocalDate `gorm:"column:update_time;type:datetime;default:CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP;comment:修改时间" json:"updateTime" swaggertype:"string"`
}

type BasePg struct {
	CreateTime LocalDate `gorm:"column:create_time;type:timestamp;default:now();comment:创建时间" json:"createTime" swaggertype:"string"`
	UpdateTime LocalDate `gorm:"column:update_time;type:timestamp;default:now();comment:修改时间" json:"updateTime" swaggertype:"string"`
}

type BasePgd struct {
	CreateTime time.Time `gorm:"column:create_time;type:timestamp;default:now();comment:创建时间" json:"createTime" swaggertype:"string"`
	UpdateTime time.Time `gorm:"column:update_time;type:timestamp;default:now();comment:修改时间" json:"updateTime" swaggertype:"string"`
	IsDeleted  *int      `gorm:"column:is_delete;default:0;comment:'是否删除：0-否，1-是'" json:"isDeleted"`
}

type BasePgm struct {
	CreateTime time.Time  `gorm:"column:create_time;type:timestamp;default:now();comment:创建时间" json:"createTime" swaggertype:"string"`
	UpdateTime time.Time  `gorm:"column:update_time;type:timestamp;default:now();comment:修改时间" json:"updateTime" swaggertype:"string"`
	DeleteTime *time.Time `gorm:"column:delete_time;type:timestamp;comment:'注销时间'" json:"deleteTime"`
	IsDeleted  *int       `gorm:"column:is_deleted;default:0;comment:'是否删除：0-否，1-是'" json:"isDeleted"`
}
