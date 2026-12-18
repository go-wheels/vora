# Vora

可嵌入 Go 应用的私有媒资库，支持音频、视频和通用附件。浏览器分片直传 OSS，函数计算负责内容校验和转码，CDN 鉴权分发。Go 宿主只处理权限、元数据、签名和任务调度。

复用宿主的 PostgreSQL 和 `net/http`，无需 Redis、独立队列或管理服务。相同原件经服务端校验后全局去重，同一原件和转码配方共享播放产物。各空间独立管理名称、引用、授权与逻辑容量。

## 从哪里开始

| 我要做什么 | 入口 |
| --- | --- |
| 先在本地验证，无需云账号 | [测试与运营](docs/operations.md) |
| 核对交付物、灰度上线与回退 | [发布检查](docs/operations.md#发布检查) · [队列与告警](docs/operations.md#队列与告警) |
| 运行本机示例，使用真实云资源 | [示例启动与环境变量](cmd/example/README.md) |
| 接入已有应用 | [Go 宿主](docs/go.md) · [TypeScript SDK](web/README.md) |
| 配置云资源 | [OSS、RAM 与 CORS](deploy/aliyun/README.md) · [FC 与 FFmpeg](deploy/fc/README.md) · [CDN 与 EdgeScript](deploy/cdn/README.md) |
| 了解持有证明、并发去重、任务恢复和回收 | [架构与不变量](docs/architecture.md) · [表结构](schema.sql) |

**一个私有桶和一个 CDN 域名均可与其他业务共用。** 用 `OSSConfig.Prefix` 在两处保留同一目录，默认是桶内的 `vora/` 和 CDN 的 `/vora/`。宿主、FC、RAM、生命周期规则与 EdgeScript 必须使用同一前缀。浏览器直传使用独立的 OSS HTTPS 域名。上线前检查共享域名的回源、缓存、改写规则和其他写入者权限。

## 媒资能力

FC 根据已合并的原件内容和媒体流确定类型。上传方只提供文件名、大小和上传选项。重命名、更新业务元数据以及复用媒资都不会改变原件类型。

| Go 的 `Asset.Kind` | JSON / SDK 的 `kind` | 处理与分发 |
| --- | --- | --- |
| `vora.KindAudio` | `audio` | MP3、WAV、FLAC、AAC（ADTS）、M4A、Ogg/Opus、纯音频 WebM 等。生成一档 48 kHz AAC-LC HLS。单声道保留单声道，目标 80 kbps。其余输出双声道，目标 128 kbps。忽略内嵌专辑图片 |
| `vora.KindVideo` | `video` | 生成最多三档 H.264 HLS 和 JPEG 封面。[课程转码配方](deploy/fc/README.md#课程转码参数)按画面复杂度分配码率，最高 1080p，保留常见录屏的原尺寸。首条音轨按上述 AAC 规格编码，按画面时长补静音或裁尾。支持无声视频 |
| `vora.KindFile` | `file` | 通用附件，仅分发原件。图片和文档暂不单独分类、处理或预览 |

默认配方 `hls-v6` 对独立音频和视频首条音轨做[课程响度归一化](deploy/fc/README.md#课程响度归一化)，目标为 −18 LUFS。整节课使用固定增益，各清晰度共用处理结果，保留讲师的语气和停顿。原件和播放器音量设置不变。

`duration`（秒）、`width`、`height`、`sampleRate`（Hz）和 `channels` 描述原件，缺少的属性为 0。音频和视频共用 `vod/` 目录规则、播放授权与续签机制。所有类型都支持原件下载、去重、业务引用和回收，只有视频可签发封面地址。

## 接入示例

Go 1.26+ 和 PostgreSQL 13+。模块路径为 `github.com/go-wheels/vora`，宿主提供 pgx/v5 连接池和 `vora.Authorizer`。部署时用 `vora.InitSchema` 初始化表和索引。运行时使用权限更小的数据库账号。

```go
if err := vora.CheckSchema(appContext, pool); err != nil {
    return err
}
media, err := vora.New(vora.Config{
    DB: pool, Authorizer: policy,
    OSS: ossConfig, FC: fcConfig, CDN: cdnConfig,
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

宿主负责认证、CSRF 防护与请求限流。至少一个实例运行 `media.Run`。示例中的 [policy](example_test.go) 从已认证的上下文读取身份，未明确允许的操作一律拒绝。完整的配置和进程退出处理见[示例宿主](cmd/example/main.go)。

使用 Node.js 24 构建浏览器 SDK。在项目根目录运行 `npm --prefix web ci` 和 `npm --prefix web run build`。在前端应用中用 `npm install /absolute/path/to/vora/web` 或安装打包后的 tgz。

```ts
import { createVora } from '@vora/sdk'

const media = createVora({
  baseURL: '/media',
  resumeScope: JSON.stringify([spaceId, userId]),
})

const task = media.upload(file)
task.on('progress', ({ phase, loaded, total }) => render(phase, loaded / total))
const asset = await task.result

if (asset.kind === 'audio' || asset.kind === 'video') {
  const element = asset.kind === 'audio' ? audioElement : videoElement
  const player = await media.attach(element, asset.id)
  // 卸载页面时调用 player.destroy()
}
```

SDK 自动生成上传创建请求的幂等标识。默认先算持有证明，`media.upload(file, { skipProof: true })` 可直接开始传片。重新选择同一文件可继续上传或重试保留的合并及校验任务。SDK 返回的 `Asset` 不包含物理存储键、全局内容摘要或其他空间的信息。

## 开发版接入注意事项

当前 Go API 使用 `vora.Action`、`UploadRequest`、`AssetQuery` 和独立的生命周期方法。HTTP 默认挂载于 `/media`，若宿主已剥离路由前缀，显式设置 `BasePath: "/"`。完整操作对照见 [Go 接入](docs/go.md)。

当前 [schema.sql](schema.sql) 使用 `vora_uploads.request_id`、`skip_proof` 和 `vora_jobs.multipart_id`。宿主、SDK、FC 与表结构应配套部署，转码任务携带 `Profile` 供 FC 校验。音视频时长默认上限为两小时，详见 [FC 配置](deploy/fc/README.md)。初始化不会自动升级旧表或搬迁对象。结构不匹配的开发环境请使用独立的新 schema 和空存储前缀，保留原数据及目录保护。
