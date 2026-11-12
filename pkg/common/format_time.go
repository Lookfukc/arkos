// common/time.go
package common

import (
	"database/sql/driver"
	"fmt"
	"time"
)

type LocalDate struct {
	*time.Time
}

func (t LocalDate) MarshalJSON() ([]byte, error) {
	if t.Time == nil {
		return []byte("null"), nil
	}
	return []byte(`"` + t.Time.Format("2006-01-02 15:04:05") + `"`), nil
}

func (t *LocalDate) UnmarshalJSON(data []byte) error {
	str := string(data)
	if str == "null" {
		return nil
	}
	str = str[1 : len(str)-1]
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", str, time.Local)
	if err != nil {
		return err
	}
	t.Time = &parsed
	return nil
}

func (t LocalDate) Value() (driver.Value, error) {
	if t.Time == nil {
		return nil, nil
	}
	return *t.Time, nil
}

func (t *LocalDate) Scan(value interface{}) error {
	if value == nil {
		t.Time = nil
		return nil
	}
	v, ok := value.(time.Time)
	if !ok {
		return fmt.Errorf("无法转换为 time.Time")
	}
	t.Time = &v
	return nil
}

// NewLocalDateFromPtr *time.Time 转 LocalDate，nil 返回空值
func NewLocalDateFromPtr(t *time.Time) LocalDate {
	if t == nil {
		return LocalDate{}
	}
	return LocalDate{Time: t}
}

// NewLocalDatePtr *time.Time 转 *LocalDate，nil 返回 nil
func NewLocalDatePtr(t *time.Time) *LocalDate {
	if t == nil {
		return nil
	}
	return &LocalDate{Time: t}
}
