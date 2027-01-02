# arkos 多语言官方 SDK

`sdk/` 目录提供 **Go、TypeScript/JS、NestJS、Python、Java 8+** 五套 `arkos` 专属客户端 SDK：

- **零第三方依赖**：不依赖外部对象存储 SDK，全部基于各语言标准库实现 SigV4 签名与 HTTP 通信；
- **大文件自动分片**：`Put` / `PutFile` 超过阈值（默认 16 MB，可配置）自动走分片上传（Multipart Upload），失败自动中止清理残余分片；
- **一步建桶并授权**：在 `Options` 中传入管理口地址与管理员账号后，即可直接调用 `CreateKey` / `CreateBucketWithKey` 一步完成建桶 + 签发专属访问密钥；
- **启动时准备好存储桶**：Java（Spring Boot）和 NestJS 可以配置一个默认存储桶，应用启动时检查它，不存在就创建。
- **登录状态自动续期**：通过管理员账号调用管理口时，登录状态失效会自动续期或重新登录，再重试原来的请求，调用方不用处理。

---

## 一、安装

### 1. Go（`sdk/go`，Go 1.21+）

```bash
go get github.com/Lookfukc/arkos/sdk/go@v0.1.2
```

代码里这样引入：

```go
import arkos "github.com/Lookfukc/arkos/sdk/go"
```

Go SDK 是一个独立的模块，只依赖标准库：安装时只下载 SDK 自己，不会带上 arkos 服务端的依赖。它的版本号是 SDK 自己的，和服务端的版本各自推进。

### 2. TypeScript / JavaScript（`sdk/js`，Node.js 18+）

```bash
npm install @arkos/sdk
```

`import` 和 `require` 两种写法都可以：

```ts
import { ArkosClient, ArkosAdminClient } from "@arkos/sdk";
// const { ArkosClient, ArkosAdminClient } = require("@arkos/sdk");
```

### 3. NestJS（`sdk/nestjs`）

```bash
npm install @arkos/sdk @arkos/nestjs
```

### 4. Python（`sdk/python`，Python 3.9+）

```bash
pip install arkos-sdk
```

### 5. Java / Spring Boot（`sdk/java` 与 `sdk/spring-boot-starter`，兼容 Java 8+ / Spring Boot 2.x & 3.x）

Maven 坐标：

```xml
<!-- 纯 Java 项目 -->
<dependency>
  <groupId>io.github.lookfukc</groupId>
  <artifactId>arkos-sdk</artifactId>
  <version>0.1.2</version>
</dependency>

<!-- Spring Boot 项目：Starter 会自动传递引入 arkos-sdk -->
<dependency>
  <groupId>io.github.lookfukc</groupId>
  <artifactId>arkos-spring-boot-starter</artifactId>
  <version>0.1.2</version>
</dependency>
```

---
## 二、快速使用示例

### 1. Go
```go
import arkos "github.com/Lookfukc/arkos/sdk/go"

// 1) 常规读写（连数据口 :9000）
client, err := arkos.New("http://127.0.0.1:9000", "ACCESS_KEY", "SECRET_KEY")
// 上传本地文件（>= 16MB 自动分片上传）
info, err := client.PutFile(ctx, "assets", "videos/demo.mp4", "./demo.mp4", arkos.PutOptions{
    ContentType: "video/mp4",
    OnProgress: func(up, total int64) { fmt.Printf("%d/%d\n", up, total) },
})
// 下载
rc, info, err := client.Get(ctx, "assets", "videos/demo.mp4")
defer rc.Close()
// 临时链接（1 小时有效）
url := client.PresignGet("assets", "videos/demo.mp4", time.Hour)

// 2) 一步建桶 + 创建专属授权密钥（需在 Options 中配置管理口 :9001）
adm, _ := arkos.New("", "", "", arkos.Options{
    AdminEndpoint: "http://127.0.0.1:9001",
    AdminUser:     "admin",
    AdminPassword: "your-password",
})
key, err := adm.CreateBucketWithKey(ctx, "app-uploads", "app-uploads-rw", "readwrite", false, 100*1024*1024, 30)
// key.AccessKey / key.SecretKey 可直接传给 arkos.New(...) 使用

// 3) 确认存储桶存在：不存在就创建，返回是否新建；已存在时什么都不改
created, err := client.EnsureBucket(ctx, "assets")
// 公开读的存储桶要通过管理口创建
created, err = adm.EnsureBucket(ctx, "app-uploads-public", arkos.EnsureBucketOptions{PublicRead: true})
// 只查不建
exists, err := client.BucketExists(ctx, "assets")
```

### 2. TypeScript / JavaScript
```ts
import { ArkosClient, ArkosAdminClient } from "@arkos/sdk";

const client = new ArkosClient({
  endpoint: "http://127.0.0.1:9000",
  accessKey: "ACCESS_KEY",
  secretKey: "SECRET_KEY",
});
await client.putFile("assets", "docs/report.pdf", "./report.pdf", {
  contentType: "application/pdf",
  onProgress: (up, total) => console.log(`${up}/${total}`),
});
const { data } = await client.get("assets", "docs/report.pdf");
const downloadUrl = client.presignGet("assets", "docs/report.pdf", 3600);

// 一步建桶 + 签发密钥（连管理口 :9001）
const admin = new ArkosAdminClient({ endpoint: "http://127.0.0.1:9001", username: "admin", password: "..." });
const key = await admin.createBucketWithKey("app-uploads", { perm: "readwrite", expiresDays: 30 });
```

### 3. NestJS
```ts
// app.module.ts
@Module({
  imports: [
    ArkosModule.forRoot({
      endpoint: process.env.ARKOS_ENDPOINT!,
      accessKey: process.env.ARKOS_ACCESS_KEY!,
      secretKey: process.env.ARKOS_SECRET_KEY!,
      bucketName: "assets",       // 可选：默认存储桶
      autoCreateBucket: true,     // 可选，默认 false：启动时存储桶不存在就创建
      bucketPublicRead: false,    // 可选，默认 false：新建的存储桶是否公开读
      admin: {                    // 可选：通过管理口建桶、签发密钥
        endpoint: process.env.ARKOS_ADMIN_ENDPOINT!,
        username: process.env.ARKOS_ADMIN_USER!,
        password: process.env.ARKOS_ADMIN_PASSWORD!,
      },
    }),
  ],
})
export class AppModule {}

// file.service.ts
@Injectable()
export class FileService {
  constructor(private readonly arkos: ArkosService) {}

  upload(key: string, buf: Buffer) {
    return this.arkos.put(this.arkos.bucketName ?? "assets", key, buf, { contentType: "image/png" });
  }
}
```

启动时对存储桶的处理：

- `autoCreateBucket` 打开后，启动时检查 `bucketName`，不存在就创建。新建的存储桶默认私有，`bucketPublicRead: true` 时建成公开读（这一项需要通过管理口设置，所以要配置 `admin`）。
- 创建需要「管理」权限：配置了 `admin` 就走管理口；没有配置 `admin` 时用上面的访问密钥，它需要有「管理」权限。
- 创建失败（没有权限、管理口密码不对、连不上 arkos）时应用启动失败，日志里写明原因。
- `autoCreateBucket` 关着时只检查：配置了 `bucketName` 而它不存在，打一条警告，启动照常。

### 4. Python
```python
from arkos_sdk import ArkosClient, ArkosAdminClient

client = ArkosClient("http://127.0.0.1:9000", "ACCESS_KEY", "SECRET_KEY")
client.put_file("assets", "docs/report.pdf", "./report.pdf", content_type="application/pdf")
data, info = client.get("assets", "docs/report.pdf")
url = client.presign_get("assets", "docs/report.pdf", expires_seconds=3600)

# 一步建桶 + 签发密钥（连管理口 :9001）
admin = ArkosAdminClient("http://127.0.0.1:9001", "admin", "...")
key = admin.create_bucket_with_key("app-uploads", perm="readwrite", expires_days=30)

# 确认存储桶存在：不存在就创建，返回是否新建；已存在时什么都不改
client.ensure_bucket("assets")
admin.ensure_bucket("app-uploads-public", public_read=True, quota_bytes=100 * 1024 * 1024)
# 只查不建
client.bucket_exists("assets")
```

### 5. Java / Spring Boot（Java 8+）

**Spring Boot（固定配置 + 自动注入，支持 IDEA 配置提示）**
```yaml
# application.yml
arkos:
  endpoint: http://127.0.0.1:9000
  access-key: YOUR_ACCESS_KEY
  secret-key: YOUR_SECRET_KEY
  region: us-east-1            # 可选，默认 us-east-1
  part-size-mb: 8              # 可选，默认 8
  multipart-threshold-mb: 16   # 可选，默认 16
  bucket-name: assets          # 可选：默认存储桶
  auto-create-bucket: true     # 可选，默认 false：启动时存储桶不存在就创建
  bucket-public-read: false    # 可选，默认 false：新建的存储桶是否公开读
  connect-timeout-ms: 15000    # 可选：建立连接的最长时间，不写用默认的 15 秒
  read-timeout-ms: 60000       # 可选：每次读数据等待的最长时间，不写用默认的 60 秒
  max-retries: 3               # 可选，默认 3：遇到「暂时不可用」最多重试几次，-1 表示不重试
  retry-delay-ms: 200          # 可选，默认 200：第一次重试之前等的时间
  # 可选：需要通过管理口建桶或签发密钥时再配置
  admin:
    endpoint: http://127.0.0.1:9001
    username: admin
    password: your-password
    connect-timeout-ms: 15000  # 可选：建立连接的最长时间，不写用默认的 15 秒
    read-timeout-ms: 30000     # 可选：每次读数据等待的最长时间，不写用默认的 30 秒
```
```java
@Service
public class FileService {
    @Autowired
    private ArkosClient arkosClient;

    public void upload(String key, Path file) throws IOException {
        arkosClient.putFile("assets", key, file, "application/octet-stream");
    }

    // 下载给浏览器的响应流：边读边写，占用的内存与文件大小无关
    public ObjectInfo download(String key, OutputStream out) throws IOException {
        return arkosClient.get("assets", key, out);
    }

    // 自己按流处理（例如边读边计算）：用完必须 close
    public void scan(String key) throws IOException {
        try (ArkosClient.StreamedObject obj = arkosClient.open("assets", key)) {
            byte[] buf = new byte[64 * 1024];
            int n;
            while ((n = obj.in.read(buf)) >= 0) {
                // 处理 buf[0..n)
            }
        }
    }
}
```

启动时对存储桶的处理：

- `auto-create-bucket` 打开后，启动时检查 `bucket-name`，不存在就创建。新建的存储桶默认私有，`bucket-public-read: true` 时建成公开读（这一项需要通过管理口设置，所以要配置 `admin`）。
- 创建需要「管理」权限：配置了 `admin` 就走管理口；没有配置 `admin` 时用上面的访问密钥，它需要有「管理」权限。
- 创建失败（没有权限、管理口密码不对、连不上 arkos）时应用启动失败，日志里写明原因。
- `auto-create-bucket` 关着时只检查：配置了 `bucket-name` 而它不存在，打一条警告，启动照常。

**纯 Java**
```java
import io.arkos.ArkosClient;
import io.arkos.ArkosAdminClient;
import java.nio.file.Paths;

ArkosClient client = new ArkosClient("http://127.0.0.1:9000", "ACCESS_KEY", "SECRET_KEY");
client.putFile("assets", "docs/report.pdf", Paths.get("./report.pdf"), "application/pdf");
byte[] data = client.get("assets", "docs/report.pdf");
// 流式下载：写进任意输出流，不把整个文件读进内存
client.get("assets", "docs/report.pdf", new FileOutputStream("./report.pdf"));
String url = client.presignGet("assets", "docs/report.pdf", 3600);

// 一步建桶 + 签发密钥（连管理口 :9001）
ArkosAdminClient admin = new ArkosAdminClient("http://127.0.0.1:9001", "admin", "...");
ArkosAdminClient.CreatedKey key = admin.createBucketWithKey("app-uploads", "app-uploads-rw", "readwrite", false, 0, 30);
```

---

## 三、管理口的登录状态

用管理员账号调用管理口（建桶、签发密钥等）时，SDK 先登录，拿到访问令牌和刷新令牌。访问令牌默认 2 小时有效，刷新令牌默认 7 天，由服务端的 `ARKOS_ACCESS_TOKEN_TTL` 和 `ARKOS_REFRESH_TOKEN_TTL` 决定。

登录状态失效时不用自己处理，五个 SDK 的管理口客户端做法一样：

- 请求被回「登录已失效」：先用刷新令牌续期，再重试原来的请求，调用方感觉不到；
- 续期不了（刷新令牌过期，或者这个会话已经在别处退出）：用配置的管理员账号重新登录，再重试原来的请求；
- 用户名或密码不对：直接报错，不重试；
- 同一时刻有多个请求撞上失效：只续期或重新登录一次，其余请求等它完成后用新的令牌重试。

---

## 四、超时和重试

### 1. 等服务端应答

| SDK | 设置 | 默认 |
| --- | --- | --- |
| Go | `arkos.Options` 的 `ResponseHeaderTimeout` | 60 秒 |
| TypeScript / JavaScript、NestJS | `responseHeaderTimeoutMs` | 60000 |
| Python | `timeout` | 60 |
| Java | `setConnectTimeoutMs`、`setReadTimeoutMs` | 15000、60000 |
| Spring Boot | `arkos.connect-timeout-ms`、`arkos.read-timeout-ms` | 15000、60000 |

Go 和 TypeScript / JavaScript 的这一项只管不带请求体的请求（读取、查询、删除、列举）从发出到收到应答的时间；上传时服务器要读完请求体才应答，下载时读多久取决于文件多大，都不受它限制。Python 和 Java 的 `timeout` / `read-timeout-ms` 是每一次收发数据等待的上限，下载中途超过这么久没有收到新数据也会报错。要限制一次上传或下载的总时间，由调用方自己控制，例如 Go 里给 `ctx` 设截止时间。

超时直接报错，不重试。

### 2. 自动重试

- 服务端回「暂时不可用」（HTTP 503）：等一等再试，应答里 `Retry-After` 说等多久就等多久（最长 3 秒），最多重试 3 次，之后把最后一次的应答作为错误抛出。
- 连接断了：读取、查询、删除、列举会再试一次；带请求体的写入（上传、分片上传、合并分片）不重试。
- 重试的间隔：第一次重试之前等 200 毫秒，之后每重试一次加倍。

| SDK | 重试次数 | 间隔 |
| --- | --- | --- |
| Go | `MaxRetries`（0 表示 3，-1 表示不重试） | `RetryDelay` |
| TypeScript / JavaScript、NestJS | `maxRetries`（默认 3，-1 表示不重试） | `retryDelayMs` |
| Python | `max_retries`（默认 3，-1 表示不重试） | `retry_delay` |
| Java | `setMaxRetries`（默认 3，-1 表示不重试） | `setRetryDelayMs` |
| Spring Boot | `arkos.max-retries` | `arkos.retry-delay-ms` |

### 3. 管理口

一次管理口请求（建桶、签发密钥等）从发出到读完应答有总的时间上限，默认 15 秒；管理口回「暂时不可用」时同样重试，重试的次数和间隔跟数据口共用同一组设置。

| SDK | 设置 |
| --- | --- |
| Go | `arkos.Options` 的 `AdminTimeout` |
| TypeScript / JavaScript、NestJS | `ArkosAdminOptions` 的 `timeoutMs` |
| Python | `ArkosAdminClient` 的 `timeout` |
| Java | `ArkosAdminClient` 的 `setConnectTimeoutMs`、`setReadTimeoutMs`（默认 15 秒、30 秒） |
| Spring Boot | `arkos.admin.connect-timeout-ms`、`arkos.admin.read-timeout-ms` |
