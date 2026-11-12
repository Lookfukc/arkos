package services

import (
	"context"
	"errors"
	"time"

	"arkos/internal/config"
	"arkos/internal/eventBus"
	"arkos/internal/global"
	"arkos/internal/models/dto"
	"arkos/internal/models/entity"
	"arkos/internal/models/vo"
	"arkos/internal/repositories"
	"arkos/pkg/common"
	"arkos/pkg/utils"

	"gorm.io/gorm"
)

// UserManageService 用户管理，人事档案同表，敏感凭证独立表
type UserManageService struct {
	userRepo        repositories.UserRepository
	credentialsRepo repositories.UserCredentialsRepository
}

func NewUserManageService(
	userRepo *repositories.UserRepository,
	credentialsRepo *repositories.UserCredentialsRepository,
) *UserManageService {
	return &UserManageService{*userRepo, *credentialsRepo}
}

// Page 分页查询，附带档案与脱敏联系方式，返回统一 common.PageVO
func (s *UserManageService) Page(ctx context.Context, _ uint64, q *dto.UserPageQueryDTO) (*common.PageVO, error) {
	q.InitDefaultValue()
	total, list, err := s.userRepo.PageQuery(ctx, q)
	if err != nil {
		return nil, err
	}

	// 凭证按 ID 批量拉，避免逐行查询，档案列随 user 行带出
	userIDs := make([]uint64, 0, len(list))
	for i := range list {
		userIDs = append(userIDs, list[i].ID)
	}
	credentials, _ := s.credentialsRepo.ListByUserIDs(ctx, userIDs)

	items := make([]vo.UserItemVO, 0, len(list))
	for i := range list {
		a := &list[i]
		items = append(items, s.assembleItem(a, credentials[a.ID]))
	}
	return q.AssemblePageVO(total, items), nil
}

// GetByID 用户详情，含档案与脱敏联系方式
func (s *UserManageService) GetByID(ctx context.Context, id uint64) (*vo.UserItemVO, error) {
	a, err := s.userRepo.FirstByID(ctx, id)
	if err != nil {
		return nil, err
	}
	credentials, _ := s.credentialsRepo.FirstByUserID(ctx, id)
	item := s.assembleItem(a, *credentials)
	return &item, nil
}

// GetSensitive 解密返回敏感信息完整值
func (s *UserManageService) GetSensitive(ctx context.Context, id uint64) (*vo.UserSensitiveVO, error) {
	a, err := s.userRepo.FirstByID(ctx, id)
	if err != nil {
		return nil, err
	}
	out := &vo.UserSensitiveVO{ID: a.ID, UserName: a.UserName, RealName: a.RealName}

	c, err := s.credentialsRepo.FirstByUserID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return out, nil
		}
		return nil, err
	}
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
	// 紧急联系人姓名在 user 表档案区，明文存储，无需解密
	out.EmergencyContactName = a.EmergencyContactName
	return out, nil
}

// Create 新增用户账号，建空档案占位
// 档案与联系方式由员工档案域补充，返回新账号 ID
func (s *UserManageService) Create(ctx context.Context, req *dto.UserSaveDTO) (uint64, error) {
	if req.Password == "" {
		return 0, errors.New("新增用户必须设置密码")
	}
	if _, err := s.userRepo.FirstByUserName(ctx, req.UserName); err == nil {
		return 0, errors.New("登录名已存在")
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, err
	}

	hashed, err := utils.GeneratePassWd(req.Password)
	if err != nil {
		return 0, err
	}
	user := &entity.User{
		UserName: req.UserName, Password: string(hashed),
		NickName: req.NickName, Enabled: 0,
		MustChangePwd: 1, // 密码由他人代设，首次登录强制本人改密
		Remark:        req.Remark,
	}
	if err := s.userRepo.Create(ctx, user); err != nil {
		return 0, err
	}
	return user.ID, nil
}

// Update 编辑用户账号域：昵称、备注
// 姓名与档案联系方式归员工档案域
func (s *UserManageService) Update(ctx context.Context, req *dto.UserSaveDTO) error {
	if req.ID == 0 {
		return errors.New("缺少用户ID")
	}
	if _, err := s.userRepo.FirstByID(ctx, req.ID); err != nil {
		return err
	}
	m := map[string]interface{}{
		"nick_name": req.NickName, "remark": req.Remark,
	}
	return s.userRepo.UpdateByID(ctx, req.ID, m)
}

// Delete 删除用户，引导账号与本人不可删，档案与凭证跟随软删
func (s *UserManageService) Delete(ctx context.Context, operatorID, id uint64) error {
	if operatorID == id {
		return errors.New("不能删除自己")
	}
	a, err := s.userRepo.FirstByID(ctx, id)
	if err != nil {
		return err
	}
	if a.UserName == bootstrapUserName() {
		return errors.New("内置初始账号不可删除")
	}
	if err := s.userRepo.DeleteByID(ctx, id); err != nil {
		return err
	}
	// 档案列随 user 行软删 凭证跟随清理
	_ = global.Db.WithContext(ctx).Model(&entity.UserCredential{}).
		Where("user_id = ? AND is_deleted = 0", id).Update("is_deleted", 1).Error
	// 事件模式：投递 7 天延迟硬删消息，物理行清理走 listener，MQ 不可用时靠兜底扫描
	if err := eventBus.PublishUserDelete(id); err != nil {
		global.Log.WithError(err).Warnf("[user] 投递删除事件失败，由兜底扫描接管 userId=%d", id)
	}
	return nil
}

// ResetPassword 重置密码并踢下线，置强制改密标志，对方下次登录须改密
func (s *UserManageService) ResetPassword(ctx context.Context, id uint64, password string) error {
	hashed, err := utils.GeneratePassWd(password)
	if err != nil {
		return err
	}
	if err := s.userRepo.UpdateByID(ctx, id, map[string]interface{}{
		"password": string(hashed), "must_change_pwd": 1,
	}); err != nil {
		return err
	}
	if _, err := utils.RevokeUserTokens(utils.SysSubject(id)); err != nil {
		global.Log.WithError(err).Warnf("[user] 重置密码后踢下线失败 userId=%d", id)
	}
	return nil
}

// UpdateStatus 启用/禁用，禁用即踢下线
func (s *UserManageService) UpdateStatus(ctx context.Context, id uint64, enabled int8) error {
	a, err := s.userRepo.FirstByID(ctx, id)
	if err != nil {
		return err
	}
	if a.UserName == bootstrapUserName() {
		return errors.New("内置初始账号不可禁用")
	}
	if err := s.userRepo.UpdateStatus(ctx, id, enabled); err != nil {
		return err
	}
	if enabled == 1 {
		if _, err := utils.RevokeUserTokens(utils.SysSubject(id)); err != nil {
			global.Log.WithError(err).Warnf("[user] 禁用后踢下线失败 userId=%d", id)
		}
	}
	return nil
}

// assembleItem 组装列表项，档案列在 user 行内，凭证缺失给零值不报错
func (s *UserManageService) assembleItem(a *entity.User, credentials entity.UserCredential) vo.UserItemVO {
	return vo.UserItemVO{
		ID: a.ID, UserName: a.UserName, RealName: a.RealName, NickName: a.NickName,
		Avatar: utils.DerefString(a.Avatar), Gender: a.Gender, Bio: a.Bio,
		Age:   ageFromBirthday(a.Birthday),
		JobNo: a.JobNo, HireDate: a.HireDate,
		Birthday: a.Birthday, Education: a.Education,
		Phone:                 credentials.PhoneMask,
		Email:                 credentials.EmailMask,
		IDCard:                credentials.IDCardMask,
		Address:               credentials.AddressMask,
		EmergencyContactName:  a.EmergencyContactName,
		EmergencyContactPhone: credentials.EmergencyPhoneMask,
		Enabled:               a.Enabled, Remark: a.Remark,
		CreateTime: a.CreatedAt.String(),
	}
}

// ageFromBirthday 由生日计算年龄，未填或格式错返回 0
func ageFromBirthday(birthday string) int {
	if birthday == "" {
		return 0
	}
	birth, err := time.ParseInLocation("2006-01-02", birthday, time.Local)
	if err != nil {
		return 0
	}
	now := time.Now()
	age := now.Year() - birth.Year()
	// 生日未到减一岁
	if now.Month() < birth.Month() || (now.Month() == birth.Month() && now.Day() < birth.Day()) {
		age--
	}
	if age < 0 {
		return 0
	}
	return age
}

// saveCredentials 保存敏感凭证，新增建档、编辑只更新非空字段
func (s *UserManageService) saveCredentials(ctx context.Context, userID uint64, req *dto.ProfileSaveDTO) error {
	if hasNoSensitive(req) {
		return nil
	}

	encPhone, err := utils.EncryptPhone(req.Phone)
	if err != nil {
		return err
	}
	encEmail, err := utils.EncryptEmail(req.Email)
	if err != nil {
		return err
	}
	encIDCard, err := utils.EncryptIDCard(req.IDCard)
	if err != nil {
		return err
	}
	encAddress, err := utils.EncryptAddress(req.Address)
	if err != nil {
		return err
	}
	encEmergency, err := utils.EncryptPhone(req.EmergencyContactPhone)
	if err != nil {
		return err
	}

	existing, err := s.credentialsRepo.FirstByUserID(ctx, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c := &entity.UserCredential{
				UserID:   userID,
				PhoneEnc: encPhone, PhoneHash: utils.HmacPhone(req.Phone), PhoneMask: utils.MaskPhone(req.Phone),
				EmailEnc: encEmail, EmailHash: utils.HmacEmail(req.Email), EmailMask: utils.MaskEmail(req.Email),
				IDCardEnc: encIDCard, IDCardHash: utils.HmacIDCard(req.IDCard), IDCardMask: utils.MaskIDCard(req.IDCard),
				AddressEnc: encAddress, AddressMask: utils.MaskAddress(req.Address),
				EmergencyPhoneEnc: encEmergency, EmergencyPhoneMask: utils.MaskPhone(req.EmergencyContactPhone),
			}
			return s.credentialsRepo.Create(ctx, c)
		}
		return err
	}
	// 编辑：仅覆盖提交的非空字段，留空表示不修改
	// 提交值等于当前脱敏回显值同样视为未修改，防止前端把脱敏值回填后保存污染凭证
	m := map[string]interface{}{}
	if req.Phone != "" && req.Phone != existing.PhoneMask {
		m["phone_enc"], m["phone_hash"], m["phone_mask"] = encPhone, utils.HmacPhone(req.Phone), utils.MaskPhone(req.Phone)
	}
	if req.Email != "" && req.Email != existing.EmailMask {
		m["email_enc"], m["email_hash"], m["email_mask"] = encEmail, utils.HmacEmail(req.Email), utils.MaskEmail(req.Email)
	}
	if req.IDCard != "" && req.IDCard != existing.IDCardMask {
		m["id_card_enc"], m["id_card_hash"], m["id_card_mask"] = encIDCard, utils.HmacIDCard(req.IDCard), utils.MaskIDCard(req.IDCard)
	}
	if req.Address != "" && req.Address != existing.AddressMask {
		m["address_enc"], m["address_mask"] = encAddress, utils.MaskAddress(req.Address)
	}
	if req.EmergencyContactPhone != "" && req.EmergencyContactPhone != existing.EmergencyPhoneMask {
		m["emergency_phone_enc"], m["emergency_phone_mask"] = encEmergency, utils.MaskPhone(req.EmergencyContactPhone)
	}
	if len(m) == 0 {
		return nil
	}
	return s.credentialsRepo.UpdateByUserID(ctx, userID, m)
}

// hasNoSensitive 五个敏感字段全部为空
func hasNoSensitive(req *dto.ProfileSaveDTO) bool {
	return req.Phone == "" && req.Email == "" && req.IDCard == "" && req.Address == "" && req.EmergencyContactPhone == ""
}

// validateSensitiveUnused 敏感字段查重，一个手机号/邮箱/身份证只能对应一个用户
func (s *UserManageService) validateSensitiveUnused(ctx context.Context, req *dto.ProfileSaveDTO, excludeUserID uint64) error {
	if req.Phone != "" {
		if used, err := s.credentialsRepo.ExistsByPhoneHash(ctx, utils.HmacPhone(req.Phone), excludeUserID); err != nil {
			return err
		} else if used {
			return errors.New("手机号已被其他用户使用")
		}
	}
	if req.Email != "" {
		if used, err := s.credentialsRepo.ExistsByEmailHash(ctx, utils.HmacEmail(req.Email), excludeUserID); err != nil {
			return err
		} else if used {
			return errors.New("邮箱已被其他用户使用")
		}
	}
	if req.IDCard != "" {
		if used, err := s.credentialsRepo.ExistsByIDCardHash(ctx, utils.HmacIDCard(req.IDCard), excludeUserID); err != nil {
			return err
		} else if used {
			return errors.New("身份证已建过档")
		}
	}
	return nil
}

func bootstrapUserName() string {
	if u := config.Config.User.BootstrapUsername; u != "" {
		return u
	}
	return "admin"
}
