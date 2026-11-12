package services

import (
	"errors"
	"time"

	"arkos/internal/global"
	"arkos/internal/models/dto"
	"arkos/internal/models/entity"
	"arkos/internal/models/vo"
	"arkos/internal/repositories"
	"arkos/pkg/common"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// 登录防爆破参数，同一登录名15分钟内失败5次锁定
const (
	loginFailScope = "sys"
	loginMaxFails  = 5
	loginLockTime  = 15 * time.Minute
)

// AuthService 鉴权服务：登录/登出/刷新
// 双 token + 黑名单 + 会话白名单，jwt.secret 签发，subject 形如 sys:<id>
type AuthService struct {
	userRepo repositories.UserRepository
}

func NewAuthService(userRepo *repositories.UserRepository) *AuthService {
	return &AuthService{userRepo: *userRepo}
}

// Login 用户名 + 密码登录
func (s *AuthService) Login(c *gin.Context, req *dto.LoginDTO) (*vo.LoginVO, error) {
	ctx := c.Request.Context()

	// 防爆破，同一登录名15分钟内失败5次锁定
	failKey := utils.LoginFailKey(loginFailScope, req.UserName)
	if utils.IsLoginLocked(failKey, loginMaxFails) {
		RecordLoginLog(c, 0, req.UserName, entity.LoginOpLogin, entity.LoginStatusFail, "失败次数过多被锁定")
		return nil, errors.New("失败次数过多，请15分钟后再试")
	}
	user, err := s.userRepo.FirstByUserName(ctx, req.UserName)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			utils.RecordLoginFail(failKey, loginLockTime)
			RecordLoginLog(c, 0, req.UserName, entity.LoginOpLogin, entity.LoginStatusFail, "账号或密码错误")
			return nil, errors.New("账号或密码错误")
		}
		return nil, err
	}
	ok, perr := utils.ValidatePasswd(req.Password, user.Password)
	if perr != nil || !ok {
		utils.RecordLoginFail(failKey, loginLockTime)
		RecordLoginLog(c, user.ID, req.UserName, entity.LoginOpLogin, entity.LoginStatusFail, "账号或密码错误")
		return nil, errors.New("账号或密码错误")
	}
	if user.Enabled == 1 {
		RecordLoginLog(c, user.ID, req.UserName, entity.LoginOpLogin, entity.LoginStatusFail, "账号已被禁用")
		return nil, errors.New("账号已被禁用")
	}
	utils.ClearLoginFail(failKey)

	subject := utils.SysSubject(user.ID)
	// 强制改密标志写入 token，中间件据此拦截未改密的会话
	mustChange := user.MustChangePwd == 1
	pair, err := utils.CreateTokenPair(subject, utils.WithMustChangePwd(mustChange))
	if err != nil {
		return nil, err
	}

	// 白名单：登记本次登录的 access + refresh 会话
	session := &utils.SessionInfo{
		UserID:   subject,
		UserName: user.UserName,
		LoginAt:  time.Now().Format(time.RFC3339),
		Platform: "user-console",
	}
	if err := utils.StoreSession(pair.AccessToken, session); err != nil {
		return nil, err
	}
	if err := utils.StoreSession(pair.RefreshToken, session); err != nil {
		return nil, err
	}

	global.Log.Infof("登录成功 userId=%d name=%s ip=%s", user.ID, user.UserName, c.ClientIP())
	RecordLoginLog(c, user.ID, user.UserName, entity.LoginOpLogin, entity.LoginStatusSuccess, "")

	loginVO := common.Convert[utils.TokenPair, vo.LoginVO](pair)
	loginVO.MustChangePwd = mustChange
	return loginVO, nil
}

// Logout 登出：拉黑 access + refresh 并删除白名单会话，登出动作记入登录日志
func (s *AuthService) Logout(c *gin.Context, userID uint64, req *dto.LogoutDTO) (bool, error) {
	accessToken := c.GetHeader("Authorization")
	revoked := false

	if accessToken != "" {
		if err := utils.RevokeToken(accessToken); err == nil {
			revoked = true
		}
		_ = utils.DeleteSession(accessToken)
	}
	if req != nil && req.RefreshToken != "" {
		if err := utils.RevokeToken(req.RefreshToken); err == nil {
			revoked = true
		}
		_ = utils.DeleteSession(req.RefreshToken)
	}

	// 登录日志是进出会话流水，登出与登录同表记录
	userName := ""
	if a, err := s.userRepo.FirstByID(c.Request.Context(), userID); err == nil {
		userName = a.UserName
	}
	RecordLoginLog(c, userID, userName, entity.LoginOpLogout, entity.LoginStatusSuccess, "")
	return revoked, nil
}

// Refresh 刷新 token：校验旧 refresh，拉黑 + 删白名单，签发新对
func (s *AuthService) Refresh(c *gin.Context, req *dto.RefreshDTO) (*vo.LoginVO, error) {
	claims, err := utils.DecodeToken(req.RefreshToken, utils.TokenTypeRefresh, true)
	if err != nil {
		return nil, mapTokenError(err)
	}

	// 旧 refresh 立即拉黑 + 删白名单
	if err := utils.RevokeToken(req.RefreshToken); err != nil {
		return nil, err
	}
	_ = utils.DeleteSession(req.RefreshToken)

	// 刷新时携带旧 token 的强制改密标志与会话标识，改密成功会踢下线重登，不会走到这里
	pair, err := utils.CreateTokenPair(claims.Subject, utils.WithMustChangePwd(claims.MustChangePwd), utils.WithSessionState(claims.SessionState))
	if err != nil {
		return nil, err
	}
	session := &utils.SessionInfo{
		UserID:   claims.Subject,
		LoginAt:  time.Now().Format(time.RFC3339),
		Platform: "user-console",
	}
	if err := utils.StoreSession(pair.AccessToken, session); err != nil {
		return nil, err
	}
	if err := utils.StoreSession(pair.RefreshToken, session); err != nil {
		return nil, err
	}

	loginVO := common.Convert[utils.TokenPair, vo.LoginVO](pair)
	loginVO.MustChangePwd = claims.MustChangePwd
	return loginVO, nil
}

// mapTokenError 把 jwt_pro 的内部错误翻译成对用户友好的提示
func mapTokenError(err error) error {
	switch {
	case errors.Is(err, utils.ErrTokenExpired):
		return errors.New("refresh token 已过期，请重新登录")
	case errors.Is(err, utils.ErrTokenRevoked):
		return errors.New("登录状态已失效，请重新登录")
	case errors.Is(err, utils.ErrTokenTypeError):
		return errors.New("token 类型错误")
	default:
		return errors.New("非法令牌")
	}
}
