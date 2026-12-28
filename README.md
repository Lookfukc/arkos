# arkos

S3 兼容的对象存储。一个进程、一个数据目录，打成 Docker 镜像后里面只有一个可执行文件。一台机器直接就能用；多台机器组成集群后，元数据分成若干分区、每个分区在几个节点上各有一份，数据卷按设定的份数复制，坏一台不丢数据、读写照常。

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
- **单机和集群是同一个程序。** 一台机器按默认配置启动就是一个单节点集群，以后要加机器不用迁数据。集群里每个节点都能接 S3 请求、都能登录控制台，见 [多节点](#多节点)。
- **零外部依赖部署**：元数据引擎（Pebble）、一致性日志和数据卷都静态编译进单一二进制文件，全部落在数据目录里；组成集群也不需要另外部署数据库或协调服务。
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

需要 Docker。镜像在 GitHub 的容器仓库里：`ghcr.io/lookfukc/arkos`，分 `amd64` 和 `arm64` 两种架构，标签是 `<版本号>`（如 `0.2.0`）和 `latest`。

**用 docker run**

```bash
docker run -d --name arkos \
  -p 9000:9000 -p 127.0.0.1:9001:9001 \
  -e ARKOS_ADMIN_USER='admin' \
  -e ARKOS_ADMIN_PASSWORD='换成你自己的密码' \
  -v arkos-data:/data \
  --stop-timeout 30 \
  ghcr.io/lookfukc/arkos:0.2.0
```

**用 Docker Compose**

新建一个目录，把下面这份存成 `docker-compose.yml`，在这个目录里执行 `docker compose up -d`。登录名和密码就写在里面的 `ARKOS_ADMIN_USER`、`ARKOS_ADMIN_PASSWORD` 两行，密码留空会随机生成。

```yaml
# arkos 的部署示例：docker compose up -d
#
#   S3 数据口   9000  给程序访问（上传下载、预签名链接都走这个口）
#   管理口      9001  控制台页面与管理接口，只给管理员用
#
# 两个口分开，是为了可以把管理口关在内网或反向代理后面，数据口照常对外服务。
# 要改设置直接改下面的值。别的设置往 environment 里加对应的变量，每个变量的含义见 README 的「配置」。

services:
  arkos:
    # 镜像从 GitHub 的容器仓库拉取，不用构建。拉不下来时，把 ARKOS_IMAGE 设成自己推到别的仓库里的同一份镜像。
    image: ${ARKOS_IMAGE:-ghcr.io/lookfukc/arkos:0.2.0}
    container_name: arkos
    restart: unless-stopped
    # 停止时先把手里的请求做完、把节点从集群里退干净，最多要十几秒，默认的 10 秒不够
    stop_grace_period: 30s
    ports:
      # S3 数据口，对外开放。
      # 前面有 Nginx 等反向代理做 HTTPS 时，改成只绑本机回环地址（"127.0.0.1:9000:9000"），由代理对外提供服务。
      - "9000:9000"
      # 管理口默认只绑在本机回环地址：远程打不开，需要先用 SSH 隧道或反向代理。
      # 确实要让局域网/公网直接访问控制台，就改成 "9001:9001"（强烈建议前面加 HTTPS）。
      - "127.0.0.1:9001:9001"
    environment:
      TZ: Asia/Shanghai
      # 程序访问 S3 用的对外地址。预签名链接会以它开头，要填客户端能访问到的地址，不要填容器内部地址。
      # 留空则按请求里的 Host 推断，只适合客户端直连。
      # 前面有 HTTPS 反向代理时填 https:// 开头的地址，如 "https://files.example.com"（做法见 README「HTTPS 与反向代理」）。
      ARKOS_PUBLIC_URL: ""
      # 放在反向代理后面时改成 true，日志与登录记录里才能拿到真实客户端地址，没填 ARKOS_PUBLIC_URL 时也靠它认出 HTTPS。
      # 打开后要保证外部连不到 arkos 本身（端口只绑本机回环地址），否则这些转发头可以被人伪造。
      ARKOS_TRUST_PROXY: "false"
      # 首个管理员的登录名和密码。密码留空则随机生成，改掉之前每次启动都会打在日志里（docker logs arkos）。
      ARKOS_ADMIN_USER: admin
      ARKOS_ADMIN_PASSWORD: ""
    volumes:
      # 用命名卷最省事；要放到指定目录就换成绑定挂载，并保证目录对 UID 1000 可写：
      #   - ./data:/data
      - arkos-data:/data
    healthcheck:
      # 镜像里没有 curl/wget，用 arkos 自带的探活子命令
      test: ["CMD", "/arkos", "healthcheck"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 10s
    logging:
      driver: json-file
      options:
        max-size: "20m"
        max-file: "3"

volumes:
  arkos-data:
```

要改设置就直接改这个文件里对应的值；别的设置往 `environment` 里加变量，能设的见下面的 [配置](#配置)。

**首个管理员**

第一次启动会创建超级管理员。登录名取 `ARKOS_ADMIN_USER`，不设就是 `admin`。密码取 `ARKOS_ADMIN_PASSWORD`（不能为空，最多 72 字节）；不设时密码是随机生成的，打在启动日志里，在改掉之前每次启动都会再显示一次：

```bash
docker logs arkos
```

自己指定的密码不强制修改；随机生成的密码在首次登录后必须改掉。

**地址**

- S3 地址：`http://<主机>:9000`
- 控制台：`http://127.0.0.1:9001`。在服务器本机的浏览器里打开；远程管理先用 `ssh -L 9001:127.0.0.1:9001 user@<主机>` 建隧道，再在本地打开这个地址。

**几个要知道的**

- **数据在命名卷 `arkos-data` 里。** 要放到指定目录就换成 `-v /path/to/data:/data`，并保证这个目录对 UID 1000 可写。
- **停止要留够时间。** arkos 收到停止信号后先把手里的请求做完、把节点从集群里退干净，最多要十几秒；`--stop-timeout 30` 就是给它留的这个时间（compose 里对应 `stop_grace_period`）。
- **镜像里没有 shell。** 除了 arkos 自己没有任何可执行文件，`docker exec` 进去执行命令是不行的；要看数据卷就另起一个带 shell 的容器把它挂进去。

## 接入

先在控制台的「访问密钥」里创建一对密钥，指定它能访问哪些桶、哪个前缀、什么权限。密钥只在创建时显示一次，可以设有效期。

前缀是文件名开头的一段，用来把一把密钥的范围缩到某个目录（如 `photos/`），留空就是整个桶。各种填法和填完之后的边界见[图文使用指南](docs/guide.md)的 7.1 节。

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

预签名链接以 `ARKOS_PUBLIC_URL` 开头，要填成**客户端能访问到**的数据口地址，不要填容器内部地址。前面有 HTTPS 反向代理时填 `https://` 开头的地址，见下面的 [HTTPS 与反向代理](#https-与反向代理)。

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

## 报表

「报表」页把一段时间里的 S3 流量汇总在一页上：上传流量、下载流量、请求数（和请求最多的那一段时间），配上流量趋势、请求量、存储桶排行、操作分布四张图，下面是各存储桶的流量和 S3 操作两张明细表。

- **时间段。** 默认「今天」，也可以选「近 7 天」「近 30 天」或自定义起止日期，两头都含，按服务器时区的日历日算，一次最多 366 天，不能选明天以后。不超过两天的范围按小时出点，更长的按天出点。页面每 30 秒自动刷新。
- **下载。** 右上角的「下载」下的是整份报表：报表图是一张 PNG，四张图连同标题、时间范围和合计排在一起；Excel 是一个 `.xlsx`，有概览、趋势、存储桶、S3 操作四个工作表，流量既有字节数也有带单位的写法。每张图、每张表的右上角还有自己的下载按钮，只下这一张：图存成 PNG，表存成只有一个工作表的 Excel。文件名里带时间范围。
- **数字只算看得到的。** 和别的页面一样，普通用户看到的只统计他有权限查看的桶；超级管理员看全站。
- **数字从哪里来。** 上传流量、下载流量和请求数按小时累计；按存储桶、按操作的明细是每个请求记一笔，再按时间段汇总出来的。

## 配置

全部通过环境变量配置，没有配置文件。用 Docker 时写在 `docker run -e` 或 compose 的 `environment` 里。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `ARKOS_DATA_DIR` | `./data` | 数据目录，桶、对象、元数据都在这里 |
| `ARKOS_ADDRESS` | `:9000` | 数据口的监听地址 |
| `ARKOS_CONSOLE_ADDRESS` | `127.0.0.1:9001` | 管理口的监听地址。默认只有本机能连；要远程管理就改成 `:9001`（建议前面加 HTTPS）。镜像里默认是 `:9001`，对外是否开放由端口映射决定 |
| `ARKOS_PUBLIC_URL` | 空 | 数据口的对外地址，预签名链接和分片上传完成后返回的对象地址以它开头。前面有反向代理时填 `https://` 开头的地址；留空则按请求推断，端口按 arkos 自己监听的算，只适合客户端直连 |
| `ARKOS_REGION` | `us-east-1` | 区域名，只用于展示。验签时以客户端签名里带的区域为准 |
| `ARKOS_ADMIN_USER` | `admin` | 首次启动时创建的超级管理员账号 |
| `ARKOS_ADMIN_PASSWORD` | 空 | 该超级管理员的密码。留空则随机生成，在改掉之前每次启动都打在启动日志里 |
| `ARKOS_SECRET_KEY` | 空 | 管理口令牌的签名密钥。留空则随机生成并存进数据目录；换掉它会让所有已登录的会话失效 |
| `ARKOS_ACCESS_TOKEN_TTL` | `2h` | 访问令牌的有效期 |
| `ARKOS_REFRESH_TOKEN_TTL` | `168h` | 会话的有效期，不能短于访问令牌 |
| `ARKOS_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `ARKOS_LOG_FORMAT` | `text` | `text` / `json` |
| `ARKOS_CORS_ORIGINS` | `*` | 数据口允许跨域的来源，逗号分隔 |
| `ARKOS_TRUST_PROXY` | `false` | 放在反向代理后面时设为 `true`：日志和登录记录里才能拿到真实的客户端地址，没填 `ARKOS_PUBLIC_URL` 时也靠它认出 HTTPS。打开后要保证外部无法绕过代理直连 arkos |
| `ARKOS_ENGINE_MEMTABLE_MB` | `64` | 元数据引擎在内存里攒写入的缓冲区大小（MB），可设 8–2048。数据量和并发都很大、写入偏慢时可以调大，代价是占用更多内存 |

多节点时才需要设的变量（单机全部不用管）：

| 变量 | 默认值 | 说明 |
|---|---|---|
| `ARKOS_NODE_ID` | 主机名 | 节点名。多节点时每个节点都要设，并且互不相同 |
| `ARKOS_INTERNAL_ADDR` | `127.0.0.1:9002` | 节点之间通信的内部端口（Raft、数据卷复制、心跳）。多节点时设成 `:9002`，只让节点之间互通，不要对外暴露 |
| `ARKOS_ADVERTISE_ADDR` | 自动探测 | 告诉其它节点「我的内部地址」。容器里填容器名，如 `arkos2:9002` |
| `ARKOS_PEERS` | 空 | 第一次同时启动多台时用，写成 `n1=host1:9002,n2=host2:9002,n3=host3:9002`，每个节点写同一份列表 |
| `ARKOS_JOIN` | 空 | 往已经有数据的集群里加一台时用，填任意一个现有节点的内部地址。和 `ARKOS_PEERS` 只能设一个 |
| `ARKOS_CLUSTER_SECRET` | 自动生成 | 节点之间互相认人的口令。多节点必须显式设，并且所有节点一样 |
| `ARKOS_REPLICAS` | 自动 | 每个数据卷存几份，1–3。不设就按节点数定：单机存 1 份，加到两台及以上自动变成 2 份，缺的副本由后台补齐；在控制台「集群节点」页改过、或者设了这个变量，就按那个数来，不再自动变。元数据不看这个数：节点够 3 台时每个分区在 3 台上各留一份，坏一台还能读写 |
| `ARKOS_PPROF_ADDR` | 空（不开） | 性能分析接口的监听地址，排查性能问题时临时打开。它能看到进程内部，不要对外暴露 |

容器里还可以设 `TZ`（如 `Asia/Shanghai`）：日志里的时间按这个时区显示。镜像自带时区数据，不用另外挂载。

## 数据目录

```
/data
├── arkos.v2          标明这是 arkos 的数据目录，而且是这一版的格式
├── node-id           本节点的名字（没设 ARKOS_NODE_ID 时第一次启动生成，之后不变）
├── lock              保证同一个数据目录同一时刻只有一个 arkos 在运行
├── engine/           元数据：桶、对象索引、用户与用户组、密钥、日志……本机所有分区的数据都在这一个库里
├── raft.db           所有分区的修改日志和成员信息，多个节点靠它保持一致
├── shards/           每个分区一个目录，里面是它的快照；刚加入或落后太多的节点靠它追上
├── vols/             数据卷，只追加：<卷号>.dat 是数据，<卷号>.idx 是卷内索引
└── tmp/              收数据、复制卷时的临时文件
```

单机时这一个目录就是全部数据。多节点时每个节点各有一个自己的数据目录：元数据按「桶 + 对象名」分成若干分区，每个分区在几个节点上各有一份；数据卷也按副本数（见 `ARKOS_REPLICAS`）存在不同的节点上，所以不能只拷其中一台。

备份最稳妥的做法是停掉容器，把整个目录拷走，再启动；多节点时所有节点一起停、一起拷、一起恢复。单机的数据目录是自包含的，拷到别的机器上指定 `ARKOS_DATA_DIR` 就能起来。正在运行时直接拷贝可能得到不一致的文件。

有两类目录 arkos 不用，拿着它启动会报错退出，里面的东西原样不动：旧版本 arkos 的数据目录（存储结构不一样，这一版不读），以及被移出集群的节点留下的数据目录（里面的数据已经清掉了，这个目录里会留一个名为 `removed` 的标记文件）。

同一个数据目录不能挂给两个 arkos 实例同时使用。

## 多节点

一台机器够用就按上面的方式跑，不用改任何配置。想要坏一台不丢数据、不停服务，就用三台机器组成集群，做法见 [使用指南第 12 章](docs/guide.md#12-多节点三台机器组成集群)。

- **每个节点都一样。** 任何一个节点的数据口都能上传、下载，任何一个节点的控制台都能登录，看到的是同一份数据。写请求落在不负责的分区的节点上会自动转过去，客户端不用管。
- **坏一台，读写照常。** 三台时每个分区的元数据 3 个节点各有一份，数据卷存 2 份、放在不同的节点上。停掉任意一台，剩下的副本还在，读写继续；停掉的节点回来后，它缺的自动补齐。换主节点的那几秒里写入会等一等，等不到就返回 503（`ServiceUnavailable`，可重试）。
- **按 1 台或 3 台起步，不要停在 2 台。** 前 3 个节点有投票权，之后加的节点没有投票权（照样存数据、照样服务请求）。两台没有容错：任何一台停了（或者两台之间断了），剩下的那一台读写都不可用，控制台也打不开，请求返回 503，要等它回来；已经写进去的数据不会丢。所以加上第二台之后尽快加第三台。
- **副本数可以调。** 存几份在控制台「集群节点」页改（1–3），改完后台逐步补齐或删掉多余的；不要超过节点数。
- **加一台**：新节点用空的数据目录，设 `ARKOS_JOIN`（任意一个现有节点的内部地址）、自己的 `ARKOS_NODE_ID` 和同一个 `ARKOS_CLUSTER_SECRET`，启动后自己找主节点加入，元数据复制过来之后开始接请求。
- **减一台**：先把它停掉，等它在控制台里显示离线、缺的副本补齐，再到「集群节点」页移除。在线的节点不能直接移除，也不能移除当前登录的这一台。
- **节点之间的内部端口（9002）没有加密**，靠共享口令互相认证，只能放在可信的内网里。

集群怎么保持一致、分区怎么分裂、副本怎么修复、成员怎么变更，写在 [architecture.md](docs/architecture.md)。

## 安全

- **管理口不出本机。** 管理口默认只监听 `127.0.0.1:9001`，控制台页面和管理接口别的机器连不上；数据口与它互不相干，上面没有任何页面。
- **没有默认密码。** 首个超级管理员的密码要么自己指定，要么由程序随机生成，不存在人人都知道的初始口令。
- **密钥不越界。** 普通用户只能在自己的授权范围内创建密钥；「用户管理」「用户组」和建桶、删桶、设配额只有超级管理员能做。
- **管理员不会被锁在外面。** 最后一个超级管理员不能停用、删除或降级自己；任何人都不能停用、删除自己或改自己的角色。
- **登录有防护。** 密码用 bcrypt 保存；同一个账号加来源 IP 在 15 分钟内失败 5 次，就会被锁到这 15 分钟结束；账号不存在和密码错误返回同样的结果，耗时也一样，无法据此枚举账号。
- **会话可以随时作废。** 每个请求都会回库核对会话，登出、停用账号、改密码、踢下线都是立即生效。刷新令牌只用一次，被重放时整个会话作废。
- **下载有隔离。** 从控制台预览或下载的文件带 `Content-Security-Policy: sandbox`，上传的 HTML 不会在管理口的来源下执行脚本。
- **审计。** 登录日志和操作日志保留 180 天，流量记录保留 400 天（报表一次最多查 366 天），都可以在控制台里查看。
- **探活。** 两个口的 `/healthz` 只返回 `ok`，不带任何版本或配置信息。

arkos 本身不提供 HTTPS，对外的数据口和控制台都要放在 TLS 反向代理后面，做法见下一节。不这样做的话，密钥、令牌、对象内容在网络上是明文的。

## HTTPS 与反向代理

HTTPS 由前面的反向代理（Nginx、Caddy、云负载均衡等）来做：代理终结 TLS，再按 HTTP 转给 arkos 的两个口。数据口走 HTTPS 不影响 S3 接口，预签名链接照样能用。

**Nginx**：数据口和控制台各配一个站点。

```nginx
# 数据口：给程序和预签名链接用
server {
    listen 443 ssl;
    server_name files.example.com;

    ssl_certificate     /etc/nginx/certs/example.com.fullchain.pem;
    ssl_certificate_key /etc/nginx/certs/example.com.key;

    # 不限上传大小；请求体不先落到 Nginx 的磁盘上，直接流给 arkos
    client_max_body_size 0;
    proxy_request_buffering off;

    # Nginx 默认两次读写之间最多等 60 秒，大文件传到一半容易被断开
    proxy_read_timeout 3600s;
    proxy_send_timeout 3600s;

    location / {
        # 结尾不要带 /，请求路径和查询串会原样转给 arkos
        proxy_pass http://127.0.0.1:9000;
        # Host 必须原样传过去：客户端的签名里有 Host，改了会验签失败（403）
        proxy_set_header Host $http_host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}

# 控制台：给登录控制台的人用
server {
    listen 443 ssl;
    server_name console.example.com;

    ssl_certificate     /etc/nginx/certs/example.com.fullchain.pem;
    ssl_certificate_key /etc/nginx/certs/example.com.key;

    # 控制台上传是按 16 MB 分片传的，Nginx 默认只接受 1 MB 的请求体
    client_max_body_size 0;

    location / {
        proxy_pass http://127.0.0.1:9001;
        proxy_set_header Host $http_host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

**Caddy**：会自己申请和续期证书（域名要能解析到这台机器，并且这台机器能访问 Let's Encrypt），默认就把 Host 原样传给后端并带上转发头，不用另外配置。

```
files.example.com {
    reverse_proxy 127.0.0.1:9000
}

console.example.com {
    reverse_proxy 127.0.0.1:9001
}
```

只在局域网里用、没有公网域名时，两个站点里各加一行 `tls internal`，改用 Caddy 自己签发的证书；它的根证书在容器里的 `/data/caddy/pki/authorities/local/root.crt`，浏览器要先信任它。

**arkos 这边**改 `docker-compose.yml` 里的三处。两个口只绑在本机回环地址，由同一台机器上的代理对外提供服务：

```yaml
services:
  arkos:
    ports:
      - "127.0.0.1:9000:9000"
      - "127.0.0.1:9001:9001"
    environment:
      ARKOS_PUBLIC_URL: "https://files.example.com"
      ARKOS_TRUST_PROXY: "true"
```

**代理也跑在容器里**（比如 Nginx 也是用 Docker 起的）：把它和 arkos 放进同一个网络，arkos 不需要再映射端口。这时 `location /` 写成下面这样：`arkos` 是容器名，前两行让 Nginx 每次转发前按容器名重新查一次地址，arkos 容器重建之后不用重启 Nginx。

```nginx
location / {
    resolver 127.0.0.11 valid=10s ipv6=off;
    set $upstream http://arkos:9000;
    proxy_pass $upstream;
    proxy_set_header Host $http_host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
}
```

`127.0.0.11` 是 Docker 内置的 DNS。数据口站点用 `9000`，控制台站点换成 `9001`。Caddy 每次转发都会重新查容器名的地址，不需要这样改。

**要对上的几处**

- **`ARKOS_PUBLIC_URL` 要填。** 留空时 arkos 按请求推断数据口的地址，端口按它自己监听的 `9000` 算，只适合客户端直连 arkos 的情况。前面有代理，对外的地址和端口只有你知道，必须填。填的域名、代理上的域名、客户端配置的 endpoint 三者是同一个：预签名链接的签名里带着 Host，客户端用哪个地址签名，代理就得把那个 Host 原样传给 arkos。
- **证书要受信任。** 自签证书浏览器要手动信任一次，SDK 和命令行工具会报错。`curl -k`、`mc --insecure` 只适合调试。
- **时间要准。** 客户端和服务器的时间差不能超过 15 分钟，否则返回 403 `RequestTimeTooSkewed`。
- **打开 `ARKOS_TRUST_PROXY` 之后，外部不能再直连 arkos。** `X-Forwarded-For`、`X-Forwarded-Proto` 只是请求头，谁都能写。arkos 一律相信它们，所以要靠端口映射和防火墙保证只有代理能连到 arkos。
- **服务器在中国大陆时，域名走 443 端口对外服务需要 ICP 备案。**

**上线后自查**

```bash
# 数据口上没有任何页面：返回 403
curl -i https://files.example.com/
# 健康检查：返回 200，正文是 ok
curl -i https://files.example.com/healthz
```

再到控制台里看三处：「概览」页的 S3 地址是 `https://` 开头；分享一个文件，链接是 `https://` 开头，在浏览器里打开没有「不安全」或混合内容的警告；「登录日志」里的来源地址是访问者的地址，不是代理的地址。最后用 `mc` 或 SDK 把 endpoint 换成 `https://` 地址，上传、下载各试一次。

## 已知限制

- **写入速度不随节点数涨。** 每一笔写入都要先经过主节点记日志、复制到多数派才提交，加机器换来的是容量和容错。每个数据卷最多存 3 份，没有纠删码，多副本要占多倍的磁盘。
- **节点之间不加密。** 内部端口是明文 HTTP 加共享口令，集群只能放在可信的内网里。
- **授权只到「桶 + 前缀」。** 没有 STS 临时凭证和策略 JSON；「全部桶」只能整桶授权，不能带前缀。配额只能按桶设，不能按用户或用户组设。
- **角色只有两种。** 超级管理员和普通用户，不能自定义角色。
- **CORS 是全局的。** 不能按桶配置。
- **没有内置 HTTPS。** 由反向代理终结 TLS，见 [HTTPS 与反向代理](#https-与反向代理)。

## 开发

需要 Go 1.26 和 Node.js 22。

```bash
make                             # 构建控制台前端，再编译出 bin/arkos
make test                        # 全部测试
make dev                         # 用源码直接跑起来，数据放在 ./data
(cd web && npm run dev)          # 前端开发服务器，接口代理到 127.0.0.1:9001
```

控制台的构建产物不进版本库，所以第一次必须先构建前端，否则编出来的二进制里控制台页面是空的（接口照常可用，启动日志会提示）。

前端统一用 `npm run build` 构建，不要直接执行 `vite build`：构建时要把临时目录放在 `web/node_modules/.tmp` 里，这一步由 `web/scripts/build.mjs` 完成。

镜像和各平台的可执行文件由 `.github/workflows/release.yml` 发布：推一个 `v` 开头的标签就会构建，不用在本地构建镜像。

## 目录结构

```
main.go                 进程入口：读配置、启动各个监听
internal/store          存储引擎：对上的门面，对象读写、元数据接口、入群与心跳、分区分裂、卷的压实
internal/shard          元数据分区：每个分区一个 Raft 组、日志存储、快照、分裂、副本变更
internal/root           根分区的状态机：用户、密钥、桶目录、分区表、卷表
internal/objmeta        对象分区的状态机：对象、分片上传、用量
internal/volume         数据卷：只追加、节点之间复制、释放
internal/s3             S3 数据口：路由、SigV4 验签、分片上传、CORS
internal/admin          管理接口：登录、桶、文件、密钥、用户与用户组、日志、集群节点、报表
internal/console        控制台静态页的嵌入与服务
internal/config         环境变量
docs/                   guide.md 图文使用指南；architecture.md 架构说明
web/                    控制台前端（React 19、Vite、Ant Design 6）
sdk/                    官方多语言 SDK（Go、TypeScript、NestJS、Python、Java）
cmd/arkos-bench         压测客户端，配套脚本在 bench/
cmd/arkos-smoke         功能冒烟：对着跑起来的集群把常用功能过一遍、核对以前写的数据还在不在；配套脚本 bench/smoke-cluster.ps1
.github/workflows/       release.yml：推 v 开头的标签时构建多平台镜像和可执行文件并发布
```

上层（S3 数据口、管理接口）只认 `internal/store` 里的 `Engine` 和 `Meta` 接口，不碰分区和卷；内部怎么分、怎么存见 [architecture.md](docs/architecture.md)。
