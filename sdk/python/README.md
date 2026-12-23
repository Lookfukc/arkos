# arkos-sdk

arkos 对象存储的 Python SDK，零依赖，支持 Python 3.9+。

## 安装

```bash
pip install arkos-sdk
```

## 用法

```python
from arkos_sdk import ArkosClient, ArkosAdminClient

# 读写对象：连数据口
client = ArkosClient("http://127.0.0.1:9000", "ACCESS_KEY", "SECRET_KEY")
client.put_file("assets", "docs/report.pdf", "./report.pdf", content_type="application/pdf")
data, info = client.get("assets", "docs/report.pdf")
url = client.presign_get("assets", "docs/report.pdf", expires_seconds=3600)

# 一步建桶 + 签发密钥：连管理口，用管理员账号
admin = ArkosAdminClient("http://127.0.0.1:9001", "admin", "...")
key = admin.create_bucket_with_key("app-uploads", perm="readwrite", expires_days=30)
```

完整的接口说明和其它语言的 SDK 见 [sdk/README.md](https://github.com/Lookfukc/arkos/blob/main/sdk/README.md)。

## 许可证

[Apache-2.0](https://github.com/Lookfukc/arkos/blob/main/LICENSE)
