# @arkos/nestjs

arkos 对象存储的 NestJS 模块：把客户端注册成服务，可以在应用启动时准备好默认存储桶。

## 安装

```bash
npm install @arkos/sdk @arkos/nestjs
```

## 用法

```ts
// app.module.ts
import { Module } from "@nestjs/common";
import { ArkosModule } from "@arkos/nestjs";

@Module({
  imports: [
    ArkosModule.forRoot({
      endpoint: process.env.ARKOS_ENDPOINT,
      accessKey: process.env.ARKOS_ACCESS_KEY,
      secretKey: process.env.ARKOS_SECRET_KEY,
      bucketName: "assets",       // 可选：默认存储桶
      autoCreateBucket: true,     // 可选，默认 false：启动时存储桶不存在就创建
      admin: {                    // 可选：建桶要走管理口时配置
        endpoint: process.env.ARKOS_ADMIN_ENDPOINT,
        username: process.env.ARKOS_ADMIN_USER,
        password: process.env.ARKOS_ADMIN_PASSWORD,
      },
    }),
  ],
})
export class AppModule {}

// file.service.ts
import { Injectable } from "@nestjs/common";
import { ArkosService } from "@arkos/nestjs";

@Injectable()
export class FileService {
  constructor(private readonly arkos: ArkosService) {}

  upload(key: string, buf: Buffer) {
    return this.arkos.put(this.arkos.bucketName ?? "assets", key, buf, { contentType: "image/png" });
  }
}
```

配置项的含义、启动时对存储桶的处理、异步配置（`forRootAsync`）见 [sdk/README.md](https://github.com/Lookfukc/arkos/blob/main/sdk/README.md)。

## 许可证

[Apache-2.0](https://github.com/Lookfukc/arkos/blob/main/LICENSE)
