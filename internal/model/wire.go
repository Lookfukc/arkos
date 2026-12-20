package model

import (
	"encoding/json"
	"errors"
)

// ---- 错误在节点之间怎么传 ----
//
// 写命令在分区的领头节点上算出结果，其中「不行」的结果要原样带回发起请求的那个节点。
// 哨兵错误（找不到桶、配额超了……）按名字传，到了对面还原成同一个错误值，调用方的 errors.Is 照样认得。

// WireErr 是一个错误的传输形式。
type WireErr struct {
	Name   string    `json:"name,omitempty"` // 普通哨兵错误的名字
	Status int       `json:"status,omitempty"`
	Code   string    `json:"code,omitempty"` // S3 错误码
	Msg    string    `json:"msg"`
	Quota  *QuotaNum `json:"quota,omitempty"`
}

type QuotaNum struct{ Used, Quota, Growth int64 }

// plainSentinels 是状态机会返回的普通错误。带 HTTP 语义的那些不用列：它们按状态码和错误码传（见 EncodeErr）。
var plainSentinels = []error{ErrNotFound, ErrNameTaken, ErrMoved, ErrSettingNotFound, ErrStale}

// EncodeErr 把一个错误变成能上网、能还原的形式。
func EncodeErr(err error) *WireErr {
	w := &WireErr{Msg: err.Error()}
	var q *QuotaError
	if errors.As(err, &q) {
		return &WireErr{Name: "quota", Status: q.Status, Code: q.Code, Msg: q.Message, Quota: &QuotaNum{q.Used, q.Quota, q.Growth}}
	}
	var s *S3Error
	if errors.As(err, &s) {
		w.Status, w.Code, w.Msg = s.Status, s.Code, s.Message
		return w
	}
	for _, p := range plainSentinels {
		if errors.Is(err, p) {
			w.Name = p.Error()
			return w
		}
	}
	return w
}

// ToError 把传过来的错误还原成本进程里的错误值。带 HTTP 语义的错误按状态码和错误码认出是哪一个，
// 认得出就把那个哨兵错误原样给出去，调用方的 errors.Is 不用改。
func (w *WireErr) ToError() error {
	if w == nil {
		return nil
	}
	if w.Name == "quota" {
		q := &QuotaError{S3Error: S3Error{Status: w.Status, Code: w.Code, Message: w.Msg}}
		if w.Quota != nil {
			q.Used, q.Quota, q.Growth = w.Quota.Used, w.Quota.Quota, w.Quota.Growth
		}
		return q
	}
	if w.Code != "" {
		return &S3Error{Status: w.Status, Code: w.Code, Message: w.Msg}
	}
	if w.Name != "" {
		for _, p := range plainSentinels {
			if p.Error() == w.Name {
				if w.Msg == w.Name {
					return p
				}
				return &wrappedSentinel{msg: w.Msg, sent: p}
			}
		}
	}
	return errors.New(w.Msg)
}

// wrappedSentinel 是「哨兵错误 + 补充说明」：文本是传过来的那句，errors.Is 认得出底下那个哨兵。
type wrappedSentinel struct {
	msg  string
	sent error
}

func (e *wrappedSentinel) Error() string { return e.msg }
func (e *wrappedSentinel) Unwrap() error { return e.sent }

// FatalError 包住「这个副本已经不可信」的错误：盘坏了、库写不进去。状态机把它往上抛，节点就停下来。
// 没包过的错误一律算业务结果（这条命令不行），只会回给提交的人。
type FatalError struct{ Err error }

func (e *FatalError) Error() string { return "元数据状态机无法继续: " + e.Err.Error() }
func (e *FatalError) Unwrap() error { return e.Err }

// Fatal 把一个错误标成「不可信」。
func Fatal(err error) error {
	if err == nil {
		return nil
	}
	var f *FatalError
	if errors.As(err, &f) {
		return err
	}
	return &FatalError{Err: err}
}

// ---- 结果 ----

// Outcome 是一条命令在状态机上的结果：返回值（JSON）或者「不行」的原因，二者取一。
type Outcome struct {
	Ret json.RawMessage `json:"ret,omitempty"`
	Err *WireErr        `json:"err,omitempty"`
}

// Value 把返回值解码到 v 里。
func (o *Outcome) Value(v any) error {
	if o == nil || o.Ret == nil || v == nil {
		return nil
	}
	return json.Unmarshal(o.Ret, v)
}

// ToError 给出「不行」的原因；行就是 nil。
func (o *Outcome) ToError() error {
	if o == nil || o.Err == nil {
		return nil
	}
	return o.Err.ToError()
}

// OK 把状态机的返回值包成结果。
func OK(v any) *Outcome {
	if v == nil {
		return &Outcome{}
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return Rejected(err)
	}
	return &Outcome{Ret: raw}
}

// Rejected 把一个业务错误包成结果。
func Rejected(err error) *Outcome {
	return &Outcome{Err: EncodeErr(err)}
}

// Result 是状态机每个分支最省事的收尾：err 不是 nil 就是「不行」，否则带上课返回值。
func Result(v any, err error) (*Outcome, error) {
	if err != nil {
		var f *FatalError
		if errors.As(err, &f) {
			return nil, err
		}
		return Rejected(err), nil
	}
	return OK(v), nil
}

// OutcomeList 是一条合并日志的结果：里面每条命令各有一份，顺序和日志里一样。
type OutcomeList []*Outcome
