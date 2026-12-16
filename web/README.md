# @vora/sdk

浏览器端 TypeScript SDK，提供无 UI 的上传任务、媒资操作和 HLS 播放。可嵌入已有页面，无需指定前端框架。

## 构建与接入

在 Vora 仓库的 `web/` 目录用 Node.js 24 运行 `npm ci` 和 `npm test`。测试会构建 SDK，在临时项目离线安装生成的压缩包，并核对许可、类型和各个入口。也可以单独运行 `npm run build`。开发时在应用目录执行 `npm install /path/to/vora/web`，交付时可在 `web/` 运行 `npm pack`，再从应用目录安装生成的 `.tgz`。

仓库的浏览器示例由配套 Go 示例同源提供，前端入口是 `example/index.html`。示例的 `/media` 会连接已配置的真实后端，选择文件即开始上传。示例和演示用的 hls.js 副本不会随 npm 包分发。

```ts
import { createVora, VoraError } from '@vora/sdk'

const media = createVora({
  baseURL: '/media',
  // 多账号共用同一浏览器时，使用租户和用户的稳定标识隔离断点
  resumeScope: JSON.stringify([tenantId, userId]),
})

const task = media.upload(file)
const unsubscribe = task.on('progress', ({ phase, loaded, total }) => {
  renderProgress(phase, loaded, total)
})
// 可把 task.pause()、task.resume()、await task.cancel() 绑定到按钮

try {
  const asset = await task.result
  if (asset.kind === 'audio' || asset.kind === 'video') {
    const element = asset.kind === 'audio' ? audioElement : videoElement
    const player = await media.attach(element, asset.id, { onError: showError })
    // 组件卸载时调用 player.destroy()
  }
} catch (error) {
  if (!(error instanceof VoraError && error.code === 'canceled')) showError(error)
} finally {
  unsubscribe()
}
```

`baseURL` 填写业务 API 根路径或 HTTPS 地址，不带查询串和片段。可从 `@vora/sdk` 导入 `Vora` 作为客户端类型。

按需使用时，可分别从 `@vora/sdk/upload`、`@vora/sdk/assets`、`@vora/sdk/player` 导入 `createUploader`、`createAssets`、`createPlayer`。三者接收相同的配置，分别返回 `upload` 函数、`assets` 对象和 `attach` 函数。打包器需保留模块 Worker 资源。若打包器没有复制 Worker，可将 `@vora/sdk/hash-worker.js` 对应文件复制到同源静态目录，并配置 `workerURL`。

## 上传与恢复

- 默认在 Worker 内单次流式读取整个文件，同时计算候选索引和本次挑战证明。服务端验证通过后直接返回媒资。缺少匹配项时按服务端指定大小分片，文件内容只通过签名 PUT 发往 OSS。
- `media.upload(file, { skipProof: true })` 可以跳过预先整文件读取，直接分片上传。此模式在浏览器逐片计算 SHA-256 用于恢复，服务端仍会校验入库文件。
- `concurrency` 默认为 4，可设为 1 至 16。每批最多申请 16 个分片地址。当本批分片都已分配且有空闲并发名额时，SDK 即可申请下一批地址，无需等待最慢的分片完成。
- `requestTimeoutMs` 默认 30,000 毫秒，涵盖单次业务 API 请求的凭据获取、网络请求和响应体读取。`partTimeoutMs` 默认 900,000 毫秒，限制一次 OSS PUT。分片较大或上行较慢时可调长。超时错误码为 `timeout`。时间参数均为 1 至 2,147,483,647 的整数毫秒。
- 网络错误、超时、408、429 和 5xx 对查询、创建上传会话、证明、分片签名、PUT、合并、校验重试及 CDN 授权最多退避重试 3 次。PUT 遇到 403 也会重签。修改媒资、复用、绑定等业务写操作不自动重放。
- 新会话请求使用随机 `requestId`。SDK 在发起请求前保存这个标识，收到响应后改为保存会话 ID。若首次响应丢失，重试、暂停续传和刷新后重选文件均可复用该标识。宿主按空间和主体识别重复请求，避免重复占用配额。浏览器无法持久化时仅保证当前任务内复用。
- 收到成功状态码后，若读取响应体时断网，SDK 按网络错误处理。完整响应的 JSON 格式错误会返回 `invalid_response`。HTTP 错误即使响应体读取失败也保留原状态码，主动取消会停止重试。
- `progress` 的 `loaded` 是当前阶段完成的字节数。`hashing` 反映本地校验进度，`uploading` 按成功分片累计。`verifying` 与 `processing` 表示正在等待服务端，`pollIntervalMs` 默认 1500。`result` 仅在 `ready` 时成功，上传暂停时为 `paused`。
- `await task.cancel()` 会停止传输并等待服务端取消未入库会话，已生成的媒资会保留。没有旧断点且创建请求尚未发出时，SDK 会直接取消。创建请求已经发出时，SDK 等待确认或超时。只要已取得会话 ID，哪怕还在查询旧断点的状态，SDK 也会按该 ID 取消。若创建响应丢失或断点只有请求标识，SDK 通过 `DELETE /upload-requests/{requestId}` 释放预留容量，不会为了取消而重新创建会话。
- 主动取消运行中的任务后，`task.result` 以 `canceled` 结束。若服务端清理失败，`cancel()` 也会抛错，原断点保留。未清理的会话由宿主在过期后回收。
- 上传失败后，若 `task.canDiscard` 为真，可让用户选择保留断点或调用 `await task.cancel()` 释放本次预留。清理失败可以重试。另一个任务正在使用该断点时会返回 `upload_busy`。文件不匹配或媒资已入库时不提供此操作。
- 页面卸载时调用 `task.detach()` 停止本地任务并释放锁，保留已写入的断点与服务端会话。运行中的 `task.result` 会以 `detached` 结束，应在捕获错误时忽略该状态。下次上传时重新选择原文件。
- 关闭页面后，按原方式重新选择同一文件。SDK 在 IndexedDB 的 `vora-upload` 数据库中按 API 地址、`resumeScope`、文件名、大小、最后修改时间和证明模式查找会话，保存候选索引和分片记录，不保存文件或签名链接。重选时复核整文件索引或跳过证明模式的已传片摘要，再按 OSS 列表补片。跳过证明时没有对应本地摘要或 ETag 不符的远端片会重传。
- 每个任务只读取一次已有分片记录。暂停后继续上传时，即使 IndexedDB 空间不足，SDK 也能在当前任务内复用已确认的分片。跳过证明模式下，若 OSS 缺片或 ETag 发生变化，重传会复用本次已校验的分片摘要。任务结束后释放内存记录。
- 文件内容与断点不符会报 `file_mismatch`。示例页允许重新选择原文件继续上传，或点击「放弃旧断点并重传」。后者使用 `{ resume: false }`，SDK 会先取消同一断点对应的未完成会话、释放预留空间，再创建新会话。取消请求失败时保留原断点，已入库的媒资不受影响。
- 恢复时以服务端状态为准。合并或验证因云故障中止时，重新选择原文件会对仍可重试的会话复核身份并重试该阶段。重选时若会话失效或已取消，SDK 会创建新会话。为恢复超过上传期限后仍在校验或已入库的会话，浏览器清理断点时保留 7 天宽限期。浏览器禁用持久化存储时仍可在当前页面上传，刷新后需重传。
- 入库后查询媒资遇到权限拒绝会保留断点。若服务端明确返回 `404 not_found`，SDK 会清除指向该媒资的断点并报告错误。只有再次选择文件才会新建会话。
- 暂停后调用 `resume()` 只继续已取得的原会话，失去访问权时会报错。切换账号或空间前请用 `detach()` 停止旧任务，使用新的 `resumeScope` 创建 SDK，再由用户选取文件。
- 同一断点同时只能有一个任务，暂停期间也会占用。重复上传返回 `upload_busy`。浏览器支持 Web Locks 时跨标签页生效，禁用时仅在当前页面生效，此时请避免跨页并发上传同一文件。

## 媒资管理

服务端根据原件内容确定 `asset.kind`。类型 `MediaKind` 包含 `audio`（音频）、`video`（视频）和 `file`（通用文件）。`list` 可按 `kind` 筛选，省略时返回全部类型。

`duration` 单位为秒，`width` 和 `height` 单位为像素。原件有音轨时，`sampleRate` 表示采样率（Hz），`channels` 表示声道数。没有对应信息时这些字段为 0。

```ts
const { items, total } = await media.assets.list({ kind: 'audio', q: '课程', state: 'ready', limit: 20 })
const copy = await media.assets.reuse(assetId)
const ref = { type: 'lesson', id: lessonId, slot: 'intro' }
await media.assets.bind(copy.id, ref)
```

需要页码和精确总数时使用 `list`，用 `offset` 指定起点，返回 `AssetPage`。大空间按需加载时可使用 `browse`，只检查到下一条可读记录，返回 `CursorPage`。首页省略 `cursor`，之后传上页的 `nextCursor`，没有该字段时结束。切换筛选条件或用户后从首页开始。向 `list` 传 `cursor` 或向 `browse` 传 `offset` 会在发请求前报 `invalid_query`。

```ts
const filter = { kind: 'audio', limit: 20 } as const
const first = await media.assets.browse(filter)
if (first.nextCursor) {
  const next = await media.assets.browse({ ...filter, cursor: first.nextCursor })
  render(next.items)
}
```

| 操作 | 方法 |
| --- | --- |
| 检索、详情和编辑 | `list(query)`、`browse(query)`、`get(id)`、`update(id, { name, metadata })` |
| 当前空间已用、预留和上限字节数 | `usage()` |
| 新建引用和管理绑定 | `reuse(id)`、`bind(id, ref)`、`unbind(id, ref)`、`refs(id)` |
| 上下架、回收和清除 | `offline(id)`、`publish(id)`、`trash(id)`、`restore(id)`、`purge(id)` |
| 音频和视频的重试和重新转码 | `retry(id)`、`transcode(id)` |
| 音频和视频播放、视频封面 | `play(id)`、`cover(id)` |
| 各类媒资的原件下载 | `download(id)` |

`list`、`browse`、`get`、`usage`、`refs`、`play`、`cover` 和 `download` 均可在最后传入 `AbortSignal`。例如切换详情页时可取消 `media.assets.refs(id, controller.signal)`。主入口和 `@vora/sdk/assets` 均导出分页类型、更新参数 `AssetChanges` 和容量结果 `Usage`。

使用 `(await media.assets.download(id)).url` 作为链接地址。CDN 根据签发时的媒资名称设置附件名，支持中文。直接使用完整 URL，避免拼接文件名或查询参数。重命名后重新申请链接即可获得新下载名。

原件入库后可从 `task.assetId` 获取媒资 ID。若 `task.result` 因 `asset_failed` 失败，原件已保存，可用 `media.assets.get(task.assetId)` 查询失败原因。排除故障后，对有 `error` 且不在回收站的音视频调用 `media.assets.retry(id)` 即可重试转码，无需再次上传。已下架的媒资重试成功后仍需手动调用 `publish(id)`。

`metadata` 按对象整体替换，传 `{}` 即可清空。超出 JavaScript 安全整数范围的业务 ID 请使用字符串。包含 BigInt 或循环引用的请求会在本地返回 `invalid_request`。

服务端错误通过 `VoraError.code`、`message` 和 `status` 传递。删除冲突时，`in_use` 错误的 `references` 仅包含当前用户有权查看的引用，即使为空也可能需要其他人先解除绑定。

## 播放与部署

- `media.attach(element, id)` 接收 `HTMLMediaElement`，音频使用 `<audio>`，视频使用 `<video>`。SDK 获取带有效期的播放地址，Safari 优先用原生 HLS，其余支持 MSE 的浏览器按需加载 hls.js。调用方控制是否播放。续签时重新加载并恢复时间与倍速，可能短暂缓冲。暂停时延至继续播放再续签。如浏览器限制自动恢复，可由用户再次点击播放。
- SDK 保留元素的 `preload` 设置。原生 HLS 在 `preload="none"` 下续签时，仅对仍在播放的元素主动调用 `play()` 开始载入新地址。元数据就绪后恢复进度与倍速，期间手动暂停会保持暂停。
- 首次绑定时若授权失败或取消，SDK 保留元素原有的播放源。同一元素再次绑定时会销毁旧的 SDK 播放器。若 hls.js 在加载或绑定媒体源时同步报告致命错误，`attach()` 会释放播放器并以 `playback_failed` 拒绝。异步播放错误通过 `onError` 回调传递，未配置时向元素派发 `voraerror` 事件。`destroy()` 清除定时器、播放器及媒体源。也可传入 `media.attach(element, id, { signal: controller.signal })`，切换元素或卸载组件时执行 `controller.abort()`，即使还在等待播放授权或加载 hls.js 模块也能取消。
- 面向现代 Chrome、Edge 和 Safari，要求支持模块 Worker、Web Crypto、AbortSignal.any 和文件流。生产使用 HTTPS，本地允许 HTTP 回环地址。CSP 需允许同源 Worker、必要的 OSS 和 CDN 连接及音视频媒体源，包括 MSE 用到的 `blob:`。
- `headers` 可传请求头或每次请求时取值的异步函数 `(signal?: AbortSignal) => Promise<HeadersInit>`。暂停上传、取消任务或销毁播放器时，SDK 会停止等待尚未返回的凭据。若多个请求共用一次凭据刷新，由宿主管理该刷新操作的生命周期。`credentials` 默认 `same-origin`。
- 应用的认证信息仅用于业务 API。OSS CORS 需放行页面来源、PUT、签名要求的请求头，并暴露 `ETag`。CDN 需允许页面跨域读取清单和切片。签名地址在过期前可用于访问，请勿记录或共享。
