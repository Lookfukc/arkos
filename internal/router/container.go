package router

import (
	"arkos/internal/global"
	repo "arkos/internal/repositories"
	svc "arkos/internal/services"
)

// repoDeps 仓储层依赖集合
type repoDeps struct {
	User            *repo.UserRepository
	UserCredentials *repo.UserCredentialsRepository
	DictType        *repo.DictTypeRepository
	DictData        *repo.DictDataRepository
	Log             *repo.LogRepository
	Attachment      *repo.AttachmentRepository
}

// svcDeps 服务层依赖集合
type svcDeps struct {
	AuthSvc           *svc.AuthService
	UserMngSvc        *svc.UserManageService
	ProfileMngSvc     *svc.ProfileManageService
	DictMngSvc        *svc.DictManageService
	LogSvc            *svc.LogService
	ConsoleSvc        *svc.ConsoleService
	PersonalCenterSvc *svc.PersonalCenterService
	FileSvc           *svc.FileService
}

// newRepos 装配所有 repository
func newRepos() *repoDeps {
	return &repoDeps{
		User:            repo.NewUserRepository(global.Db),
		UserCredentials: repo.NewUserCredentialsRepository(global.Db),
		DictType:        repo.NewDictTypeRepository(global.Db),
		DictData:        repo.NewDictDataRepository(global.Db),
		Log:             repo.NewLogRepository(global.Db),
		Attachment:      repo.NewAttachmentRepository(global.Db),
	}
}

// newServices 根据已装配好的 repo 创建所有 service
func newServices(r *repoDeps) *svcDeps {
	// 用户账号域与员工档案域共享同一份装配
	userMngSvc := svc.NewUserManageService(r.User, r.UserCredentials)
	return &svcDeps{
		AuthSvc:           svc.NewAuthService(r.User),
		UserMngSvc:        userMngSvc,
		ProfileMngSvc:     svc.NewProfileManageService(userMngSvc),
		DictMngSvc:        svc.NewDictManageService(r.DictType, r.DictData),
		LogSvc:            svc.NewLogService(r.Log),
		ConsoleSvc:        svc.NewConsoleService(r.User),
		PersonalCenterSvc: svc.NewPersonalCenterService(r.User, r.UserCredentials, r.Log),
		FileSvc:           svc.NewFileService(r.Attachment),
	}
}

// newDependencies 统一入口：repository → service
func newDependencies() *svcDeps {
	return newServices(newRepos())
}
