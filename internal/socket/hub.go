package socket

import (
	"encoding/json"
	"fmt"
	"strconv"
	"sync"

	"arkos/internal/global"
)

// =========================================================
// 通用 Hub：主体用 subject 命名空间隔离
// subject 形如 user:123，与 JWT 的 subject 同构
// =========================================================

// 端常量，ws handler 构造时定型，禁止从客户端传参判定
const SideSys = "user"

// SubjectSys 用户主体
func SubjectSys(userID uint64) string {
	return fmt.Sprintf("%s:%d", SideSys, userID)
}

// ParseSubject 主体字符串解析回端与 ID，格式非法返回空端
func ParseSubject(subject string) (side string, id uint64) {
	for i, r := range subject {
		if r != ':' {
			continue
		}
		v, err := strconv.ParseUint(subject[i+1:], 10, 64)
		if err != nil {
			return "", 0
		}
		return subject[:i], v
	}
	return "", 0
}

// UserHub 按 subject 维护 WebSocket 连接的中央管理器，进程级单例管两端
//
// 使用：
//
//	hub := GetGlobalUserHub()
//	hub.Register(socket.SubjectSys(uid), conn)
//	defer hub.Unregister(conn)
//	hub.SendToSubject(SubjectSys(uid), channel, payload)
type UserHub struct {
	mu    sync.RWMutex
	conns map[string]map[*Connection]struct{} // subject → conn set
}

// globalUserHub 进程级单例
var globalUserHub = NewUserHub()

// GetGlobalUserHub 获取全局 UserHub 实例
func GetGlobalUserHub() *UserHub { return globalUserHub }

// NewUserHub 构造独立 hub（单测用）
func NewUserHub() *UserHub {
	return &UserHub{conns: make(map[string]map[*Connection]struct{})}
}

// Register 把连接挂到指定 subject 下
// 同一 subject 可多次注册（多设备），同一连接重复注册幂等
func (h *UserHub) Register(subject string, conn *Connection) {
	if conn == nil || subject == "" {
		return
	}
	// 在 Connection meta 里记 subject，Unregister 时不依赖调用方传参
	conn.SetMeta(metaKeySubject, subject)

	h.mu.Lock()
	defer h.mu.Unlock()
	set, ok := h.conns[subject]
	if !ok {
		set = make(map[*Connection]struct{})
		h.conns[subject] = set
	}
	set[conn] = struct{}{}
	global.Log.Debugf("[ws.hub] register subject=%s connID=%s (total=%d)", subject, conn.ID(), len(set))
}

// Unregister 从 hub 移除连接
func (h *UserHub) Unregister(conn *Connection) {
	if conn == nil {
		return
	}
	sub, ok := conn.GetMeta(metaKeySubject)
	if !ok {
		return
	}
	subject, _ := sub.(string)

	h.mu.Lock()
	defer h.mu.Unlock()
	set, ok := h.conns[subject]
	if !ok {
		return
	}
	delete(set, conn)
	if len(set) == 0 {
		delete(h.conns, subject)
	}
	global.Log.Debugf("[ws.hub] unregister subject=%s connID=%s", subject, conn.ID())
}

// SendToSubject 向指定主体的所有在线设备推送 JSON 帧
// 推送失败或队列满的连接会被清理并关闭
func (h *UserHub) SendToSubject(subject string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		global.Log.Warnf("[ws.hub] JSON 序列化失败 subject=%s: %v", subject, err)
		return
	}
	h.mu.RLock()
	set := h.conns[subject]
	snapshot := make([]*Connection, 0, len(set))
	for c := range set {
		snapshot = append(snapshot, c)
	}
	h.mu.RUnlock()

	for _, c := range snapshot {
		if err := c.Send(data); err != nil {
			global.Log.Warnf("[ws.hub] send 失败 subject=%s connID=%s: %v", subject, c.ID(), err)
			h.Unregister(c)
			_ = c.Close()
		}
	}
}

// SendToSubjectChannel 向指定主体已订阅该通道的连接推送 JSON 帧
func (h *UserHub) SendToSubjectChannel(subject, channel string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for conn := range h.conns[subject] {
		if conn.Subscribed(channel) {
			_ = conn.Send(data)
		}
	}
}

// SendToChannel 向所有订阅了该通道的在线连接推送 JSON 帧
// 通道名按业务语义命名区分受众，如 notification 是通知、sys.notice 是系统提醒
func (h *UserHub) SendToChannel(channel string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, conns := range h.conns {
		for conn := range conns {
			if conn.Subscribed(channel) {
				_ = conn.Send(data)
			}
		}
	}
}

// SubjectOnline 指定主体是否至少有一端在线
func (h *UserHub) SubjectOnline(subject string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	set, ok := h.conns[subject]
	return ok && len(set) > 0
}

// OnlineCount 全 hub 当前总连接数
func (h *UserHub) OnlineCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for _, set := range h.conns {
		n += len(set)
	}
	return n
}

// metaKeySubject Connection.SetMeta 使用的 key
const metaKeySubject = "__hub_subject__"

// Subscribe 记录连接的通道订阅，subscribe 控制帧处理时调用
func (h *UserHub) Subscribe(conn *Connection, channel string) {
	if conn == nil || channel == "" {
		return
	}
	conn.SubscribeChannel(channel)
}

// Unsubscribe 取消连接的通道订阅
func (h *UserHub) Unsubscribe(conn *Connection, channel string) {
	if conn == nil {
		return
	}
	conn.UnsubscribeChannel(channel)
}
