package socket

import (
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// DefaultUpgrader 全局 WebSocket 升级器。
// CheckOrigin 暂时全放行，部署前应改为白名单。
var DefaultUpgrader = &websocket.Upgrader{
	ReadBufferSize:   8192,
	WriteBufferSize:  8192,
	HandshakeTimeout: 10 * time.Second,
	//开发期允许所有来源；正式环境应改为白名单
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}
