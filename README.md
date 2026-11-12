# arkos
go项目模板，如不需要权限管理，可直接使用。

## 技术栈

| 组件 | 选型 |
|---|---|
| 语言 / 框架 | Go 1.26 + Gin |
| ORM / 数据库 | GORM + MySQL（雪花 ID 主键，启动自动建库建表） |
| 缓存 | Redis（token 黑名单 / 会话白名单 / 字典缓存 / 分片上传 / 在线统计） |
| 对象存储 | MinIO（预签名 URL、分片上传、幂等建桶） |
| 消息队列 | RabbitMQ（删除用户 7 天延迟硬删，死信队列拓扑） |
| 鉴权 | JWT 双 token（access + refresh）+ 黑名单 + 会话白名单 + 用户版本号踢下线 |
| 日志 | logrus，按天轮转、保留 30 天、终端彩色输出 |
| 接口文档 | Swagger（`/swagger/index.html`） |

## 已具备的能力

- **登录鉴权**：用户名密码登录、双 token 刷新轮换、登出拉黑；防爆破锁定（15 分钟 5 次）；首登 / 重置密码后强制改密
- **用户管理**：账号增删改查、启停（禁用即踢下线）、重置密码；敏感联系方式（手机 / 邮箱 / 身份证 / 住址）AES-256-GCM 加密 + HMAC 查重 + 脱敏展示三件套
- **员工档案**：与账号同表分域，档案字段编辑、敏感值解密查看（留审计）
- **字典**：若依式字典类型 / 数据项管理，Redis 缓存 + 启动预热
- **日志**：登录日志（进出会话流水）+ 操作日志（中间件落库，密码打码）
- **文件**：图片 / 媒体上传登记、预签名 URL、大文件分片上传（断点续传）、我的文件列表
- **WebSocket**：token 鉴权接入、subject 命名空间隔离、通道订阅、在线统计（当前在线 / 当日峰值 / 人均时长）
- **删除链路**：软删 → RabbitMQ 7 天延迟消息 → 硬删物理行；MQ 不可用时定时兜底扫描接管
- **定时任务**：在线峰值采样、删除兜底、分片上传过期清理

## 目录结构

```
arkos
├── main.go                    # 入口：初始化 → 定时任务 → MQ 监听 → 路由
├── configs/                   # 配置（config.yaml 基础 + config.{env}.yaml 覆盖）
├── build/                     # 部署脚本与 .env
├── docs/                      # swag 生成的 Swagger 文档
├── internal/
│   ├── config/                # 配置结构体与加载（APP_ENV 环境变量选环境）
│   ├── core/                  # 启动编排：Init 顺序初始化各组件 + 引导种子
│   │   └── initializer/       # logger / mysql / redis / minio / rabbitmq / sms
│   ├── middleware/            # token 校验、操作日志、请求日志、CORS、BaseURL
│   ├── models/
│   │   ├── entity/            # GORM 实体（单数 snake_case 表名）
│   │   ├── dto/               # 请求入参
│   │   └── vo/                # 响应出参
│   ├── repositories/          # 仓储层（只写 SQL，不含业务）
│   ├── services/              # 业务层
│   ├── handler/               # 接口层（参数绑定 + 调 service + 统一响应）
│   ├── router/                # 路由与依赖装配（container.go 集中 DI）
│   ├── seed/                  # 启动种子：内置字典 + 初始账号（幂等）
│   ├── eventBus/              # MQ 拓扑声明与发布（延迟删除等）
│   ├── listener/              # MQ 消费者
│   ├── tasks/                 # 定时任务
│   └── socket/                # WebSocket 连接 / Hub / 通道订阅
└── pkg/                       # 可复用工具（result 响应、utils、mq、common）
```

## 数据表（7 张，单数 snake_case）

| 表 | 说明 |
|---|---|
| `user` | 用户：账号凭证区 + 人事档案区同表分语义 |
| `user_credential` | 敏感凭证一对一：enc 密文 / hash 查重 / mask 脱敏 |
| `dict_type` / `dict_data` | 字典 |
| `login_log` / `operation_log` | 登录 / 操作日志 |
| `attachment` | 通用附件登记（biz_type + biz_id 关联业务） |

启动自动建库建表（AutoMigrate），无需手工执行 SQL。

## 快速开始

```bash
# 1. 配置：改 configs/config.yaml（mysql/redis/minio/rabbitmq 连接与密钥）
#    本地开发用 config.local.yaml 覆盖，线上 APP_ENV=prod 走 config.prod.yaml

# 2. 初始账号（可选，不配则默认 admin/admin123，首登强制改密）
#    configs/config.yaml 增加：
#    user:
#      bootstrap_username: admin
#      bootstrap_password: "你的密码"

# 3. 运行
go run main.go

# 4. 接口文档
#    http://localhost:7960/swagger/index.html
```

依赖就绪即可启动：MySQL 必需；Redis / MinIO / RabbitMQ / 短信未配置或失败时**降级告警不阻断**（对应功能不可用）。

## 路由概览

- `POST /api/v1/auth/login`、`/auth/refresh` —— 公开
- `POST /api/v1/auth/logout`、`GET /auth/profile|logins|sensitive`、`PUT /auth/password` —— 个人中心
- `GET /api/v1/getInfo` —— 前端初始化信息（roles/permissions 固定空数组）
- `GET /api/v1/ws` —— WebSocket（query 带 access token）
- `/api/v1/file/*` —— 上传 / 下载 / 预签名 / 分片上传
- `/api/v1/sys/user|profile|dict|loginlog|oplog` —— 系统管理（登录即可，无接口级权限）

## 与 go-security 的差异（本模板删掉的）

- ❌ casbin 及 `rbac/` 包、`CasbinAuth` 接口级权限中间件
- ❌ 角色 / 菜单 / 部门 / 职位 4 个管理模块与 6 张 `sys_role_*` 关系表
- ❌ 数据权限（data_scope）、casbin 策略同步（policy_sync）、按角色动态菜单（getRouters）
- ✅ 表名从 `sys_user` 风格改为普通单数命名（`user`、`dict_type`…）

需要权限体系时，回 [go-security](../go-security) 参考对应实现按模块搬回即可。

## 约定速记

- 主键统一雪花 ID（实现了 `SnowflakePrimaryKey()` 的实体由 GORM 回调自动填 ID），前端一律字符串传输
- JWT subject 形如 `sys:<id>`，Redis key 统一 `arkos:` 前缀（jwt / 在线统计 / 字典 / 分片 / 登录防爆破）
- 响应统一走 `pkg/result`（`respond` 助手：NotFound→404，业务错误→BizError，成功→OkData）
- 敏感字段入库三件套：`xxx_enc`（可逆密文）+ `xxx_hash`（等值查重）+ `xxx_mask`（列表脱敏展示）
