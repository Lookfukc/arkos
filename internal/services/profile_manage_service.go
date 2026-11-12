package services

import (
	"context"
	"errors"

	"arkos/internal/models/dto"
	"arkos/internal/models/vo"
	"arkos/pkg/common"

	"gorm.io/gorm"
)

// ProfileManageService 员工档案管理：档案编辑与敏感联系方式
type ProfileManageService struct {
	*UserManageService
}

func NewProfileManageService(userSvc *UserManageService) *ProfileManageService {
	return &ProfileManageService{userSvc}
}

// Page 员工档案分页 复用用户列表拼装 含档案与脱敏联系方式
func (s *ProfileManageService) Page(ctx context.Context, operatorID uint64, q *dto.ProfilePageQueryDTO) (*common.PageVO, error) {
	aq := &dto.UserPageQueryDTO{Keyword: q.Keyword, Status: q.Status}
	aq.PageDTO = q.PageDTO
	return s.UserManageService.Page(ctx, operatorID, aq)
}

// GetByID 员工档案详情 与用户详情同构
func (s *ProfileManageService) GetByID(ctx context.Context, id uint64) (*vo.UserItemVO, error) {
	return s.UserManageService.GetByID(ctx, id)
}

// GetSensitive 解密查看员工完整联系方式 复用用户敏感查询
func (s *ProfileManageService) GetSensitive(ctx context.Context, id uint64) (*vo.UserSensitiveVO, error) {
	return s.UserManageService.GetSensitive(ctx, id)
}

// Update 编辑员工档案域：档案属性与联系方式
func (s *ProfileManageService) Update(ctx context.Context, req *dto.ProfileSaveDTO) error {
	if req.ID == 0 {
		return errors.New("缺少员工ID")
	}
	if _, err := s.userRepo.FirstByID(ctx, req.ID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.New("员工不存在")
		}
		return err
	}
	if err := s.validateSensitiveUnused(ctx, req, req.ID); err != nil {
		return err
	}
	m := map[string]interface{}{
		"real_name": req.RealName, "nick_name": req.NickName,
		"gender": req.Gender, "bio": req.Bio,
		"job_no": req.JobNo, "hire_date": req.HireDate, "birthday": req.Birthday,
		"education": req.Education, "emergency_contact_name": req.EmergencyContactName,
	}
	// 头像走库默认值 表单没填就不动这一列
	if req.Avatar != "" {
		m["avatar"] = req.Avatar
	}
	if err := s.userRepo.UpdateByID(ctx, req.ID, m); err != nil {
		return err
	}
	return s.saveCredentials(ctx, req.ID, req)
}
