# @arkos/sdk

arkos 对象存储的 TypeScript / JavaScript SDK，零依赖，支持 Node.js 18+。

## 安装

```bash
npm install @arkos/sdk
```

`import` 和 `require` 都可以用：

```ts
import { ArkosClient, ArkosAdminClient } from "@arkos/sdk";
// const { ArkosClient, ArkosAdminClient } = require("@arkos/sdk");
```

## 用法

```ts
// 读写对象：连数据口
const client = new ArkosClient({
  endpoint: "http://127.0.0.1:9000",
  accessKey: "ACCESS_KEY",
  secretKey: "SECRET_KEY",
});
await client.putFile("assets", "docs/report.pdf", "./report.pdf", { contentType: "application/pdf" });
const { data } = await client.get("assets", "docs/report.pdf");
const downloadUrl = client.presignGet("assets", "docs/report.pdf", 3600);

// 一步建桶 + 签发密钥：连管理口，用管理员账号
const admin = new ArkosAdminClient({ endpoint: "http://127.0.0.1:9001", username: "admin", password: "..." });
const key = await admin.createBucketWithKey("app-uploads", { perm: "readwrite", expiresDays: 30 });
```

完整的接口说明、分片上传、NestJS 用法见 [sdk/README.md](https://github.com/Lookfukc/arkos/blob/main/sdk/README.md)。

## 许可证

[Apache-2.0](https://github.com/Lookfukc/arkos/blob/main/LICENSE)
