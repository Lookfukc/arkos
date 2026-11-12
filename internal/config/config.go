package config

import (
	"fmt"
	"os"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

type config struct {
	System        system            `yaml:"system"`
	Logger        logger            `yaml:"logger"`
	Postgres      postgres          `yaml:"postgres"`
	Mysql         mysql             `yaml:"mysql"`
	Redis         redis             `yaml:"redis"`
	Minio         minio             `yaml:"minio"`
	Elasticsearch elasticsearch     `yaml:"elasticsearch"`
	Aliyun        aliyun            `yaml:"aliyun"`
	Turn          turn              `yaml:"turn"`
	AppLocalAddR  appLocalAddR      `yaml:"app"`
	WhisperAsr    whisperAsr        `yaml:"whisper-asr"`
	AiChat        aiChat            `yaml:"ai-chat"`
	AiEmbedding   aiEmbeddingConfig `yaml:"ai-embedding"`
	WeChat        weChat            `yaml:"wechat"`
	Weather       weather           `yaml:"weather"`
	Apple         apple             `yaml:"apple"`
	PaddleOCR     paddleOCR         `yaml:"paddle-ocr"`
	Email         Email             `yaml:"email"`
	Webhook       webhook           `yaml:"webhook"`
	RabbitMQ      rabbitmq          `yaml:"rabbitmq"`
	Notify        notify            `yaml:"notify"`
	JWT           jwt               `yaml:"jwt"`
	User          user              `yaml:"user"`
	Security      security          `yaml:"security"`
}

// notify 告警通知模块配置（DLQ 治理相关）
type notify struct {
	// DLQ 告警开关：死信入 DLQ 时是否向系统级 webhook 发一条告警
	DLQAlertEnabled bool `yaml:"dlq_alert_enabled"`
	// 自动重投上限：超过该次数后标记为"最终失败"
	MaxReplay int `yaml:"max_replay"`
	// 自动重投退避基数（分钟），公式 next = now + base * 2^n
	ReplayBaseDelayMinute int `yaml:"replay_base_delay_minute"`
}

// system 系统配置
type system struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Env      string `yaml:"env"`
	TimeZone string `yaml:"timezone"` // 时区配置，如 "Asia/Shanghai", "America/New_York"
	NodeID   int64  `yaml:"node_id"`
}

// 日志配置
type logger struct {
	Level        string `yaml:"level"`
	Prefix       string `yaml:"prefix"`
	Director     string `yaml:"director"`
	ShowLine     bool   `yaml:"show_line"`
	LogInConsole bool   `yaml:"log_in_console"`
}

// PostgreSQL 数据库配置 (新增)
type postgres struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Db       string `yaml:"db"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	SSLMode  string `yaml:"ssl_mode"`
	LogLevel string `yaml:"log_level"`
	MaxIdle  int    `yaml:"max_idle"`
	MaxOpen  int    `yaml:"max_open"`
}

// 数据库配置
type mysql struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Db       string `yaml:"db"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	LogLevel string `yaml:"log_level"`
	Charset  string `yaml:"charset"`
	MaxIdle  int    `yaml:"MaxIdle"`
	MaxOpen  int    `yaml:"maxOpen"`
}

// redis数据库配置
type redis struct {
	Address  string `yaml:"address"`
	Password string `yaml:"password"`
	Db       int    `yaml:"db"`
}

// minio配置信息
type minio struct {
	Endpoint  string `yaml:"endpoint"`
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"secret_key"`
	Secure    bool   `yaml:"secure"`
	Bucket    string `yaml:"bucket"`
	// PublicEndpoint 对外生成预签名 URL 的地址，客户端必须可达
	// 内网操作走 endpoint，模拟器调试填 10.0.2.2:9000，真机填宿主机局域网 IP，留空则与 endpoint 一致
	PublicEndpoint string `yaml:"public_endpoint"`
	// PublicSecure 对外地址是否 HTTPS，内网 http 加对外 https 的组合部署才需要配，不配沿用 secure
	PublicSecure *bool `yaml:"public_secure"`
}

type elasticsearch struct {
	Scheme   string `yaml:"scheme"`
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// aliyun 配置
type aliyun struct {
	SMS     sms     `yaml:"sms"`
	SmsAuth smsAuth `yaml:"sms_auth"`
}

// sms 常规短信配置
type sms struct {
	AccessKeyId     string `yaml:"access_key_id"`
	AccessKeySecret string `yaml:"access_key_secret"`
	SignName        string `yaml:"sign_name"`
	TemplateCode    string `yaml:"template_code"`
	Endpoint        string `yaml:"endpoint"`
}

// smsAuth 号码认证服务配置
type smsAuth struct {
	AccessKeyId     string `yaml:"access_key_id"`
	AccessKeySecret string `yaml:"access_key_secret"`
	SignName        string `yaml:"sign_name"`
	TemplateCode    string `yaml:"template_code"`
	Endpoint        string `yaml:"endpoint"`
	ApiVersion      string `yaml:"api_version"`
}

type EmailSender struct {
	Domain   string `yaml:"domain"`
	SMTPHost string `yaml:"smtp_host"`
	SMTPPort int    `yaml:"smtp_port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type Email struct {
	DefaultSender string        `yaml:"default_sender"`
	Senders       []EmailSender `yaml:"senders"`
}

// turn 配置
type turn struct {
	Secret string   `yaml:"secret"`
	Realm  string   `yaml:"realm"`
	Host   string   `yaml:"host"`
	TTL    int      `yaml:"ttl"`
	URIs   []string `yaml:"uris"`
}

type appLocalAddR struct {
	ShareBaseURL string `yaml:"share_base_url"`
	ChromeWsURL  string `yaml:"chrome_ws_url"`
}

type whisperAsr struct {
	Address string `yaml:"address"`
}

type aiChat struct {
	Address                 string `yaml:"address"`
	RequestAddress          string `yaml:"request_address"`
	WhisperAsrOllamaAddress string `yaml:"whisper_asr_ollama_address"`
	WhisperAsrOllamaModel   string `yaml:"whisper_asr_ollama_model"`
	ModelName               string `yaml:"model_name"`
	ApiKey                  string `yaml:"api_key"`
	IsLocal                 bool   `yaml:"is_local"`
}
type aiEmbeddingConfig struct {
	Address   string `yaml:"address"`
	ModelName string `yaml:"model_name"`
	ApiKey    string `yaml:"api_key"`
}

type weChat struct {
	AppID          string `yaml:"app_id"`
	AppSecret      string `yaml:"app_secret"`
	Token          string `yaml:"token"`
	EncodingAesKey string `yaml:"encoding_aes_key"`
	OpenAppID      string `yaml:"open_app_id"`     // 开放平台移动应用 AppID，授权登录用，开发期填测试号
	OpenAppSecret  string `yaml:"open_app_secret"` // 开放平台移动应用 Secret
}

// weather 天气配置，高德 key，安卓与 iOS 各自的 key
type weather struct {
	AndroidAPIKey string `yaml:"android_api_key"`
	IOSAPIKey     string `yaml:"ios_api_key"`
}

// apple 苹果登录配置
type apple struct {
	BundleID string `yaml:"bundle_id"` // App 的 BundleID，验 identityToken 受众用，空则跳过受众校验
}

type paddleOCR struct {
	RequestURL string `yaml:"request_url"`
}

type webhook struct {
	EnterpriseWechat string `yaml:"enterprise_wechat"`
	Dingding         string `yaml:"dingding"`
	Feishu           string `yaml:"feishu"`
}

// rabbitmq 配置
type rabbitmq struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	VHost    string `yaml:"vhost"`
}

// jwt 配置（双 token：access/refresh + 黑名单）
type jwt struct {
	Secret              string `yaml:"secret"`                // 签名密钥（HS256 用），生产必须替换为随机长串
	Issuer              string `yaml:"issuer"`                // 签发者 iss
	Audience            string `yaml:"audience"`              // 受众 aud
	Algorithm           string `yaml:"algorithm"`             // 签名算法，如 HS256
	AccessExpireMinutes int    `yaml:"access_expire_minutes"` // access token 有效期（分钟）
	RefreshExpireDays   int    `yaml:"refresh_expire_days"`   // refresh token 有效期（天）
	BlacklistPrefix     string `yaml:"blacklist_prefix"`      // 单 token 黑名单 key 前缀（按 jti 吊销）
	WhilelistPrefix     string `yaml:"whilelist_prefix"`      // 单 token 白名单/会话 key
	UserVerPrefix       string `yaml:"user_ver_prefix"`       // 用户 token 版本号 key 前缀（整体失效）
}

// user 初始用户引导配置（启动时用户表为空则据此创建初始账号）
type user struct {
	BootstrapUsername string `yaml:"bootstrap_username"` // 初始账号登录名
	BootstrapPassword string `yaml:"bootstrap_password"` // 初始密码，首次登录后必须修改
	BootstrapNickname string `yaml:"bootstrap_nickname"` // 初始账号昵称
}

// security 敏感数据加密配置（手机号/邮箱）
type security struct {
	AesKey  string `yaml:"aes_key"`  // AES-256 主密钥：base64(32 字节)，生产走环境变量注入
	HmacKey string `yaml:"hmac_key"` // HMAC-SHA256 pepper，随机长串
}

var Config *config

// 初始化
func init() {
	env := os.Getenv("APP_ENV")
	if env == "" {
		env = "dev"
	}

	v := viper.New()
	v.SetConfigName("config")
	v.SetConfigType("yaml")
	v.AddConfigPath("./configs")

	if err := v.ReadInConfig(); err != nil {
		panic(fmt.Errorf("读取基础配置失败: %w", err))
	}

	v.SetConfigName("config." + env)

	if err := v.MergeInConfig(); err != nil {
		fmt.Printf("未找到 config.%s.yaml，使用默认配置\n", env)
	}

	Config = &config{}
	if err := v.Unmarshal(Config, func(c *mapstructure.DecoderConfig) {
		c.TagName = "yaml"
	}); err != nil {
		panic(fmt.Errorf("配置反序列化失败: %w", err))
	}

	fmt.Printf("当前环境: %s | Redis: %s | Postgres: %s\n",
		env, Config.Redis.Address, Config.Postgres.Host)
}
