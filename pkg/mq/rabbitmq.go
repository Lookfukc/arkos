package mq

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Config RabbitMQ 连接配置
type Config struct {
	Host     string
	Port     int
	Username string
	Password string
	VHost    string
}

// Client RabbitMQ 客户端封装
type Client struct {
	conn   *amqp.Connection
	pubMu  sync.Mutex // 保护 pubCh
	pubCh  *amqp.Channel
	closed bool
	mu     sync.Mutex
}

// NewClient 创建并握手 RabbitMQ 连接。
// 同时打开一个发布 channel。
func NewClient(cfg Config) (*Client, error) {
	if cfg.Port == 0 {
		cfg.Port = 5672
	}
	if cfg.VHost == "" {
		cfg.VHost = "/"
	}
	uri := fmt.Sprintf("amqp://%s:%s@%s:%d%s",
		cfg.Username, cfg.Password, cfg.Host, cfg.Port, cfg.VHost)

	conn, err := amqp.Dial(uri)
	if err != nil {
		return nil, fmt.Errorf("rabbitmq dial 失败: %w", err)
	}

	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("打开 channel 失败: %w", err)
	}

	return &Client{
		conn:  conn,
		pubCh: ch,
	}, nil
}

// Connection 返回底层 *amqp.Connection，业务层可自行管理 channel。
// 慎用：直接走底层会绕过封装层的并发保护。
func (c *Client) Connection() *amqp.Connection {
	return c.conn
}

// NewChannel 打开一个独立 channel（消费场景使用）。
// 调用方负责 Close()。
func (c *Client) NewChannel() (*amqp.Channel, error) {
	return c.conn.Channel()
}

// ---------- 拓扑声明 ----------

// DeclareQueue 声明队列（幂等）。
//   - name: 队列名
//   - durable: 持久化（重启后保留）
//   - autoDelete: 最后一个消费者断开后自动删除
func (c *Client) DeclareQueue(name string, durable, autoDelete bool) (amqp.Queue, error) {
	c.pubMu.Lock()
	defer c.pubMu.Unlock()
	return c.pubCh.QueueDeclare(
		name,       // name
		durable,    // durable
		autoDelete, // autoDelete
		false,      // exclusive
		false,      // noWait
		nil,        // args
	)
}

// DeclareQueueWithArgs 声明队列（幂等），支持自定义参数（死信、限长、TTL 等）。
//   - args 为 nil 时等价于 DeclareQueue
//   - 常见参数：x-dead-letter-exchange、x-dead-letter-routing-key、x-max-length、x-message-ttl 等
func (c *Client) DeclareQueueWithArgs(name string, durable, autoDelete bool, args amqp.Table) (amqp.Queue, error) {
	c.pubMu.Lock()
	defer c.pubMu.Unlock()
	return c.pubCh.QueueDeclare(
		name,       // name
		durable,    // durable
		autoDelete, // autoDelete
		false,      // exclusive
		false,      // noWait
		args,       // args
	)
}

// DeclareExchange 声明交换机（幂等）。
// kind: "direct" / "topic" / "fanout" / "headers"
func (c *Client) DeclareExchange(name, kind string, durable, autoDelete bool) error {
	c.pubMu.Lock()
	defer c.pubMu.Unlock()
	return c.pubCh.ExchangeDeclare(
		name,       // name
		kind,       // kind
		durable,    // durable
		autoDelete, // autoDelete
		false,      // internal
		false,      // noWait
		nil,        // args
	)
}

// QueueBind 绑定队列到交换机
func (c *Client) QueueBind(queueName, routingKey, exchange string) error {
	c.pubMu.Lock()
	defer c.pubMu.Unlock()
	return c.pubCh.QueueBind(
		queueName,  // name
		routingKey, // key
		exchange,   // exchange
		false,      // noWait
		nil,        // args
	)
}

// ---------- 发布 ----------

// PublishOption 发布时的可选参数
type PublishOption func(p *publishParams)

type publishParams struct {
	contentType  string
	deliveryMode uint8 // 1=非持久化, 2=持久化
	priority     uint8
	headers      amqp.Table
	expiration   string
	messageID    string
	timestamp    time.Time
	mandatory    bool
	immediate    bool
}

// WithPersistent 消息持久化（写到磁盘）
func WithPersistent() PublishOption {
	return func(p *publishParams) { p.deliveryMode = 2 }
}

// WithContentType 设置 Content-Type
func WithContentType(ct string) PublishOption {
	return func(p *publishParams) { p.contentType = ct }
}

// WithPriority 设置消息优先级（0-9）
func WithPriority(prio uint8) PublishOption {
	return func(p *publishParams) { p.priority = prio }
}

// WithHeaders 设置消息头
func WithHeaders(h amqp.Table) PublishOption {
	return func(p *publishParams) { p.headers = h }
}

// WithExpiration 设置 TTL（毫秒字符串，如 "60000"）
func WithExpiration(ms string) PublishOption {
	return func(p *publishParams) { p.expiration = ms }
}

// WithMessageID 设置 Message-Id
func WithMessageID(id string) PublishOption {
	return func(p *publishParams) { p.messageID = id }
}

// Publish 发布消息（默认非持久化）。
//   - exchange 为空表示走默认交换机（用 routingKey 作队列名）
//   - body 为消息体字节
//   - opts 可选参数（持久化、headers、优先级等）
func (c *Client) Publish(ctx context.Context, exchange, routingKey string, body []byte, opts ...PublishOption) error {
	pp := &publishParams{contentType: "application/octet-stream"}
	for _, opt := range opts {
		opt(pp)
	}

	c.pubMu.Lock()
	defer c.pubMu.Unlock()

	return c.pubCh.PublishWithContext(
		ctx,
		exchange,
		routingKey,
		pp.mandatory,
		pp.immediate,
		amqp.Publishing{
			ContentType:  pp.contentType,
			Body:         body,
			DeliveryMode: pp.deliveryMode,
			Priority:     pp.priority,
			Headers:      pp.headers,
			Expiration:   pp.expiration,
			MessageId:    pp.messageID,
			Timestamp:    pp.timestamp,
		},
	)
}

// ---------- 消费 ----------

// ConsumeOptions 消费选项
type ConsumeOptions struct {
	Queue     string // 必填
	Consumer  string // 消费者标签，空则自动生成
	AutoAck   bool   // 是否自动 ack（默认 false，业务层手动 ack）
	Exclusive bool   // 是否独占队列
	Prefetch  int    // QoS 预取数（0=不限制），常用 1~100
}

// Consume 启动一个消费者，返回 delivery channel 和清理函数。
func (c *Client) Consume(opt ConsumeOptions) (<-chan amqp.Delivery, func(), error) {
	if opt.Queue == "" {
		return nil, nil, errors.New("mq: queue name required")
	}

	ch, err := c.NewChannel()
	if err != nil {
		return nil, nil, fmt.Errorf("打开消费 channel 失败: %w", err)
	}

	if opt.Prefetch > 0 {
		if err := ch.Qos(opt.Prefetch, 0, false); err != nil {
			_ = ch.Close()
			return nil, nil, fmt.Errorf("设置 QoS 失败: %w", err)
		}
	}

	deliveries, err := ch.Consume(
		opt.Queue,
		opt.Consumer,
		opt.AutoAck,
		opt.Exclusive,
		false, // noLocal（RabbitMQ 不实现，必须 false）
		false, // noWait
		nil,   // args
	)
	if err != nil {
		_ = ch.Close()
		return nil, nil, fmt.Errorf("注册消费者失败: %w", err)
	}

	cleanup := func() {
		_ = ch.Close()
	}

	return deliveries, cleanup, nil
}

// ---------- 状态 ----------

// Closed 连接是否已关闭
func (c *Client) Closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// Close 关闭 channel 和 connection（幂等）
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()

	var firstErr error
	if c.pubCh != nil {
		if err := c.pubCh.Close(); err != nil {
			firstErr = err
		}
	}
	if c.conn != nil {
		if err := c.conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
