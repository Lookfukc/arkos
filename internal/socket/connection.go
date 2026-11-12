package socket

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// 常量
const (
	// 默认写超时，每次 WriteMessage 前会 SetWriteDeadline
	DefaultWriteTimeout = 10 * time.Second
	// PING 间隔
	PingInterval = 30 * time.Second
	// 读超时：超过这个时间没有任何消息（含 PONG）就断开
	PongWait = 60 * time.Second

	sendQueueSize = 256
)

// ErrSendQueueFull 发送队列满（客户端消费过慢）
var ErrSendQueueFull = errors.New("socket: send queue full")

// Connection 对单个 WS 连接的封装。
type Connection struct {
	conn *websocket.Conn
	id   string

	send    chan []byte // 发送队列（文本帧）
	sendBin chan []byte // 发送队列（二进制帧）
	closeCh chan struct{}
	once    sync.Once

	metaMu sync.RWMutex
	meta   map[string]any // 业务层挂载的元数据

	chMu     sync.RWMutex
	channels map[string]struct{} // 已订阅通道集合

	closeErr error
}

// NewConnection 创建一个新连接。id 由调用方生成
func NewConnection(conn *websocket.Conn, id string) *Connection {
	return &Connection{
		conn:     conn,
		id:       id,
		send:     make(chan []byte, sendQueueSize),
		sendBin:  make(chan []byte, sendQueueSize),
		closeCh:  make(chan struct{}),
		meta:     make(map[string]any),
		channels: make(map[string]struct{}),
	}
}

// SubscribeChannel 订阅通道，幂等
func (c *Connection) SubscribeChannel(channel string) {
	if channel == "" {
		return
	}
	c.chMu.Lock()
	c.channels[channel] = struct{}{}
	c.chMu.Unlock()
}

// UnsubscribeChannel 退订通道，幂等
func (c *Connection) UnsubscribeChannel(channel string) {
	c.chMu.Lock()
	delete(c.channels, channel)
	c.chMu.Unlock()
}

// Subscribed 是否已订阅该通道
func (c *Connection) Subscribed(channel string) bool {
	c.chMu.RLock()
	defer c.chMu.RUnlock()
	_, ok := c.channels[channel]
	return ok
}

// ID 返回连接 ID
func (c *Connection) ID() string { return c.id }

// Start 启动写循环和心跳。必须在读取循环之前调用
func (c *Connection) Start() <-chan struct{} {
	// 初始化 pong 读超时
	_ = c.conn.SetReadDeadline(time.Now().Add(PongWait))
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(PongWait))
		return nil
	})

	go c.writePump()
	return c.closeCh
}

// writePump 串行消费 send/sendBin 队列并写到 WS
// closeCh 的关闭由 Close() 的 once 统一负责，这里不重复 close
func (c *Connection) writePump() {
	ticker := time.NewTicker(PingInterval)
	defer func() {
		ticker.Stop()
		_ = c.Close()
	}()

	for {
		select {
		case payload, ok := <-c.send:
			if !ok {
				// channel 被 Close() 关闭
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(DefaultWriteTimeout))
			if err := c.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
				c.closeErr = err
				return
			}
		case payload, ok := <-c.sendBin:
			if !ok {
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(DefaultWriteTimeout))
			if err := c.conn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
				c.closeErr = err
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(DefaultWriteTimeout))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				c.closeErr = err
				return
			}
		}
	}
}

// Send 入队一个文本帧。队列满时返回 ErrSendQueueFull。
func (c *Connection) Send(payload []byte) error {
	select {
	case c.send <- payload:
		return nil
	case <-c.closeCh:
		return errors.New("socket: connection closed")
	default:
		return ErrSendQueueFull
	}
}

// SendJSON 发送 JSON 编码的文本帧
func (c *Connection) SendJSON(v any) error {
	buf, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Send(buf)
}

// SendBinary 入队二进制帧
func (c *Connection) SendBinary(payload []byte) error {
	select {
	case c.sendBin <- payload:
		return nil
	case <-c.closeCh:
		return errors.New("socket: connection closed")
	default:
		return ErrSendQueueFull
	}
}

// ReadMessage 读一帧
func (c *Connection) ReadMessage() (int, []byte, error) {
	return c.conn.ReadMessage()
}

// RawConn 返回底层 *socket.Conn，业务层可临时使用
// 调用方不应绕过 Send 直接 WriteMessage，否则会破坏串行化
func (c *Connection) RawConn() *websocket.Conn { return c.conn }

// Close 幂等关闭连接并广播关闭信号
// 读循环或写循环任何一方发现连接死亡都会走到这里，once 保证只执行一次
// closeCh 在这里统一关闭，<-Start() 的等待方立刻返回触发 Unregister
func (c *Connection) Close() error {
	var err error
	c.once.Do(func() {
		err = c.conn.Close()
		close(c.closeCh)
	})
	return err
}

// CloseError 返回导致连接关闭的内部错误
func (c *Connection) CloseError() error { return c.closeErr }

// SetMeta / GetMeta / DeleteMeta 业务层挂载的元数据
func (c *Connection) SetMeta(key string, val any) {
	c.metaMu.Lock()
	defer c.metaMu.Unlock()
	c.meta[key] = val
}

func (c *Connection) GetMeta(key string) (any, bool) {
	c.metaMu.RLock()
	defer c.metaMu.RUnlock()
	v, ok := c.meta[key]
	return v, ok
}

// Done 返回一个 channel，连接关闭后该 channel 会被 close
// 业务层可以 select <- Done() 来感知断开
func (c *Connection) Done() <-chan struct{} { return c.closeCh }
