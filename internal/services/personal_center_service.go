package services

import (
	"context"
	"errors"

	"arkos/internal/global"
	"arkos/internal/models/dto"
	"arkos/internal/models/vo"
	"arkos/internal/repositories"
	"arkos/pkg/common"
	"arkos/pkg/utils"
)

// PersonalCenterService 个人中心服务
type PersonalCenterService struct {
	userRepo        repositories.UserRepository
	credentialsRepo repositories.UserCredentialsRepository
	logRepo         repositories.LogRepository
}

func NewPersonalCenterService(
	userRepo *repositories.UserRepository,
	credentialsRepo *repositories.UserCredentialsRepository,
	logRepo *repositories.LogRepository,
) *PersonalCenterService {
	return &PersonalCenterService{*userRepo, *credentialsRepo, *logRepo}
}

// MyProfile 我的资料
func (s *PersonalCenterService) MyProfile(ctx context.Context, userID uint64) (*vo.UserProfileVO, error) {
	a, err := s.userRepo.FirstByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := &vo.UserProfileVO{
		ID: a.ID, UserName: a.UserName, RealName: a.RealName, NickName: a.NickName,
		Avatar: utils.DerefString(a.Avatar), Gender: a.Gender, Bio: a.Bio,
		MustChangePwd: a.MustChangePwd == 1,
	}

	// 档案列随 user 行带出
	out.JobNo = a.JobNo
	out.HireDate = a.HireDate
	out.Birthday = a.Birthday
	out.Age = ageFromBirthday(a.Birthday)
	if c, cErr := s.credentialsRepo.FirstByUserID(ctx, userID); cErr == nil {
		out.Phone = c.PhoneMask
		out.Email = c.EmailMask
	}
	return out, nil
}

// MySensitive 查看自己的敏感信息完整值
func (s *PersonalCenterService) MySensitive(ctx context.Context, userID uint64) (*vo.UserSensitiveVO, error) {
	a, err := s.userRepo.FirstByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := &vo.UserSensitiveVO{ID: a.ID, UserName: a.UserName, RealName: a.RealName}

	if c, cErr := s.credentialsRepo.FirstByUserID(ctx, userID); cErr == nil {
		if v, dErr := utils.DecryptPhone(c.PhoneEnc); dErr == nil {
			out.Phone = v
		}
		if v, dErr := utils.DecryptEmail(c.EmailEnc); dErr == nil {
			out.Email = v
		}
		if v, dErr := utils.DecryptIDCard(c.IDCardEnc); dErr == nil {
			out.IDCard = v
		}
		if v, dErr := utils.DecryptAddress(c.AddressEnc); dErr == nil {
			out.Address = v
		}
		if v, dErr := utils.DecryptAESGCM(c.EmergencyPhoneEnc); dErr == nil {
			out.EmergencyContactPhone = v
		}
	}
	// 紧急联系人姓名在 user 表档案区 明文
	out.EmergencyContactName = a.EmergencyContactName
	return out, nil
}

// MyLoginLogs 我的登录日志，只查自己，分页返回
func (s *PersonalCenterService) MyLoginLogs(ctx context.Context, userID uint64, q *common.PageDTO) (*common.PageVO, error) {
	q.InitDefaultValue()
	total, list, err := s.logRepo.PageLoginLogByUserID(ctx, userID, q)
	if err != nil {
		return nil, err
	}
	return q.AssemblePageVO(total, list), nil
}

// ChangePassword 修改我的密码，校验旧密码后更新并全端踢下线，需重新登录
// 首登强制改密期间也被中间件放行，是同一个入口
func (s *PersonalCenterService) ChangePassword(ctx context.Context, userID uint64, req *dto.ChangePwdDTO) error {
	user, err := s.userRepo.FirstByID(ctx, userID)
	if err != nil {
		return err
	}
	ok, perr := utils.ValidatePasswd(req.OldPassword, user.Password)
	if perr != nil || !ok {
		return errors.New("原密码错误")
	}
	hashed, err := utils.GeneratePassWd(req.NewPassword)
	if err != nil {
		return err
	}
	if err := s.userRepo.UpdateByID(ctx, userID, map[string]interface{}{
		"password": string(hashed), "must_change_pwd": 0,
	}); err != nil {
		return err
	}
	// 改密成功该用户所有 token 立即失效，重新登录后拿到无强制改密标志的新 token
	if _, err := utils.RevokeUserTokens(utils.SysSubject(userID)); err != nil {
		global.Log.WithError(err).Warnf("[user] 改密后踢下线失败 userId=%d", userID)
	}
	return nil
}
