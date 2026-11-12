package initializer

import (
	"arkos/internal/config"
	"arkos/internal/global"
	entity "arkos/internal/models/entity"
	"fmt"
	"log"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var Db *gorm.DB

func MysqlInit() error {
	var err error
	var dbConfig = config.Config.Mysql

	// 先连接到 MySQL 服务器（不指定数据库）
	serverURL := fmt.Sprintf("%s:%s@tcp(%s:%d)/?charset=%s&parseTime=True&loc=Local",
		dbConfig.Username, dbConfig.Password, dbConfig.Host, dbConfig.Port, dbConfig.Charset)

	Db, err = gorm.Open(mysql.Open(serverURL), &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Info),
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return fmt.Errorf("连接 MySQL 服务器失败: %w", err)
	}
	if Db.Error != nil {
		return fmt.Errorf("MySQL 服务器连接错误: %w", Db.Error)
	}

	// 检查并创建数据库（如果不存在）
	createDBSQL := fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s` CHARACTER SET %s COLLATE utf8mb4_unicode_ci",
		dbConfig.Db, dbConfig.Charset)
	if err := Db.Exec(createDBSQL).Error; err != nil {
		return fmt.Errorf("创建数据库失败: %w", err)
	}
	fmt.Printf("数据库 %s 已创建\n", dbConfig.Db)

	// 关闭服务器连接
	sqlDB, err := Db.DB()
	if err != nil {
		return fmt.Errorf("获取 DB 实例失败: %w", err)
	}
	sqlDB.Close()

	// 连接到具体数据库
	dbURL := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=%s&parseTime=True&loc=Local",
		dbConfig.Username, dbConfig.Password, dbConfig.Host, dbConfig.Port, dbConfig.Db, dbConfig.Charset)

	Db, err = gorm.Open(mysql.Open(dbURL), &gorm.Config{
		Logger:                                   logger.Default.LogMode(logger.Info),
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return fmt.Errorf("连接 MySQL 数据库失败: %w", err)
	}
	if Db.Error != nil {
		return fmt.Errorf("MySQL 数据库连接错误: %w", Db.Error)
	}
	sqlDB, err = Db.DB()
	if err != nil {
		return fmt.Errorf("获取 MySQL DB 实例失败: %w", err)
	}
	sqlDB.SetMaxIdleConns(config.Config.Mysql.MaxIdle)
	sqlDB.SetMaxOpenConns(config.Config.Mysql.MaxOpen)
	// 测试连接
	if err := sqlDB.Ping(); err != nil {
		return fmt.Errorf("ping MySQL 失败: %w", err)
	}
	global.Db = Db
	global.Log.Debug("MySQL 连接成功...")
	// 自动迁移，确保表存在
	err = Db.AutoMigrate(
		// 用户与敏感凭证
		&entity.User{},
		&entity.UserCredential{},
		// 字典
		&entity.DictType{},
		&entity.DictData{},
		// 日志
		&entity.LoginLog{},
		&entity.OperationLog{},
		// 附件登记
		&entity.Attachment{},
	)
	if err != nil {
		log.Fatalf("数据库迁移失败: %v", err)
	} else {
		log.Println("数据库迁移成功")
	}
	return nil
}
