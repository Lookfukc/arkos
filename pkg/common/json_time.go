package common

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type JSONTime time.Time

const (
	layoutDateTime    = "2006-01-02 15:04:05"
	layoutDateTimeMin = "2006-01-02 15:04"
)

// -------- JSON 解析 --------
func (t *JSONTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), "\"")
	if s == "" || s == "null" {
		*t = JSONTime(time.Time{})
		return nil
	}

	if tt, err := time.ParseInLocation(layoutDateTime, s, time.Local); err == nil {
		*t = JSONTime(tt)
		return nil
	}
	if tt, err := time.ParseInLocation(layoutDateTimeMin, s, time.Local); err == nil {
		*t = JSONTime(tt)
		return nil
	}
	return fmt.Errorf("invalid datetime format: %s", s)
}

func (t JSONTime) MarshalJSON() ([]byte, error) {
	tt := time.Time(t)
	if tt.IsZero() {
		return []byte(`""`), nil
	}
	return json.Marshal(tt.Format(layoutDateTime))
}

func (t JSONTime) ToTime() time.Time {
	return time.Time(t)
}

// -------- DB 读写 --------
// 写数据库时调用
func (t JSONTime) Value() (driver.Value, error) {
	tt := time.Time(t)
	if tt.IsZero() {
		return nil, nil
	}
	// 存储不带时区
	return tt.Format("2006-01-02 15:04:05"), nil
}

// 从数据库读出时调用
func (t *JSONTime) Scan(value interface{}) error {
	if value == nil {
		*t = JSONTime(time.Time{})
		return nil
	}
	switch v := value.(type) {
	case time.Time:
		*t = JSONTime(v)
		return nil
	case []byte:
		tt, err := time.ParseInLocation(layoutDateTime, string(v), time.Local)
		if err != nil {
			return err
		}
		*t = JSONTime(tt)
		return nil
	case string:
		tt, err := time.ParseInLocation(layoutDateTime, v, time.Local)
		if err != nil {
			return err
		}
		*t = JSONTime(tt)
		return nil
	default:
		return fmt.Errorf("unsupported type: %T", v)
	}
}
