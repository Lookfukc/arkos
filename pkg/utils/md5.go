package utils

import (
	"errors"
	"golang.org/x/crypto/bcrypt"
)

// ValidatePasswd 比对用户密码是否相等
// news 表示客户传递过来的密码，olds表示数据库中的密码
func ValidatePasswd(news string, olds string) (bool, error) {
	err := bcrypt.CompareHashAndPassword([]byte(olds), []byte(news))
	if err != nil {
		return false, errors.New("密码错误")
	}
	return true, nil
}

// GeneratePassWd 生成密码
func GeneratePassWd(src string) ([]byte, error) {
	return bcrypt.GenerateFromPassword([]byte(src), bcrypt.DefaultCost)
}
