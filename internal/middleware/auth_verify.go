package middleware

import (
	"arkos/pkg/result"
	"arkos/pkg/utils"
	"errors"

	"github.com/gin-gonic/gin"
)

// AuthVerifyToken 登录鉴权中间件。
// 校验 access token（黑名单/版本号/会话白名单），
// 校验通过后写入 userID。
func AuthVerifyToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := c.GetHeader("Authorization")
		if token == "" {
			token = c.Query("token")
		}
		if token == "" {
			result.FailNOTOKENMessage("token 为空！", c)
			c.Abort()
			return
		}

		// 解析并校验 access token，内部自动 stripBearer、查黑名单、比对 version
		claims, err := utils.DecodeToken(token, utils.TokenTypeAccess, true)
		if err != nil {
			switch {
			case errors.Is(err, utils.ErrTokenExpired):
				result.FailNOTOKENMessage("token 已过期，请重新登录！", c)
			case errors.Is(err, utils.ErrTokenRevoked):
				result.FailNOTOKENMessage("登录状态已失效，请重新登录！", c)
			case errors.Is(err, utils.ErrTokenTypeError):
				result.FailNOTOKENMessage("token 类型错误！", c)
			default:
				result.FailNOTOKENMessage("非法令牌！", c)
			}
			c.Abort()
			return
		}

		// subject 形如 sys:<id>，解析回用户 ID
		userID, parseErr := utils.ParseSysSubject(claims.Subject)
		if parseErr != nil {
			result.FailNOTOKENMessage("非法令牌！", c)
			c.Abort()
			return
		}

		c.Set("userID", userID)

		// 强制改密：must_change_pwd 未清除前，只放行 改密/登出，其余接口一律 403
		if claims.MustChangePwd {
			path := c.FullPath()
			allowed := (c.Request.Method == "PUT" && path == "/api/v1/auth/password") ||
				(c.Request.Method == "POST" && path == "/api/v1/auth/logout")
			if !allowed {
				result.FailForbidden("首次登录或密码已被重置，请先修改密码", c)
				c.Abort()
				return
			}
		}
		c.Next()
	}
}
