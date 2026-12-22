# arkos 多语言官方 SDK

`sdk/` 目录提供 **Go、TypeScript/JS、NestJS、Python、Java 8+** 五套 `arkos` 专属客户端 SDK：

- **零第三方依赖**：不依赖外部对象存储 SDK，全部基于各语言标准库实现 SigV4 签名与 HTTP 通信；
- **大文件自动分片**：`Put` / `PutFile` 超过阈值（默认 16 MB，可配置）自动走分片上传（Multipart Upload），失败自动中止清理残余分片；
- **一步建桶并授权**：在 `Options` 中传入管理口地址与管理员账号后，即可直接调用 `CreateKey` / `CreateBucketWithKey` 一步完成建桶 + 签发专属访问密钥。

---

## 一、安装

### 1. Go（`sdk/go`，Go 1.21+）

```bash
go get github.com/Lookfukc/arkos/sdk/go@v0.1.0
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
  <version>0.1.0</version>
</dependency>

<!-- Spring Boot 项目：Starter 会自动传递引入 arkos-sdk -->
<dependency>
  <groupId>io.github.lookfukc</groupId>
  <artifactId>arkos-spring-boot-starter</artifactId>
  <version>0.1.0</version>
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
    }),
  ],
})
export class AppModule {}

// file.service.ts
@Injectable()
export class FileService {
  constructor(private readonly arkos: ArkosService) {}

  upload(key: string, buf: Buffer) {
    return this.arkos.put("assets", key, buf, { contentType: "image/png" });
  }
}
```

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
  # 可选：需要通过代码建桶或签发密钥时再配置
  admin:
    endpoint: http://127.0.0.1:9001
    username: admin
    password: your-password
```
```java
@Service
public class FileService {
    @Autowired
    private ArkosClient arkosClient;

    public void upload(String key, Path file) throws IOException {
        arkosClient.putFile("assets", key, file, "application/octet-stream");
    }
}
```

**纯 Java**
```java
import io.arkos.ArkosClient;
import io.arkos.ArkosAdminClient;
import java.nio.file.Paths;

ArkosClient client = new ArkosClient("http://127.0.0.1:9000", "ACCESS_KEY", "SECRET_KEY");
client.putFile("assets", "docs/report.pdf", Paths.get("./report.pdf"), "application/pdf");
byte[] data = client.get("assets", "docs/report.pdf");
String url = client.presignGet("assets", "docs/report.pdf", 3600);

// 一步建桶 + 签发密钥（连管理口 :9001）
ArkosAdminClient admin = new ArkosAdminClient("http://127.0.0.1:9001", "admin", "...");
ArkosAdminClient.CreatedKey key = admin.createBucketWithKey("app-uploads", "app-uploads-rw", "readwrite", false, 0, 30);
```
