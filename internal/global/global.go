package global

import (
	"arkos/pkg/mq"
	"context"

	dypnsapi "github.com/alibabacloud-go/dypnsapi-20170525/v3/client"
	dysms "github.com/alibabacloud-go/dysmsapi-20170525/v3/client"
	"github.com/go-redis/redis/v8"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var (
	Log           *logrus.Logger
	Ctx           = context.Background()
	Db            *gorm.DB
	SMSClient     *dysms.Client
	SmsAuthClient *dypnsapi.Client
	Redis         *redis.Client
	PostgresDb    *gorm.DB
	RabbitMQ      *mq.Client
)
