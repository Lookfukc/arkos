package seed

import (
	"context"
	"errors"

	"arkos/internal/config"
	"arkos/internal/global"
	"arkos/internal/models/entity"
	sysservice "arkos/internal/services"
	"arkos/pkg/utils"
)

// Bootstrap 启动引导，core.Init 中调用，全程幂等、只补缺不删改
// 内置字典与缓存预热；最后在用户表为空时按 config.user 创建初始账号，带首登强制改密标志
func Bootstrap() error {
	if global.Db == nil {
		return errors.New("db 未初始化")
	}
	ctx := global.Ctx

	// 字典，内置性别/启用状态/学历/登录结果四组，并全部预热 Redis 缓存
	seedDicts(ctx)
	if err := sysservice.DictCacheWarmup(); err != nil {
		global.Log.WithError(err).Warn("[bootstrap] 字典缓存预热失败（首次取值时回源 DB）")
	}

	// 初始账号，用户表为空时按 config.user 创建，must_change_pwd=1 首登强制改密
	return ensureBootstrapUser(ctx)
}

// seedDicts 内置字典，幂等：type 按 dict_type 判重，data 按 dict_type+dict_value 判重
func seedDicts(ctx context.Context) {
	types := []entity.DictType{
		{DictType: "sys_gender", DictName: "用户性别", Remark: "系统内置"},
		{DictType: "sys_enable_status", DictName: "启用状态", Remark: "系统内置"},
		{DictType: "sys_education", DictName: "学历", Remark: "系统内置，员工档案 education 字段取值"},
		{DictType: "sys_login_status", DictName: "登录结果", Remark: "系统内置，登录日志 status 字段取值"},
	}
	for i := range types {
		var cnt int64
		global.Db.WithContext(ctx).Model(&entity.DictType{}).
			Where("dict_type = ? AND is_deleted = 0", types[i].DictType).Count(&cnt)
		if cnt == 0 {
			_ = global.Db.WithContext(ctx).Create(&types[i]).Error
		}
	}

	datas := []entity.DictData{
		{DictType: "sys_gender", DictLabel: "未知", DictValue: "0", Sort: 1},
		{DictType: "sys_gender", DictLabel: "男", DictValue: "1", Sort: 2},
		{DictType: "sys_gender", DictLabel: "女", DictValue: "2", Sort: 3},
		{DictType: "sys_enable_status", DictLabel: "正常", DictValue: "0", Sort: 1, ListClass: "primary"},
		{DictType: "sys_enable_status", DictLabel: "禁用", DictValue: "1", Sort: 2, ListClass: "danger"},

		{DictType: "sys_education", DictLabel: "高中及以下", DictValue: "1", Sort: 1},
		{DictType: "sys_education", DictLabel: "大专", DictValue: "2", Sort: 2},
		{DictType: "sys_education", DictLabel: "本科", DictValue: "3", Sort: 3},
		{DictType: "sys_education", DictLabel: "硕士", DictValue: "4", Sort: 4},
		{DictType: "sys_education", DictLabel: "博士", DictValue: "5", Sort: 5},

		{DictType: "sys_login_status", DictLabel: "成功", DictValue: "0", Sort: 1, ListClass: "success"},
		{DictType: "sys_login_status", DictLabel: "失败", DictValue: "1", Sort: 2, ListClass: "danger"},
	}
	for i := range datas {
		var cnt int64
		global.Db.WithContext(ctx).Model(&entity.DictData{}).
			Where("dict_type = ? AND dict_value = ? AND is_deleted = 0", datas[i].DictType, datas[i].DictValue).Count(&cnt)
		if cnt == 0 {
			_ = global.Db.WithContext(ctx).Create(&datas[i]).Error
		}
	}
}

// ---- 初始账号 ----

func ensureBootstrapUser(ctx context.Context) error {
	cfg := config.Config.User
	userName := cfg.BootstrapUsername
	if userName == "" {
		userName = "admin"
	}
	password := cfg.BootstrapPassword
	if password == "" {
		password = "admin123"
		global.Log.Warn("[bootstrap] 未配置初始账号密码，使用默认 admin123，首次登录后必须修改")
	}
	nickname := cfg.BootstrapNickname
	if nickname == "" {
		nickname = "管理员"
	}

	var cnt int64
	if err := global.Db.WithContext(ctx).Model(&entity.User{}).
		Where("is_deleted = 0").Count(&cnt).Error; err != nil {
		return err
	}
	if cnt > 0 {
		return nil
	}
	hashed, err := utils.GeneratePassWd(password)
	if err != nil {
		return err
	}
	user := &entity.User{
		UserName:      userName,
		Password:      string(hashed),
		NickName:      nickname,
		Enabled:       0,
		MustChangePwd: 1, // 首次登录强制改密，中间件拦截，改密前只能调 改密/登出
		Remark:        "系统引导创建",
	}
	if err := global.Db.WithContext(ctx).Create(user).Error; err != nil {
		return err
	}
	global.Log.Infof("[bootstrap] 初始账号已创建 name=%s（首次登录后请立即修改密码）", userName)
	return nil
}
