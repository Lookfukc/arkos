package common

import "time"

func Now() *JSONTime {
	t := JSONTime(time.Now())
	return &t
}
