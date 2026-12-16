# OSS 与 FC 接入

## 共享桶配置

宿主和两个 FC 函数使用同一个 OSS 桶，FC 与桶在同一地域。首次接入前，在桶和 CDN 域名上同时为 Vora 预留空目录，默认使用 `vora/`。确保它与其他业务的目录没有包含关系，已有业务也不能通过全桶授权、公开读或其他回源域名访问该目录。

| 桶内路径 | 写入方 | 读取与清理 |
| --- | --- | --- |
| `vora/original/<对象 ID>` | 浏览器按签名上传分片，宿主合并 | FC 读取，CDN 按下载授权分发，宿主回收 |
| `vora/vod/<版本>/` | 转码函数写入音频或视频 HLS | CDN 按播放授权分发，宿主按版本回收 |
| `vora/cover/<版本>.jpg` | 转码函数仅为视频生成封面 | CDN 按封面授权分发，宿主回收 |
| `vora/task/<事件 ID>.json` | 校验或转码函数 | 仅宿主读取与删除，禁止 CDN 访问 |

前缀按目录分段，每段仅用英文字母、数字、下划线和短横线。以单个 `/` 分隔，不带开头斜杠，含结尾斜杠最长 128 字节。Go 和 FC 会补齐结尾斜杠，空配置使用 `vora/`，禁止使用桶根目录。

如需将目录设为 `apps/team-a/`，按下表同步配置。

| 位置 | 配置 |
| --- | --- |
| Go 宿主 | `OSSConfig.Prefix` 填 `apps/team-a/`，示例读取 `VORA_PREFIX` |
| [FC 模板](../fc/ros.yaml) | `Bucket` 与宿主一致，`Prefix` 填 `apps/team-a/`。任务前缀与函数配置不同会拒绝处理 |
| 下方四份 RAM 策略 | 将资源路径和 `oss:Prefix` 条件中的 `vora/` 换成 `apps/team-a/`，保留 FC 函数名及任务 ID 格式 |
| [生命周期规则](lifecycle.xml) | 将两个 `Prefix` 分别改为 `apps/team-a/original/`、`apps/team-a/task/`，规则 ID 避免与现有规则重复 |
| [EdgeScript](../cdn/vora.es) | 将 `vora_prefix` 设为 `apps/team-a/`，保留结尾斜杠。公开链接以 `/apps/team-a/v1/` 开头，回源保留 `/apps/team-a/`，不要重复追加前缀 |

原件对象 ID、版本和事件 ID 均为 32 位小写十六进制字符串。原件键不带文件名或扩展名，下载时按当前媒资名称生成附件名。音频复用 `vod/` 下的版本目录、转码函数和回源权限，无需新增存储目录或扩大角色授权。

同一套数据库的所有宿主实例必须使用相同的桶和前缀。数据库和任务队列保存相对键，配置改变不会搬运文件，切换前缀会影响在途任务、回收和已签链接。独立部署应使用各自的数据库 schema、FC 函数及目录。

共享前确认桶从未开启版本控制。OSS 在版本控制开启或暂停时会忽略[禁止覆盖请求头](https://help.aliyun.com/zh/oss/developer-reference/completemultipartupload/)，普通删除也可能留下历史版本。不要为接入 Vora 修改其他业务依赖的全桶设置。

## 运行时角色

将模板中的 `ACCOUNT_ID`、`REGION`、`VORA_BUCKET` 替换为实际值。OSS ARN 的地域字段按[官方语法](https://help.aliyun.com/zh/oss/user-guide/authorization-syntax-and-elements)保留星号。更改函数名称时同步更新宿主策略和配置。

| 身份 | 权限策略 | 配置 |
| --- | --- | --- |
| Go 宿主 | [host-policy.json](host-policy.json) | 默认阿里云凭据链，或通过 `OSSConfig.Credential` 注入可刷新的凭据 |
| 校验函数 | [verify-policy.json](verify-policy.json) | 角色 ARN 对应 `VerifyRole` |
| 转码函数 | [transcode-policy.json](transcode-policy.json) | 角色 ARN 对应 `TranscodeRole` |
| CDN 回源 | [cdn-policy.json](cdn-policy.json) | 绑定到同账号 STS 回源角色 `AliyunCDNAccessingPrivateOSSRole` |

两个函数角色分别使用 [fc-trust.json](fc-trust.json) 信任函数计算。宿主通过 `HeadObject` 核验原件长度，该操作对应 `oss:GetObject`。只有宿主拥有删除权限。浏览器只接收逐片签名，避免将含签名的 URL、证明、任务载荷或私有结果写入日志。

按[目录权限说明](https://help.aliyun.com/zh/oss/user-guide/access-control-base-on-ram-policy)配置角色。宿主只允许按 `vora/vod/*/` 列举版本目录。CDN 策略显式拒绝访问 `vora/task/*` 及以 `vora/` 开头的列举请求，避免对其他业务目录施加拒绝规则。

[CDN 私有回源开关](https://help.aliyun.com/zh/cdn/user-guide/grant-alibaba-cloud-cdn-access-permissions-on-private-oss-buckets)按桶生效。已有整桶读取或列举权限时，追加目录级授权无法收窄它们，根目录列举也可能返回 Vora 对象名。检查所有共用角色与域名的实际权限，按[验收步骤](../cdn/README.md)分别验证回源权限与边缘鉴权。

两个函数都要开启 [FC 异步任务模式](https://help.aliyun.com/zh/functioncompute/asynchronous-task)，将函数侧自动重试次数设为 0，由宿主调度重试。宿主以 `vora-<事件 ID>` 作为 FC 异步任务 ID，便于[按函数和任务前缀授权](https://help.aliyun.com/zh/functioncompute/policies-and-sample-policies)。宿主收到 409 后通过 `GetAsyncTask` 确认该函数下存在同 ID 任务，再进入轮询。

函数在响应前将结果写入 `vora/task/<事件 ID>.json`。FC 可能在容器拒绝事件时仍报告 `Succeeded`，也可能在结果写入后报告失败。宿主读取结果并核对 ID。依据 [OSS 写后读强一致性](https://help.aliyun.com/zh/oss/user-guide/what-is-oss/)，当 FC 已明确进入终态且 OSS 返回 `NoSuchKey` 时，本次处理判为失败，进入有限重试或持有验证回退流程。

查询 FC 任务返回 404 时也会检查结果对象，但任务记录缺失不能证明执行已结束。权限不足、桶不存在或读取中断同样不能证明结果缺失。此时保留原执行 ID 复查，并检查两端的角色、桶名、前缀和地域，避免手动清理尚未核对的结果。

断点恢复时，宿主核对 OSS 返回的桶名、对象键和上传 ID，并检查 [ListParts](https://help.aliyun.com/zh/oss/developer-reference/listparts) 的跨页顺序。分片可以有缺口。遇到重复编号、越界编号或重叠游标时，宿主会放弃整次查询，避免客户端使用错误清单。

## 域名与跨域

- `OSSConfig.Endpoint` 默认指向同地域内网。宿主在外部网络时填可访问的地域端点，如 `https://oss-cn-hangzhou.aliyuncs.com`。SDK 会自动补桶名。
- `OSSConfig.UploadEndpoint` 为空时使用公网桶域名。若配置为 `https://upload.example.com`，请直接绑定该域名到媒体桶并配置 TLS 证书。上传不经过播放 CDN。中国内地新开通用户需核对[自定义域名要求](https://www.alibabacloud.com/help/en/oss/user-guide/access-buckets-via-custom-domain-names)。受限账号应将宿主放在可访问内网端点的环境中。
- `FCConfig.Endpoint` 默认使用 SDK 的地域端点，支持显式配置 HTTPS 域名。宿主复用该端点的连接，并拒绝跟随 HTTP 重定向。请直接填写最终端点。
- `CDNConfig.Host` 可填已有加速域名。按[共享域名配置](../cdn/README.md)限制回源与响应头的作用目录，保留其他业务的源站、鉴权、缓存和跨域规则。
- CORS 是桶级配置。先检查现有规则能否满足直传要求，如需新增，替换 [media-cors.xml](media-cors.xml) 的精确来源，再将其中的 `CORSRule` 合并到已有配置，保留其他业务规则和全局设置。[PutBucketCors](https://help.aliyun.com/zh/oss/developer-reference/putbucketcors) 会整体覆盖原配置。直传只需 PUT，SDK 按签名发送 Content-Type 并读取 ETag。播放跨域由 CDN 配置。

## 清理

[PutBucketLifecycle](https://help.aliyun.com/zh/oss/developer-reference/putbucketlifecycle) 会整体覆盖已有配置。先读取现有规则，确认没有整桶或上级目录的过期规则会删除已完成的媒资，再合并 [lifecycle.xml](lifecycle.xml) 中的两条规则。不要直接覆盖共享桶的配置。

`vora/original/` 下只终止超过 3 天的未合并分片上传，若延长 `UploadTTL` 请相应增加天数。`vora/task/` 下遗留的结果对象保留 7 天，时间应覆盖可接受的宿主停机恢复窗口。

媒体成品由宿主依据引用关系回收。宿主按单个版本列举 HLS 产物，只删除符合命名规则的播放清单与切片，逐页核对[批量删除响应](https://help.aliyun.com/zh/oss/developer-reference/deletemultipleobjects)中的成功键。部分删除失败时，会重新列举该版本并清理剩余对象。
