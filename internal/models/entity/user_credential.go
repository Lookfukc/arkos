package entity

import "arkos/pkg/common"

// UserCredential 用户敏感凭证表，与 user 一对一，加密模式：
//   - xxx_enc  AES-256-GCM 密文，可逆，查看完整值走 GetSensitive 解密接口
//   - xxx_hash HMAC-SHA256 等值查重，如一个手机号只能建一个用户
//   - xxx_mask 脱敏值，列表与详情默认展示
//   - address 与紧急联系人电话无查重业务，只有 enc + mask
type UserCredential struct {
	ID     uint64 `gorm:"column:id;primaryKey" json:"id,string"`
	UserID uint64 `gorm:"column:user_id;type:bigint;not null;uniqueIndex:uk_credential_user;comment:用户ID user.id" json:"userId,string"`

	PhoneEnc  []byte `gorm:"column:phone_enc;type:varbinary(255);comment:AES-256-GCM 密文" json:"-"`
	PhoneHash string `gorm:"column:phone_hash;type:char(64);index:idx_phone_hash;comment:HMAC-SHA256 查重用" json:"-"`
	PhoneMask string `gorm:"column:phone_mask;type:varchar(20);comment:138****8000 展示用" json:"phone"`

	EmailEnc  []byte `gorm:"column:email_enc;type:varbinary(512);comment:AES-256-GCM 密文" json:"-"`
	EmailHash string `gorm:"column:email_hash;type:char(64);index:idx_email_hash;comment:HMAC-SHA256 查重用" json:"-"`
	EmailMask string `gorm:"column:email_mask;type:varchar(100);comment:t***@x.com 展示用" json:"email"`

	IDCardEnc  []byte `gorm:"column:id_card_enc;type:varbinary(255);comment:AES-256-GCM 密文" json:"-"`
	IDCardHash string `gorm:"column:id_card_hash;type:char(64);index:idx_id_card_hash;comment:HMAC-SHA256 防重复建档" json:"-"`
	IDCardMask string `gorm:"column:id_card_mask;type:varchar(20);comment:110101********1234 展示用" json:"idCard"`

	AddressEnc  []byte `gorm:"column:address_enc;type:varbinary(1024);comment:AES-256-GCM 密文" json:"-"`
	AddressMask string `gorm:"column:address_mask;type:varchar(128);comment:北京市朝阳区*** 展示用" json:"address"`

	EmergencyPhoneEnc  []byte `gorm:"column:emergency_phone_enc;type:varbinary(255);comment:紧急联系人电话密文" json:"-"`
	EmergencyPhoneMask string `gorm:"column:emergency_phone_mask;type:varchar(20);comment:139****9000 展示用" json:"emergencyContactPhone"`

	common.BaseTM
}

func (UserCredential) TableName() string {
	return "user_credential"
}
func (UserCredential) SnowflakePrimaryKey() {}
