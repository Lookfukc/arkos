package services

import (
	"context"

	"arkos/internal/global"
	"arkos/internal/models/dto"
	"arkos/internal/models/entity"
	"arkos/internal/repositories"
	"arkos/pkg/common"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

// LogService 登录日志与操作日志查询
// 写入不走本服务：登录日志在登录成功与失败时由鉴权服务落库，操作日志由 OperationLog 中间件落库
type LogService struct {
	logRepo repositories.LogRepository
}

func NewLogService(logRepo *repositories.LogRepository) *LogService {
	return &LogService{*logRepo}
}

// PageLoginLog 分页查询登录日志
func (s *LogService) PageLoginLog(ctx context.Context, q *dto.LogPageQueryDTO) (*common.PageVO, error) {
	q.InitDefaultValue()
	total, list, err := s.logRepo.PageLoginLog(ctx, q)
	if err != nil {
		return nil, err
	}
	return q.AssemblePageVO(total, list), nil
}

// DeleteLoginLog 删除单条登录日志
func (s *LogService) DeleteLoginLog(ctx context.Context, id uint64) error {
	return s.logRepo.DeleteLoginLogByID(ctx, id)
}

// PageOperationLog 分页查询操作日志
func (s *LogService) PageOperationLog(ctx context.Context, q *dto.LogPageQueryDTO) (*common.PageVO, error) {
	q.InitDefaultValue()
	total, list, err := s.logRepo.PageOperationLog(ctx, q)
	if err != nil {
		return nil, err
	}
	return q.AssemblePageVO(total, list), nil
}

// DeleteOperationLog 删除单条操作日志
func (s *LogService) DeleteOperationLog(ctx context.Context, id uint64) error {
	return s.logRepo.DeleteOperationLogByID(ctx, id)
}

// RecordLoginLog 记录登录日志，异步执行不阻塞响应
// operation 填动作文本 登录 或 登出，登录日志是进出会话流水
func RecordLoginLog(c *gin.Context, userID uint64, userName, operation string, status int8, errMsg string) {
	ua := c.GetHeader("User-Agent")
	ip := c.ClientIP()
	browser, platform := utils.ParseUserAgent(ua)
	if len(errMsg) > 255 {
		errMsg = errMsg[:255]
	}
	// 请求状态按成败记 成功 200 失败 500
	requestStatus := 200
	if status == entity.LoginStatusFail {
		requestStatus = 500
	}
	log := &entity.LoginLog{
		UserID: userID, UserName: userName,
		SourceType:    loginSourceType,
		IP:            ip,
		LoginLocation: utils.GetIpLocation(ip),
		DeviceName:    utils.DeviceTypeFromUA(ua),
		Browser:       browser, Platform: platform,
		Operation: operation, RequestStatus: requestStatus,
		Status: status, ErrorMsg: errMsg,
	}
	go func() {
		if err := global.Db.WithContext(global.Ctx).Create(log).Error; err != nil {
			global.Log.WithError(err).Warn("[user] 登录日志写入失败")
		}
	}()
}

// loginSourceType 目前唯一登录来源是网页后台
const loginSourceType = "sys-web"
