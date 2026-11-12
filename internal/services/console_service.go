package services

import (
	"context"

	"arkos/internal/models/vo"
	"arkos/internal/repositories"
	"arkos/pkg/utils"
)

// ConsoleService 前端契约服务
// GetInfo 返回当前用户信息；无权限模板不返回角色/权限标识，固定空列表
type ConsoleService struct {
	userRepo repositories.UserRepository
}

func NewConsoleService(userRepo *repositories.UserRepository) *ConsoleService {
	return &ConsoleService{*userRepo}
}

// GetInfo 当前用户信息，前端初始化用
func (s *ConsoleService) GetInfo(ctx context.Context, userID uint64) (*vo.GetInfoVO, error) {
	a, err := s.userRepo.FirstByID(ctx, userID)
	if err != nil {
		return nil, err
	}

	return &vo.GetInfoVO{
		ID: a.ID, UserName: a.UserName, NickName: a.NickName,
		Avatar: utils.DerefString(a.Avatar), Gender: a.Gender, Bio: a.Bio,
		MustChangePwd: a.MustChangePwd == 1,
		Roles:         []string{}, Permissions: []string{},
	}, nil
}
