package handler

import (
	"encoding/json"
	"net/http"
	"time"

	"arkos/internal/global"
	"arkos/internal/services"
	"arkos/internal/socket"
	"arkos/pkg/utils"

	"github.com/gin-gonic/gin"
)

// WSHandler WebSocket 接入，挂 /api/v1/ws，解 access token
type WSHandler struct {
}

// NewWSHandler 构造 WS 接入处理器
func NewWSHandler() *WSHandler {
	return &WSHandler{}
}

// Handle WS 升级与连接生命周期
// @Summary WebSocket 接入，token 鉴权，连接即记在线，subscribe 帧订阅通道
// @Tags WebSocket
// @Param token query string true "access token"
// @Success 101 {string} string "switching protocols"
// @Router /ws [get]
func (h *WSHandler) Handle(c *gin.Context) {
	subject, ok := h.authenticate(c)
	if !ok {
		return
	}

	wsConn, upErr := socket.DefaultUpgrader.Upgrade(c.Writer, c.Request, nil)
	if upErr != nil {
		global.Log.WithError(upErr).Warn("[ws] 连接升级失败")
		return
	}

	// 连接 ID 与 subject 同构，形如 user:123:随机串，支持同主体多设备
	connID := subject + ":" + utils.GenerateRandomToken(8)
	conn := socket.NewConnection(wsConn, connID)
	socket.GetGlobalUserHub().Register(subject, conn)

	// 在线统计，连接事件写入 Redis，峰值由采样协程刷新
	tracker := services.GetOnlineTracker()
	tracker.OnConnect(connID)

	go func() {
		<-conn.Start()
		socket.GetGlobalUserHub().Unregister(conn)
		tracker.OnDisconnect(connID)
	}()

	// 读循环只处理订阅控制帧，业务消息帧由对应业务的处理器接管
	// 读侧最先感知客户端断开，出错立刻 Close 触发 closeCh，Unregister 毫秒级执行
	go func() {
		for {
			_, data, rErr := conn.ReadMessage()
			if rErr != nil {
				_ = conn.Close()
				return
			}
			var msg socket.Message
			if jErr := json.Unmarshal(data, &msg); jErr != nil {
				continue
			}
			switch msg.Type {
			case socket.TypeSubscribe:
				socket.GetGlobalUserHub().Subscribe(conn, msg.Channel)
				_ = conn.SendJSON(gin.H{"type": "subscribed", "channel": msg.Channel})
			case socket.TypeUnsubscribe:
				socket.GetGlobalUserHub().Unsubscribe(conn, msg.Channel)
				_ = conn.SendJSON(gin.H{"type": "unsubscribed", "channel": msg.Channel})
			}
		}
	}()

	// 连接建立即推送欢迎帧，客户端据此确认通道就绪
	_ = conn.SendJSON(gin.H{
		"type": "connected", "connId": connID, "ts": time.Now().Unix(),
	})
}

// authenticate 解 token 并构造 subject，失败时已写入 401 响应
func (h *WSHandler) authenticate(c *gin.Context) (string, bool) {
	token := c.Query("token")
	if token == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"code": 401, "msg": "token 为空"})
		return "", false
	}

	claims, err := utils.DecodeToken(token, utils.TokenTypeAccess, true)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"code": 401, "msg": "非法令牌"})
		return "", false
	}
	uid, pErr := utils.ParseSysSubject(claims.Subject)
	if pErr != nil || uid == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"code": 401, "msg": "非法令牌"})
		return "", false
	}
	return socket.SubjectSys(uid), true
}
