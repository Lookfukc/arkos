package utils

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// UpdateKind 定义更新策略
type UpdateKind int

const (
	// PresentNonEmptyString PresentNonEmptyString: 仅当字段出现且为非空字符串时才更新（避免误清空）
	PresentNonEmptyString UpdateKind = iota
	// PresentAnyValue PresentAnyValue: 只要字段在请求里出现就更新（允许 0、false、"" 等）
	PresentAnyValue
)

// FieldRule 描述一个字段从 JSON → 数据库列的映射与更新策略
type FieldRule struct {
	// JsonKey 请求 JSON 中的字段名（例如 "nickName"）
	JsonKey string
	// Column 对应数据库列名（例如 "nick_name"）
	Column string
	// Kind 更新策略
	Kind UpdateKind
	// Transform 对原始值做变换（如加密、类型转换）。返回变换后的值
	Transform func(any) (any, error)
}

// BuildUpdatesFromBody 从原始 body 构建 Updates map
// 1. 将 body 解析成 map
// 2. 调用 BuildUpdates 按规则生成更新字段
func BuildUpdatesFromBody(body []byte, rules []FieldRule) (map[string]any, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("JSON 解析失败: %w", err)
	}
	return BuildUpdates(raw, rules)
}

// BuildUpdates 按规则从 raw 构建可供 GORM Updates 使用的 map
func BuildUpdates(raw map[string]any, rules []FieldRule) (map[string]any, error) {
	updates := make(map[string]any, len(rules))
	for _, r := range rules {
		v, ok := raw[r.JsonKey]
		if !ok {
			// 该字段在请求 JSON 中未出现，不更新
			continue
		}

		// 根据策略判断是否更新
		switch r.Kind {
		case PresentNonEmptyString:
			// 策略：必须是非空字符串才更新
			s, ok := v.(string)
			if !ok || s == "" {
				continue
			}
			v = s
		case PresentAnyValue:
			if v == nil {
				continue
			}
			if s, ok := v.(string); ok && s == "" {
				continue // 空字符串不更新
			}
		default:
			return nil, errors.New("未知的更新策略")
		}

		// 执行自定义转换（如加密、类型转换）
		if r.Transform != nil {
			nv, err := r.Transform(v)
			if err != nil {
				return nil, fmt.Errorf("字段 %s 转换失败: %w", r.JsonKey, err)
			}
			v = nv
		}

		// 加入最终 updates map
		updates[r.Column] = v
	}
	return updates, nil
}

//// -------- 类型转换器 --------

// AsString 确保值是字符串
func AsString(v any) (any, error) {
	s, ok := v.(string)
	if !ok {
		return nil, fmt.Errorf("期望类型 string，实际类型 %T", v)
	}
	return s, nil
}

// AsBool 确保值是布尔类型
func AsBool(v any) (any, error) {
	b, ok := v.(bool)
	if !ok {
		return nil, fmt.Errorf("期望类型 bool，实际类型 %T", v)
	}
	return b, nil
}

// AsInt8
func AsInt(v any) (any, error) {
	switch n := v.(type) {
	case float64:
		return int64(n), nil
	case int:
		return int64(n), nil
	case int64:
		return n, nil
	default:
		return nil, fmt.Errorf("期望数值类型用于 int64，实际类型 %T", v)
	}
}

func AsUint(v any) (any, error) {
	switch n := v.(type) {
	case float64:
		return uint(n), nil
	case int:
		return uint(n), nil
	case uint:
		return n, nil
	default:
		return nil, fmt.Errorf("期望数值类型用于 uint，实际类型 %T", v)
	}
}

func AsTime(v any) (any, error) {
	switch t := v.(type) {
	case string:
		if t == "" {
			return nil, nil // 空字符串就当作不更新
		}
		// 使用 "2006-01-02 15:04:05" 解析
		parsed, err := time.ParseInLocation("2006-01-02 15:04:05", t, time.Local)
		if err != nil {
			return nil, fmt.Errorf("时间解析失败: %w", err)
		}
		return parsed, nil
	case time.Time:
		return t, nil
	default:
		return nil, fmt.Errorf("期望 string/time.Time，实际类型 %T", v)
	}
}

//// -------- 快速创建规则的工厂方法 --------

// StrField 创建一个非空字符串更新规则
func StrField(jsonKey, column string) FieldRule {
	return FieldRule{JsonKey: jsonKey, Column: column, Kind: PresentAnyValue}
}

// StrFieldTransform 创建一个非空字符串更新规则，并带自定义转换函数
func StrFieldTransform(jsonKey, column string, tf func(any) (any, error)) FieldRule {
	return FieldRule{JsonKey: jsonKey, Column: column, Kind: PresentAnyValue, Transform: tf}
}

// BoolField 创建一个布尔字段更新规则
func BoolField(jsonKey, column string) FieldRule {
	return FieldRule{JsonKey: jsonKey, Column: column, Kind: PresentAnyValue, Transform: AsBool}
}

// Int8Field 创建一个 int8 数值字段更新规则
func IntField(jsonKey, column string) FieldRule {
	return FieldRule{JsonKey: jsonKey, Column: column, Kind: PresentAnyValue, Transform: AsInt}
}

func UintField(jsonKey, column string) FieldRule {
	return FieldRule{JsonKey: jsonKey, Column: column, Kind: PresentAnyValue, Transform: AsUint}
}

func TimeField(jsonKey, column string) FieldRule {
	return FieldRule{JsonKey: jsonKey, Column: column, Kind: PresentAnyValue, Transform: AsTime}
}
