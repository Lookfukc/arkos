# arkos

单机运行的 S3 兼容对象存储。一个进程、一个数据目录，打成 Docker 镜像后里面只有一个可执行文件。

> 第一次使用？请看带截图的 [图文上手指南](docs/guide.md)。

## 架构与核心特性

arkos 将 S3 数据平面与控制台管理平面拆分为**两个独立的监听端口**：

| 平面 | 默认端口 | 职责 | 面向对象 |
|---|---|---|---|
| 数据口 | 9000 | 仅提供 S3 协议接口，根路径与未授权请求直接返回 403，不托管任何页面 | 应用程序、SDK、预签名链接 |
| 管理口 | 9001 | 托管 Web 控制台与管理 API | 控制台管理员与普通成员 |

管理口默认仅监听本机回环地址（`127.0.0.1:9001`），远程管理可通过 SSH 隧道或内网反向代理接入；数据口可直接对外暴露，无后台入口暴露风险。

其他核心特性：

- **双账号体系隔离**：控制台登录账号无法直接调用 S3 接口，S3 访问密钥无法登录控制台。
- **细粒度密钥授权**：每组访问密钥按「存储桶 + 前缀」绑定 `只读 / 读写 / 管理` 权限，无需编写复杂的策略 JSON。
- **团队协作与配额**：支持多用户、用户组批量授权、密钥归属管理以及存储桶容量配额限制。
- **零外部依赖部署**：元数据内置于数据目录中的 SQLite 数据库，纯 Go 驱动静态编译进单一二进制文件。
- **极简安全镜像**：运行镜像基于 `scratch`，不包含 shell 或多余系统工具。

## S3 兼容性

已通过标准 S3 协议端到端测试：

- **签名**：SigV4 头部签名、预签名 URL、`aws-chunked` 流式上传（三种载荷编码）、`Content-MD5`、`x-amz-checksum-*`（CRC32 / CRC32C / CRC64NVME / SHA1 / SHA256）。
- **桶**：ListBuckets、PutBucket、HeadBucket、DeleteBucket、GetBucketLocation、GetBucketVersioning、GetBucketAcl。
- **对象**：PutObject、GetObject、HeadObject、CopyObject、DeleteObject、DeleteObjects、GetObjectAcl、DeleteObjectTagging；ListObjects 的 V1 与 V2；下载支持 Range 和条件请求。
- **分片上传**：CreateMultipartUpload、UploadPart、ListParts、CompleteMultipartUpload、AbortMultipartUpload、ListMultipartUploads。最多 10000 片，除最后一片外每片至少 5 MiB。
- **公开读**：桶开了「公开读」之后，GetObject 和 HeadObject 不需要签名。
- **CORS**：由 `ARKOS_CORS_ORIGINS` 控制，所有桶共用一套。

不支持：

- 虚拟主机式地址（`桶.域名/对象`）。只支持路径式：`http://主机:9000/桶/对象`。
- 版本控制、对象锁、生命周期、跨桶复制、事件通知、标签的读写、ACL 的修改、UploadPartCopy、服务端加密、POST 表单上传（浏览器直传请用预签名 URL）。

## 快速开始

需要 Docker 和 Docker Compose。

```bash
git clone https://gitee.com/xie-fanlei/arkos.git
cd arkos
docker compose up -d --build
```

第一次启动会创建超级管理员，密码是随机生成的，只在这一次的启动日志里显示：

```bash
docker logs arkos
```

也可以在 `docker-compose.yml` 里取消 `ARKOS_ADMIN_PASSWORD` 的注释，自己指定密码（至少 8 位）。

- S3 地址：`http://<主机>:9000`
- 控制台：`http://127.0.0.1:9001`。在服务器本机的浏览器里打开；远程管理先用 `ssh -L 9001:127.0.0.1:9001 user@<主机>` 建隧道，再在本地打开这个地址。

国内网络构建镜像时，在 `docker-compose.yml` 的 `build.args` 里打开 `GOPROXY` 和 `NPM_CONFIG_REGISTRY` 两个镜像源。

## 接入

先在控制台的「访问密钥」里创建一对密钥，指定它能访问哪些桶、哪个前缀、什么权限。密钥只在创建时显示一次，可以设有效期。

前缀是文件名开头的一段，用来把一把密钥的范围缩到某个目录（如 `photos/`），留空就是整个桶。各种填法和填完之后的边界见[图文使用指南](docs/guide.md)的 6.1 节。

**[mc](https://min.io/docs/minio/linux/reference/minio-mc.html)**

```bash
mc alias set arkos http://127.0.0.1:9000 <AccessKeyId> <SecretAccessKey>
mc mb arkos/demo
mc cp a.txt arkos/demo/
mc ls arkos/demo
```

**AWS CLI**（`~/.aws/config`）

```ini
[profile arkos]
region = us-east-1
endpoint_url = http://127.0.0.1:9000
```

```bash
aws --profile arkos s3 ls
aws --profile arkos s3 cp a.txt s3://demo/
```

**SDK** 要做两件事：把 endpoint 指到数据口，打开路径式寻址。以 AWS SDK for Java v2 为例：

```java
S3Client s3 = S3Client.builder()
        .endpointOverride(URI.create("http://127.0.0.1:9000"))
        .region(Region.US_EAST_1)
        .forcePathStyle(true)
        .credentialsProvider(StaticCredentialsProvider.create(
                AwsBasicCredentials.create("<AccessKeyId>", "<SecretAccessKey>")))
        .build();
```

预签名链接以 `ARKOS_PUBLIC_URL` 开头，要填成**客户端能访问到**的数据口地址，不要填容器内部地址。

## 团队与权限

首次启动创建的账号是**超级管理员**，什么都能做。之后在「用户管理」里给同事建普通用户：

- **用户。** 普通用户用账号密码登录控制台，只看得到被授权的桶，登录记录和操作记录里也只有自己的。
- **按钮跟着权限走。** 普通用户的界面上只出现他有权做的事，没权限的按钮不显示：只读的桶没有上传、删除；只在某个目录下有读写权限时，进了那个目录才有上传、新建、删除；一条授权都没有的人看不到「新建密钥」。管理员改了授权，对方不用重新登录，切回页面时按钮自动更新。
- **数字只算看得到的。** 只看得到桶里一部分路径的人，「存储桶」页和概览里的文件数、大小只统计他看得到的那部分，数字下面带一条虚线，鼠标放上去有说明。
- **授权。** 一条授权写的是「哪个桶、哪个前缀、只读还是读写」，可以直接给用户，也可以给用户组。用户组里的成员自动拥有这个组的授权，人调岗时只改组成员，不用一个个改授权。
- **用户组的「界面限制」。** 在用户组上可以勾选关掉哪些操作：上传文件、新建文件夹、删除文件、分享链接、上传链接、复制和移动。勾了以后组内成员的控制台里看不到对应的按钮，直接调接口也被拒绝（403），工具栏上有一行「用户组限制」写明是哪些操作。限制只管控制台：程序拿密钥走 S3 接口不受影响，超级管理员也不受限。
- **密钥归人。** 每对访问密钥都属于创建它的用户，权限不能超过这个用户自己的授权。程序拿密钥走 S3 接口，登不进控制台。
- **收权连带停用密钥。** 停用一个用户，他名下的密钥一起停用；用户的授权被收回后，超出范围的密钥会被自动停用，S3 请求返回 403。
- **容量配额。** 在「存储桶」页给单个桶设容量上限，超了之后上传被拒绝（403），已有的文件不动。把配额调到比已用空间还小也不会删文件，只是不能再往里放。

从旧版本升级不需要手动迁移：原来的管理员全部变成超级管理员，原来的密钥照常可用，由超级管理员管理。

## 配置

全部通过环境变量配置。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `ARKOS_DATA_DIR` | `./data` | 数据目录，桶、对象、元数据都在这里 |
| `ARKOS_ADDRESS` | `:9000` | 数据口的监听地址 |
| `ARKOS_CONSOLE_ADDRESS` | `127.0.0.1:9001` | 管理口的监听地址。默认只有本机能连；要远程管理就改成 `:9001`（建议前面加 HTTPS）。镜像里默认是 `:9001`，对外是否开放由端口映射决定 |
| `ARKOS_PUBLIC_URL` | 空 | 数据口的对外地址，预签名链接以它开头。留空则按请求里的 Host 推断 |
| `ARKOS_REGION` | `us-east-1` | 区域名，只用于展示。验签时以客户端签名里带的区域为准 |
| `ARKOS_ADMIN_USER` | `admin` | 首次启动时创建的超级管理员账号 |
| `ARKOS_ADMIN_PASSWORD` | 空 | 该超级管理员的密码。留空则随机生成，并在第一次启动的日志里打印一次 |
| `ARKOS_SECRET_KEY` | 空 | 管理口令牌的签名密钥。留空则随机生成并存进数据目录；换掉它会让所有已登录的会话失效 |
| `ARKOS_ACCESS_TOKEN_TTL` | `2h` | 访问令牌的有效期 |
| `ARKOS_REFRESH_TOKEN_TTL` | `168h` | 会话的有效期，不能短于访问令牌 |
| `ARKOS_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `ARKOS_LOG_FORMAT` | `text` | `text` / `json` |
| `ARKOS_CORS_ORIGINS` | `*` | 数据口允许跨域的来源，逗号分隔 |
| `ARKOS_TRUST_PROXY` | `false` | 放在反向代理后面时设为 `true`，日志和登录记录里才能拿到真实的客户端地址 |

## 数据目录

```
/data
├── arkos.db         元数据：桶、对象索引、密钥、用户与用户组、日志（SQLite）
├── objects/xx/…     对象内容，按对象 ID 的前两位分目录存放
├── uploads/         分片上传中还没合并的分片
├── tmp/             写入过程中的临时文件，每次启动时清空
└── .arkos.lock      保证同一个数据目录同一时刻只有一个 arkos 在运行
```

备份最稳妥的做法是停掉容器，把整个目录拷走，再启动。数据目录是自包含的，拷到别的机器上指定 `ARKOS_DATA_DIR` 就能起来。正在运行时直接拷贝可能得到不一致的 `arkos.db`。

同一个数据目录不能挂给两个 arkos 实例同时使用。

## 安全

- **管理口不出本机。** 管理口默认只监听 `127.0.0.1:9001`，控制台页面和管理接口别的机器连不上；数据口与它互不相干，上面没有任何页面。
- **没有默认密码。** 首个超级管理员的密码要么自己指定，要么由程序随机生成，不存在人人都知道的初始口令。
- **密钥不越界。** 普通用户只能在自己的授权范围内创建密钥；「用户管理」「用户组」和建桶、删桶、设配额只有超级管理员能做。
- **管理员不会被锁在外面。** 最后一个超级管理员不能停用、删除或降级自己；任何人都不能停用、删除自己或改自己的角色。
- **登录有防护。** 密码用 bcrypt 保存；同一个账号加来源 IP 在 15 分钟内失败 5 次，就会被锁到这 15 分钟结束；账号不存在和密码错误返回同样的结果，耗时也一样，无法据此枚举账号。
- **会话可以随时作废。** 每个请求都会回库核对会话，登出、停用账号、改密码、踢下线都是立即生效。刷新令牌只用一次，被重放时整个会话作废。
- **下载有隔离。** 从控制台预览或下载的文件带 `Content-Security-Policy: sandbox`，上传的 HTML 不会在管理口的来源下执行脚本。
- **审计。** 登录日志和操作日志保留 180 天，可以在控制台里查看。
- **探活。** 两个口的 `/healthz` 只返回 `ok`，不带任何版本或配置信息。

需要你自己补上的一环：arkos 本身不提供 HTTPS。密钥、令牌、对象内容在网络上是明文的，对外的数据口请放在 TLS 反向代理后面，管理口不要直接暴露。

## 已知限制

- **单机。** 没有分布式和纠删码，磁盘坏了数据就没了，可靠性靠备份。
- **授权只到「桶 + 前缀」。** 没有 STS 临时凭证和策略 JSON；「全部桶」只能整桶授权，不能带前缀。配额只能按桶设，不能按用户或用户组设。
- **角色只有两种。** 超级管理员和普通用户，不能自定义角色。
- **CORS 是全局的。** 不能按桶配置。

## 从源码构建

需要 Go 1.26 和 Node.js 22。

```bash
make            # 构建控制台前端，再编译出 bin/arkos
./bin/arkos
```

不用 make 的话：

```bash
(cd web && npm install && npm run build)
go build -o bin/arkos .
```

控制台的构建产物不进版本库，所以第一次必须先构建前端，否则编出来的二进制里控制台页面是空的（接口照常可用，启动日志会提示）。

前端请通过 `npm run build` 构建，不要直接敲 `vite build`。Windows 上 esbuild 的临时文件会被杀毒软件占用，直接构建会连着报 `remove ...esbuild-...: Access is denied`；npm 脚本把临时目录换到了 `web/node_modules/.tmp`，原因写在 `web/scripts/build.mjs` 里。

没有 CGO 依赖，可以直接交叉编译：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/arkos-linux-arm64 .
```

其它命令：

```bash
make test                       # 全部测试
make docker                     # 构建 Docker 镜像 arkos:0.1.0
(cd web && npm run dev)         # 前端开发服务器，接口代理到 127.0.0.1:9001
```

## 目录结构

```
main.go                 进程入口：读配置、启动两个监听
internal/store          存储引擎：对象读写、元数据接口和它的 SQLite 实现
internal/s3             S3 数据口：路由、SigV4 验签、分片上传、CORS
internal/admin          管理接口：登录、桶、文件、密钥、用户与用户组、日志
internal/console        控制台静态页的嵌入与服务
internal/config         环境变量
web/                    控制台前端（React 19、Vite、Ant Design 6）
```

元数据的读写都收在 `internal/store` 的接口后面，目前只有 SQLite 一种实现，以后要换别的数据库只需要再写一份实现。
