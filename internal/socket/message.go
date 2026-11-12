package socket

// 通用 WebSocket 消息协议。
// 业务层用 Type 区分消息类型，Data 装载文本/二进制（base64），
// 其它字段按需使用（例如 WebSSH 的 resize）。
type Message struct {
	Type    string `json:"type"`              // 消息类型，由业务定义（如 "subscribe"/"notification"/"chat"）
	Channel string `json:"channel,omitempty"` // 订阅控制帧携带的通道名
	Data    string `json:"data,omitempty"`    // 文本数据或 base64 编码的二进制
	Cols    int    `json:"cols,omitempty"`    // 终端列数（resize 用）
	Rows    int    `json:"rows,omitempty"`    // 终端行数（resize 用）
	Code    int    `json:"code,omitempty"`    // 退出码（exit 用）
	Message string `json:"message,omitempty"` // 错误/提示文本
}

// 通用消息类型常量
const (
	TypePing        = "ping"        // 客户端心跳
	TypePong        = "pong"        // 服务端心跳响应
	TypeExit        = "exit"        // 连接/会话结束
	TypeErr         = "error"       // 错误
	TypeSubscribe   = "subscribe"   // 订阅通道控制帧，channel 字段带通道名
	TypeUnsubscribe = "unsubscribe" // 退订通道控制帧
)

// 内置通道常量，单连接多通道订阅模型，新通道在此登记
const (
	ChannelNotification = "notification" // 系统通知
	ChannelChat         = "chat"         // 聊天消息，业务上线后启用
	ChannelSysNotice    = "sys.notice"   // 系统提醒，公告与审批待办
	ChannelAuditAlert   = "audit.alert"  // 审核告警，新待审内容
)

// 业务层消息类型常量（各业务共享，避免散落多处导致前端协议漂移）
const (
	EventNotification = "notification" // 站内通知：{type:"notification", data: Notification}
	EventUnreadCount  = "unread_count" // 未读数变更：{type:"unread_count", count: 12}
)
