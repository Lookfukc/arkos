package core

import (
	"arkos/pkg/utils"
	"context"
	"reflect"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

var snowflakeModelType = reflect.TypeOf((*utils.SnowflakeModel)(nil)).Elem()

// RegisterSnowflakeCallback 注册 GORM Create 回调：
// 仅对实现了 utils.SnowflakeModel 的表，在数值主键为 0 时填入雪花 ID。
// 仍用 autoIncrement 的旧表不实现该接口，不受影响。
func RegisterSnowflakeCallback(db *gorm.DB) {
	if db == nil {
		return
	}
	db.Callback().Create().Before("gorm:create").
		Register("memory_record:snowflake_id", fillSnowflakeID)
}

func fillSnowflakeID(tx *gorm.DB) {
	st := tx.Statement
	if st == nil || st.Schema == nil {
		return
	}
	if !st.Schema.ModelType.Implements(snowflakeModelType) {
		return // 非雪花模型，跳过
	}
	pf := st.Schema.PrioritizedPrimaryField
	if pf == nil || (pf.DataType != schema.Int && pf.DataType != schema.Uint) {
		return
	}

	rv := st.ReflectValue
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		for i := 0; i < rv.Len(); i++ {
			fillOne(pf, st.Context, rv.Index(i))
		}
	case reflect.Struct:
		fillOne(pf, st.Context, rv)
	}
}

func fillOne(pf *schema.Field, ctx context.Context, rv reflect.Value) {
	_, zero := pf.ValueOf(ctx, rv)
	if !zero {
		return
	}
	switch pf.DataType {
	case schema.Uint:
		_ = pf.Set(ctx, rv, utils.NextID())
	case schema.Int:
		_ = pf.Set(ctx, rv, int64(utils.NextID()))
	}
}

func isZeroNumeric(v interface{}) bool {
	switch x := v.(type) {
	case uint64:
		return x == 0
	case uint:
		return x == 0
	case int64:
		return x == 0
	case int:
		return x == 0
	default:
		return false // 非数值类型不覆盖，避免误写
	}
}
