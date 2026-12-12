# arkos 多语言官方 SDK

`sdk/` 目录提供 **Go、TypeScript/JS、NestJS、Python、Java** 五套 `arkos` 专属客户端 SDK：

- **完全独立**：零 MinIO 依赖、零 AWS SDK 依赖，全部基于各语言标准库实现 SigV4 签名与 HTTP 通信；
- **大文件自动分片**：`put` / `putFile` 超过阈值（默认 16 MB，可配置）自动走分片上传（Multipart Upload），失败自动清理残余分片，同时暴露底层分片接口支持自定义断点续传；
- **统一接口风格**：建桶/删桶、上传/下载/Head/列举/删除、临时预签名下载与上传链接。

---

## 1. Go（`sdk/go`）

仅依赖 Go 标准库，直接引入 `arkos/sdk/go`：

```go
import arkos "arkos/sdk/go"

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
```

---

## 2. TypeScript / JavaScript（`sdk/js`，Node.js 18+）

零第三方依赖（仅用原生 `fetch` + `node:crypto`）：

```ts
import { ArkosClient } from "@arkos/sdk";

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
```

---

## 3. NestJS（`sdk/nestjs`）

在 `AppModule` 中注册 `ArkosModule`：

```ts
import { Module } from "@nestjs/common";
import { ArkosModule } from "@arkos/nestjs";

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
```

在任意 Service / Controller 中直接注入 `ArkosService`：

```ts
@Injectable()
export class FileService {
  constructor(private readonly arkos: ArkosService) {}

  upload(key: string, buf: Buffer) {
    return this.arkos.put("assets", key, buf, { contentType: "image/png" });
  }
}
```

---

## 4. Python（`sdk/python`，Python 3.9+）

零第三方依赖（仅用标准库 `urllib` / `hashlib` / `hmac`），可直接 `pip install -e sdk/python`：

```python
from arkos_sdk import ArkosClient

client = ArkosClient("http://127.0.0.1:9000", "ACCESS_KEY", "SECRET_KEY")
client.put_file("assets", "docs/report.pdf", "./report.pdf", content_type="application/pdf")
data, info = client.get("assets", "docs/report.pdf")
url = client.presign_get("assets", "docs/report.pdf", expires_seconds=3600)
```

---

## 5. Java（`sdk/java`，Java 8+）

零第三方依赖（仅用 JDK 内置 `HttpURLConnection` + `javax.crypto.Mac`，兼容 Java 8 / 11 / 17 / 21）：

```java
import io.arkos.ArkosClient;
import java.nio.file.Paths;

ArkosClient client = new ArkosClient("http://127.0.0.1:9000", "ACCESS_KEY", "SECRET_KEY");
client.putFile("assets", "docs/report.pdf", Paths.get("./report.pdf"), "application/pdf");
byte[] data = client.get("assets", "docs/report.pdf");
String url = client.presignGet("assets", "docs/report.pdf", 3600);
```

数据口（`:9000`）不暴露管理接口；如需在业务初始化脚本或后台服务中**用代码同时创建存储桶并签发专属授权密钥**，使用各语言内置的 `AdminClient` 连接管理口（默认 `http://127.0.0.1:9001`）：

- **Go**：`arkos.NewAdmin("http://127.0.0.1:9001", "admin", "password").CreateBucketWithKey(ctx, "app-uploads", "app-uploads-rw", "readwrite", false, 100*1024*1024, 30)`
- **TypeScript / JS / NestJS**：`new ArkosAdminClient({ endpoint: "http://127.0.0.1:9001", username: "admin", password: "..." }).createBucketWithKey("app-uploads", { perm: "readwrite", expiresDays: 30 })`
- **Python**：`ArkosAdminClient("http://127.0.0.1:9001", "admin", "...").create_bucket_with_key("app-uploads", perm="readwrite", expires_days=30)`
- **Java**：`new ArkosAdminClient("http://127.0.0.1:9001", "admin", "...").createBucketWithKey("app-uploads", "app-uploads-rw", "readwrite", false, 0, 30)`

返回值中包含该密钥的 `AccessKey` 与一次性 `SecretKey`，可直接传给 `ArkosClient` 连接数据口 `:9000` 上传/下载文件。

