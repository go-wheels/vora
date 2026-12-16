# 本机示例

[示例页](../../web/example/index.html) 使用单一演示身份，仅监听本机。真实上传、转码和分发会消耗已配置账号的云资源。无需上云的测试见[测试与运营](../../docs/operations.md)。

1. 准备 [OSS 私有目录](../../deploy/aliyun/README.md)、[同地域的两个 FC 函数](../../deploy/fc/README.md)和 [CDN 对应目录](../../deploy/cdn/README.md)。为 OSS 直传和 CDN 媒资路径允许示例页面来源 `http://127.0.0.1:17890`。如需变更端口，使用 `-port` 参数并同步修改页面来源。
2. 配置阿里云凭据链和下表环境变量。不要在浏览器、仓库或日志中保存账号密钥、签名原文或完整签名 URL。
3. 在仓库根目录执行下列命令，打开 [本机示例](http://127.0.0.1:17890/)。

```sh
npm --prefix web ci
npm --prefix web run build
go run ./cmd/example -init-schema
go run ./cmd/example
```

| 环境变量 | 用途 |
| --- | --- |
| `VORA_DATABASE_URL` | PostgreSQL 连接串，初始化表和索引只需这一项。示例 TCP 连接默认要求 TLS，连接串中的 `sslmode` 优先于 `PGSSLMODE`。本机测试库未启用 TLS 时可显式指定 `sslmode=disable` |
| `VORA_REGION`、`VORA_BUCKET` | 宿主和两个 FC 函数共用的地域与桶名 |
| `VORA_PREFIX` | OSS 与 CDN 共用的目录前缀，默认 `vora/`，可选多级目录，如 `apps/team-a/` |
| `VORA_UPLOAD_ENDPOINT` | 浏览器直传的 OSS HTTPS CNAME |
| `VORA_OSS_ENDPOINT` | 宿主访问 OSS 的地域端点，默认同地域内网。外网开发需显式设置可访问的端点 |
| `VORA_FC_ENDPOINT` | 可选，默认由地域推导 |
| `VORA_PROFILE` | 可选，默认使用当前代码的转码配方。必须与已部署的 FC 转码镜像及其配方名一致，详见[配方配置](../../deploy/fc/README.md) |
| `VORA_CDN_HOST`、`VORA_CDN_KEY_ID`、`VORA_CDN_SECRET` | 加速域名（只填主机名，不含路径）、密钥 ID 和与边缘脚本一致的随机密钥文本 |
| `VORA_CDN_TYPE_A_KEY`、`VORA_CDN_TYPE_A_TTL` | 可选，成对设置。仅在域名已有[方式 A 鉴权](../../deploy/cdn/README.md)时提供独立的 A 类密钥和与域名一致的有效期，例如 `30m`。同步开启脚本双签与 HLS 自动签名 |

示例只使用 [Go 公共接口](../../docs/go.md)。`-init-schema` 创建当前表结构，启动时执行只读检查。已有旧表不会自动升级。连接串解析失败时只提示检查配置，避免错误信息带出密码。用 Ctrl+C 或 SIGTERM 退出时，示例会停止调度，等待正在处理的 HTTP 请求结束，最多等待 8 秒。示例的固定用户策略仅适合本机调试。
