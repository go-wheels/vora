# Go 宿主接入

## 依赖和初始化

需要 Go 1.26+ 和 PostgreSQL 13+。数据库查询由 sqlc 生成，宿主只需提供原生 pgx/v5 连接池。批量回收使用数据库内置的 `gen_random_uuid()`，无需安装扩展。Go 模块路径为 `github.com/go-wheels/vora`。仓库未发布时，在宿主模块目录用本地路径接入。

```sh
go mod edit '-replace=github.com/go-wheels/vora=/absolute/path/to/vora'
go get github.com/go-wheels/vora@v0.0.0
```

复用宿主的 `*pgxpool.Pool`。如果需要新建连接池，使用 `github.com/jackc/pgx/v5/pgxpool` 的 `pgxpool.New(appContext, databaseURL)`，检查返回的错误，应用退出时由宿主关闭连接池。宿主自行配置数据库连接安全策略。pgx 默认的 `sslmode=prefer` 允许回退到明文连接，远程数据库建议显式设置 `sslmode=verify-full` 并配置信任的根证书。

部署时用 `vora.InitSchema(ctx, pool)` 或执行 [schema.sql](../schema.sql) 创建表和索引。初始化可重复执行，不会覆盖已有数据。运行时可调用 `vora.CheckSchema(ctx, pool)`，使用只读查询检查六张表和关键列的可见性。它不校验全部约束、索引以及写权限。两种操作应使用相同的 PostgreSQL 搜索路径。

开发版不自动迁移。上传表需要 `request_id` 和 `skip_proof`，任务表需要 `multipart_id`。已有环境若缺列，应为新版本准备独立 schema 和对应的 OSS、CDN 保留目录。请勿让新旧调度器处理同一个队列。

## 挂载与关闭

```go
media, err := vora.New(vora.Config{
    DB: pool, Authorizer: policy,
    OSS: vora.OSSConfig{
        Region: "cn-hangzhou", Bucket: bucket, Prefix: "vora/",
        UploadEndpoint: "https://upload.example.com",
    },
    FC: vora.FCConfig{},
    CDN: vora.CDNConfig{Host: "cdn.example.com", KeyID: "v1", Secret: signingKey},
})
if err != nil {
    return err
}

mux.Handle("/media/", authenticate(media.Handler()))
go func() {
    if err := media.Run(appContext); err != nil && !errors.Is(err, context.Canceled) {
        log.Print(err)
    }
}()
```

宿主默认走 OSS 内网端点，外网开发可指定 `OSSConfig.Endpoint`。`UploadEndpoint` 是浏览器直传域名。`FCConfig` 默认调用同地域的 `vora-verify` 和 `vora-transcode`，自定义函数名时分别设置 `VerifyFunction` 和 `TranscodeFunction`。

`OSSConfig.Credential` 留空时使用阿里云默认凭据链。长时间运行的宿主应使用能自动续期的凭据提供方，例如 ECS 实例 RAM 角色。直接传入的固定 STS 三元组到期后无法自行续期。每个 `Media` 实例在 OSS 操作、分片签名和 FC 调用之间串行获取凭据，云请求仍可并发。自定义提供方若不支持并发访问，请为每个实例单独创建。

凭据提供方必须返回非空的 AccessKey ID 和 Secret。使用[临时凭据](https://help.aliyun.com/zh/cli/temporary-security-credentials-sts-token)时还需返回同一会话的 SecurityToken，并正确标注凭据类型。宿主会在签发 URL 或发起云调用前检查密钥是否齐全，显式 STS、角色凭据及 ID 以 `STS.` 开头的凭据还会检查令牌。

分片 URL 最长有效 15 分钟，受上传会话和签名用 STS 凭据的剩余有效期限制。若 OSS 对分片 PUT 返回 403，SDK 会为该片重新申请签名并有限重试。持续出现 403 时检查宿主凭据来源、角色权限和系统时钟。日志中不要记录签名 URL 或安全令牌。

共享 CDN 域名已启用阿里云方式 A 鉴权时，按[双签配置](../deploy/cdn/README.md)设置 `CDNConfig.TypeAKey` 和 `TypeATTL`，并核对 HLS 自动签名。默认只签发 Vora 目录票据。

`appContext` 是应用生命周期上下文。至少一个宿主运行调度循环，多实例共享 PostgreSQL 任务队列。每次 `Run` 启动四个工作协程，空闲时共用一个轮询计时器，默认间隔两秒。本机提交分片清单、持有验证或重转码任务后主动唤醒调度，其他实例通过轮询领取任务。

应用负责登录、跨域、CSRF 和请求限流。跨域上传时，应用的 Authorization 和 Cookie 不会转发到 OSS。关闭应用时先取消运行上下文，等待调度器退出，再关闭宿主持有的连接池。完整示例见 [main.go](../cmd/example/main.go)。

| 宿主转发给 Handler 的路径 | `Config.BasePath` | SDK 的 `baseURL` |
| --- | --- | --- |
| `/media/assets` | 留空 | `/media` |
| `/api/files/assets` | `"/api/files"` | `/api/files` |
| 对外 `/api/files/assets`，宿主剥离前缀后转发 `/assets` | `"/"` | `/api/files` |

每个 Handler 仅注册配置的路径。路由前缀必须是绝对路径，不能含通配符、查询串或路径跳转。

## 身份与授权

实现 `Authorizer` 的两个方法。未提供策略会拒绝初始化，主体或空间为空会拒绝请求。身份应从宿主已经验证的上下文读取。

[可执行策略示例](../example_test.go)展示了 `Principal` 和 `Allow` 的完整实现。使用 `vora.ActionRead` 等常量进行判断，下面列出对应的动作值。

| action | 授权范围 |
| --- | --- |
| `upload` | 当前主体自己的上传会话，包含免传和重试 |
| `usage` | 当前空间的总容量、已使用和预留字节，建议仅管理员可读 |
| `list`、`read` | 列表入口与单条可见性。列表按可读条目计数和分页 |
| `update`、`reuse` | 修改名称和业务元数据，或复用已就绪原件创建独立媒资。复用同时需要上传权限 |
| `refs`、`bind`、`unbind` | 引用可见性及绑定操作，目标包含具体业务引用 |
| `play`、`cover`、`download` | 分别签发播放、封面及原件下载地址 |
| `offline`、`publish`、`trash`、`restore`、`purge` | 下架、发布、放入回收站、恢复、彻底清除 |
| `retry`、`transcode` | 重试失败转码、强制生成新版本，建议仅授予可信管理者 |

策略应默认拒绝未知操作。按空间执行的操作传入空 Target，单条操作含 `AssetID` 和 `OwnerID`。修改、生命周期和业务引用操作都要求 `read` 及对应动作权限。复用还会校验新媒资的可读性。播放、封面与下载独立授权。下载授权可读取完整原件，切勿仅凭播放权授予下载或复用权。

Vora 在调用授权策略前会释放自己取得的查询连接。修改时再按空间和所有者核对锁定行，复用时先检查拟创建的媒资 ID 和所有者。`WithTx(tx)` 使用宿主已经打开的事务，宿主需避免在回调里等待同一个连接池或事务持有的行。建议在认证中间件预加载权限。

## 常用接口

以下 HTTP 路径相对 `BasePath`，`{id}` 表示对应资源的 ID。Go 方法的第一个参数是 `context.Context`。

| Go 方法 | HTTP |
| --- | --- |
| `StartUpload(UploadRequest)`、`GetUpload(id)`、`CancelUpload(id)` | `POST /uploads`、`GET /uploads/{id}`、`DELETE /uploads/{id}` |
| `CancelUploadRequest(requestID)` | `DELETE /upload-requests/{requestId}`，创建应答丢失时按请求标识取消 |
| `ProveUpload(id, UploadProof)` | `POST /uploads/{id}/proof` |
| `ListParts(id)`、`SignParts(id, numbers)` | `GET` 或 `POST /uploads/{id}/parts` |
| `CompleteUpload(id, parts)`、`RetryUpload(id)` | `POST /uploads/{id}/complete` 或 `/retry` |
| `Usage()` | `GET /usage` |
| `List(AssetQuery)`、`Browse(AssetQuery, cursor)` | `GET /assets`，使用 `cursor` 选择游标分页 |
| `Get(id)`、`Update(id, AssetChanges)` | `GET` 或 `PATCH /assets/{id}` |
| `Reuse(id)`、`Offline(id)`、`Publish(id)`、`Trash(id)`、`Restore(id)` | `POST /assets/{id}/{reuse,offline,publish,trash,restore}` |
| `Purge(id)` | `DELETE /assets/{id}`，仅限回收站内的媒资 |
| `RetryTranscode(id)`、`Transcode(id)` | `POST /assets/{id}/retry` 或 `/transcode` |
| `References(id)`、`Bind(id, ref)`、`Unbind(id, ref)` | `GET /assets/{id}/refs`、`POST /assets/{id}/bind` 或 `/unbind` |
| `Authorize(id, purpose)` | `POST /assets/{id}/{play,cover,download}`，对应 `ActionPlay`、`ActionCover`、`ActionDownload` |

### 上传重试与取消

`UploadRequest.RequestID` 对应 JSON 的 `requestId`。为每次新建生成随机 16 字节的小写十六进制串，重试原样复用。SDK 自动处理。省略该字段时，每次请求都会新建。

- 幂等键按空间和主体隔离。重复请求先返回原会话的当前状态，即使它已经占满容量。相同键必须使用相同的文件名、大小和 `skipProof`，否则返回 `409 request_mismatch`。
- 重放不会重发已消费的挑战。取消后返回 `canceled`，过期且尚未清理的在途会话返回 `410 expired`。完成的会话可取回原有 `assetId`。终态历史在到期超过 7 天后分批清除，清除后不再提供幂等保障。
- 已获会话 ID 时调用 `CancelUpload`。响应丢失时可调用 `CancelUploadRequest`，与正在创建的请求共用预留锁。不存在、已取消或已完成均视为成功，已创建的媒资仍按正常生命周期管理。

`CompleteUpload` 提交分片清单，合并与校验由调度器执行。`GetUpload` 返回 `done` 后，通过 `AssetID` 获取媒资。音视频可能仍处于 `processing`。上传合并或校验失败时仅在 `Retryable` 为真时调用 `RetryUpload`。已入库的音视频用 `RetryTranscode` 重试失败配方，`Transcode` 主动请求新版本。两者都会影响共用该配方的空间。已有重试正在进行或已成功时，重复重试只返回当前状态。

### 元数据更新

`AssetChanges` 只替换提供的字段。省略 `metadata` 保留原值，传入空对象清空。元数据上限 32 KiB，最多嵌套 64 层（含根对象），科学计数法还会计入指数展开预算。JSON 字符串不能含 NUL。Go 读取的元数据数字为 `json.Number`，可按需调用 `Int64()` 或 `Float64()`。浏览器使用 JavaScript 数字，超出安全整数范围的业务 ID 应传字符串。

## 查询和分页

```go
query := vora.AssetQuery{Kind: vora.KindAudio, State: "ready", Limit: 20}
page, err := media.Browse(ctx, query, "")
```

按创建时间和 ID 降序排列。省略 `Kind` 查询全部类型，省略 `State` 排除回收站，`State: "trashed"` 只显示回收站。`Q` 用于按名称搜索，`Limit` 默认 30，最大 200。宿主每批最多读取 1,024 个候选目标，只加载本页可见媒资的完整信息。

| 分页方式 | Go 调用 | 适用场景 |
| --- | --- | --- |
| 页码 | `media.List(ctx, query)` | 按 `Offset` 和 `Limit` 跳页。计算精确 `Total` 需要鉴权所有匹配项 |
| 游标 | `media.Browse(ctx, query, cursor)` | 连续加载更多。找到下一条可见记录后停止鉴权，省去精确计数 |

游标首页传空字符串，后续传上页的 `NextCursor`，为空时结束。HTTP 对应 `GET /media/assets?cursor=&limit=20`，不同时传 `offset`。每页重新检查当前空间和权限，更改筛选条件时从首页开始。即使上页末条媒资已被清除，仍可从原位置继续。

## 业务引用

把业务数据与媒资引用写入同一个事务。`WithTx` 接收 `github.com/jackc/pgx/v5` 的 `pgx.Tx`，由宿主控制提交或回滚。下面用 `pgx.BeginFunc` 在回调返回错误时自动回滚。

```go
return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
    if err := saveArticle(ctx, tx, articleID, assetID); err != nil {
        return err
    }
    ref := vora.Reference{Type: "article", ID: articleID, Slot: "cover"}
    return media.WithTx(tx).Bind(ctx, assetID, ref)
})
```

同一组引用可重复绑定。删除或替换业务引用时，在同一事务中调用 `Unbind` 解除旧引用。删除媒资前会锁定媒资并检查全部引用，即使有些引用对调用者不可见也会拒绝删除。错误码 `in_use` 只附带有权查看的引用。只有明确登记过的业务关系受保护。

## 容量和时限

| 配置 | 默认值 | 范围 |
| --- | --- | --- |
| `MaxBytes`、`PartSize` | 5 GiB、8 MiB | 最多 10,000 片，单批最多签发 16 个分片 |
| `MaxOpenUploads`、`UploadTTL` | 20、24 小时 | 每个空间中的单个主体 |
| `MaxProofs` | 8 | 全库同时执行的云端持有验证 |
| `MaxProofsPerHour`、`ProofBytesPerHour` | 100 次、50 GiB | 每个空间中的单个主体，超额回到正常上传 |
| `SpaceQuotaBytes` | 0，表示不限 | 每个空间按逻辑原件大小计量，含回收站与上传预留 |
| `TrashTTL` | 30 天 | 恢复后保持下架，重新发布需具备可用产物 |
| `Profile` | `hls-v5` | 标识同一套[转码配方](../deploy/fc/README.md#课程转码参数)，最长 128 字节，切换前先排空旧任务 |
| `PollInterval` | 2 秒 | 空闲领取与初始轮询间隔，长转码会降低查询频率 |

共用同一个 schema 的实例应设置相同的配额与限额。名额或容量不足时，宿主会尝试清理一批过期会话再复核。正在合并或校验的会话继续预留容量。物理原件按可信摘要与大小去重。

[FC 模板](../deploy/fc/README.md)的 `MaxMediaSeconds` 默认 7200 秒。视频的画面和选中音轨都要符合上限。显式设置 `0` 可关闭时长限制。请将 `Config.Profile` 和转码函数的 `VORA_PROFILE` 同步配置。

下架和撤权阻止新签发。已有播放链接的有效期为两倍片长加 15 分钟，最短 1 小时、最长 6 小时。下载和封面链接有效期为 30 分钟。共享产物发布与延迟回收详见[架构与不变量](architecture.md)。
