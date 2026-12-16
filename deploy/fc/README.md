# 在函数计算部署 Vora

两个函数共用一个 Linux amd64 镜像。函数只接受宿主签名调用的 `InvokeFunction` 事件。请勿创建 HTTP 触发器或把容器端口暴露到公网。

## 构建镜像

在仓库根目录执行以下命令，并将镜像名换成同地域阿里云容器镜像服务 ACR 的实际仓库和不可变版本标签。

```sh
IMAGE=registry.cn-hangzhou.aliyuncs.com/example/vora-fc:1
docker build --platform linux/amd64 --provenance=false -f deploy/fc/Dockerfile -t "$IMAGE" .
docker push "$IMAGE"
docker buildx imagetools inspect "$IMAGE"
```

部署前核对仓库中的镜像清单。Docker Buildx 可能为单平台构建附加标记为 `unknown/unknown` 的证明清单，部分 FC 环境无法识别。上面的构建命令仅对该镜像关闭构建证明。已有带证明的构建时，也可使用支持 `--platform` 的 Docker 将同一构建推送为独立标签的单平台镜像，再核对摘要。不要覆盖正在使用的标签。详见[阿里云镜像格式排查说明](https://www.alibabacloud.com/help/en/functioncompute/custom-image-deployment-fails-with-platform-of-image-is-unknown-unknown)。

构建使用 BuildKit 缓存 Go 模块和编译结果，按 [FFmpeg 官方发布密钥](https://ffmpeg.org/download.html) 验证 8.0.4 源码签名，启用 libx264 和 AAC。运行镜像以非 root 身份执行本地媒体回归测试，任一测试失败都会中断构建。校验和转码函数应部署同一版本的镜像。更新 FFmpeg 时重跑这些测试。

## 创建函数

1. 在同地域 OSS 桶中为 Vora 预留一个独立的私有目录，默认 `vora/`。桶可以与其他业务共用，所选目录不能与已有资源重叠。选择从未启用过版本控制的桶，以便 OSS 执行 `x-oss-forbid-overwrite`。将[生命周期模板](../aliyun/lifecycle.xml)中的原件分片清理和 `vora/task/` 的 7 天过期规则合并到现有规则中。
2. 按 [RAM 示例](../aliyun/) 创建两个信任 FC 的角色。两个角色都可读取 `vora/original/*` 并写入 `vora/task/*.json`。只有转码角色可写入 `vora/vod/` 和 `vora/cover/`。禁止 [CDN 回源角色](../cdn/README.md)读取任务结果。函数只使用 [FC 动态注入的临时凭证](https://help.aliyun.com/zh/functioncompute/context-and-log-format-1)，缺少任意一项角色凭据时拒绝处理。无需配置长期密钥和数据库连接。
3. 在 OSS 所在地域通过资源编排 ROS 控制台导入 [ros.yaml](ros.yaml)。`Image` 填写镜像地址，企业版 ACR 同时填写 `AcrInstanceId`。`Bucket`、`Prefix` 对应宿主的桶名和目录，模板将它们注入两个函数的 `VORA_BUCKET` 和 `VORA_PREFIX`。角色 ARN 分别填入 `VerifyRole`、`TranscodeRole`。部署后核对两个函数已启用[异步任务模式](https://help.aliyun.com/zh/functioncompute/asynchronous-task)，应用层重试次数为 0，单实例并发为 1，无预留实例，公网访问关闭。

使用自定义目录时，例如 `team/media/`，请同步替换宿主、ROS 参数、RAM 策略、生命周期规则和 EdgeScript 中的默认前缀。每段仅允许英文字母、数字、下划线和连字符，含末尾斜线总长不得超过 128 字节。函数在访问 OSS 前核对任务前缀和本地配置，缺失或不匹配的任务会被拒绝。

### 转码配方

ROS 参数 `Profile` 设置转码函数的 `VORA_PROFILE`。留空时，函数使用镜像内置的配方名，宿主 `Config.Profile` 留空时也使用[同一默认值](../../internal/protocol/protocol.go)，当前为 `hls-v4`。自定义配方名最多 128 个 UTF-8 字节，不允许全空白或 NUL。该标识声明镜像实现的编码方案，修改它不会改变 FFmpeg 参数。调整编码策略时，请先[排空旧任务](../../docs/architecture.md)，再同步更新镜像与宿主，检查存量环境变量是否覆盖了默认值。

只有转码事件携带 `profile`。函数收到结构合法但配方与部署不一致的任务时，仅向私有 `task/` 写入 `profile_mismatch` 失败结果，不读取原件或生成产物。FC 显示本次调用成功，宿主记录转码失败并保留已发布版本。核对镜像、宿主与转码函数的配方后，用匹配原规格的宿主调用 `RetryTranscode`。

### 时长限制

ROS 参数 `MaxMediaSeconds` 同时设置两个函数的 `VORA_MAX_MEDIA_SECONDS`，默认 `7200` 秒（两小时）。省略环境变量也使用该上限。可按业务填写非负整数秒，显式填 `0` 关闭时长限制。更新已有函数时请核对两个函数的实际环境变量，旧配置中的 `0` 仍会关闭限制。

函数校验原件时长，转码时按每档切片编号限制写入数量，并在发布前复核每档清单的累计时长。允许 0.1 秒编码及舍入误差。超限任务返回 `duration_limit`，不会发布截短版本。该设置控制新任务的处理成本，不追溯限制已发布产物的播放和复用。

| 函数 | 任务 | 起始规格 | 超时 |
| --- | --- | --- | --- |
| `vora-verify` | `verify` 完整散列和探测，`prove` 持有校验 | 1 vCPU / 1 GB | 1 小时，持有校验单独限制 110 秒 |
| `vora-transcode` | `transcode` 音视频 HLS 和视频封面 | 4 vCPU / 4 GB | 24 小时 |

从任务开始计时，持有验证、原件校验、转码的处理预算分别为 110 秒、3590 秒、86370 秒。最后写入任务结果及其重试的截止时间为对应处理预算再加 5 秒。请求被取消时，中继会关闭本地连接，等待在途读取和分片上传结束后再退出。

## 数据路径与验收

函数按本地配置将任务中的相对键 `original/<对象 ID>` 映射到 `vora/original/<对象 ID>`，从同地域内网读取，用 ETag 锁定当前任务内的读取。浏览器文件名、外链与签名 URL 均不会进入 FFmpeg。探测限制在 90 秒内，最多读取 32 个流。支持常见的 MP3、WAV、FLAC、AAC（ADTS）、M4A、Ogg/Opus、WebM/MKV、MP4/MOV、AVI、TS、MPEG、FLV 和 ASF。实际类型由原件内容和媒体流决定。音频内嵌的专辑图片不算视频流。图片、文档等通用附件仅校验入库。

MP3、裸 ADTS 的码率估值可能失准，部分 WebM 录音没有时长。校验 MP3、裸 ADTS 和缺少时长的纯音频时，函数在同一探测时限内顺序读取首条音轨的音频包测量时长，转码阶段跳过该测量。带 ID3 标签的文件按探测确认的容器和音视频轨道确定 MIME。只有裸 MP3 或 AAC 帧头特征且 FFprobe 无法识别的二进制内容按通用附件入库。

浏览器录制的 WebM 视频可能缺少时长，带音轨的 MKV 和 WebM 也可能只有整段容器时长。无法确定所选轨道时长时，校验和转码各在 90 秒探测期限内额外扫描一次媒体包。FFprobe 同时测量画面和首条音轨的时间范围，逐包处理，不保存整张包表。大于 8 MiB 的此类素材会增加原件读取量。

对于不超过 8 MiB 的待探测媒体，校验和转码各自在本次调用中缓存原件，正常情况下每次调用只需一次 OSS GET。大文件、通用附件和持有验证保持流式读取。读取时若连接中断或响应提前结束，每个读取区间最多从已接收位置续读两次，沿用原件的 ETag 和区间终点。对象发生变化时返回 `source_changed`，持续断流交由宿主重试。

转码通过随机路径的进程内回环 HTTP 服务读取 Range。每个任务复用一个缓冲区，逐片接收并上传到 OSS，无需将整个源文件或全部输出放入临时盘。单片超过 16 MiB 时返回 `output_limit`，宿主停止自动重试。可用 `go test -run '^$' -bench BenchmarkSegmentRelay -benchmem ./internal/worker` 测量本机中继的内存分配与吞吐量，该测试不调用 OSS 或 FFmpeg。

- 音频使用单档 AAC-LC，目标码率 128 kbps、采样率 48 kHz、双声道。主清单只引用 `v0/index.m3u8`，不生成视频流和封面。`sampleRate` 和 `channels` 记录原件的采样率与声道数。
- 视频宽高各不超过 8192，单帧解码像素数上限为 8192 × 4320，支持 90 度整数倍旋转。先将帧率限制在 30 fps 以内，减少高帧率素材的缩放开销，再按 480p / 800 kbps、720p / 1800 kbps、1080p / 3500 kbps 编码，竖屏互换宽高。略过会放大的档位，小于首档的画面按原尺寸向下取偶数。
- `hls-v4` 以第一帧画面为播放起点。各档禁用 B 帧，使首帧的解码与显示时间一致。视频音轨去掉 AAC 编码器的首个预热包，避免 hls.js 起播时跳过开头。这样会降低部分素材在相同码率下的压缩效率。独立音频的编码流程不变。
- 输出帧率低于 20 fps 时将音视频交织缓冲的时间上限设为 30 秒，避免低帧率录屏的音频提前写入前一片。验收时应独立检查各档切片中的音视频起始时间，连续播放可能掩盖切档或拖动时的缺音。
- 启用时长限制时，分别检查选中的视频轨和第一条音轨。音轨早于首帧的部分会被裁掉，晚于首帧的部分在开头补静音，保留声音相对画面的位置。再按画面时长补静音或裁去音频尾部。音轨编码为 AAC 128 kbps，静音源不补音轨，原件不变。

宿主和函数都校验事件 ID 为 32 位小写十六进制字符串。FC 异步任务 ID 为 `vora-<事件 ID>`。转码使用本次事件 ID 作为版本，音视频产物写入 `vora/vod/<版本>/`，视频另写入 `vora/cover/<版本>.jpg`。

HLS 子清单使用从 `000000.ts` 开始连续编号的相对路径。FFmpeg 的 HTTP 请求可以乱序到达。中继等待写入结束后，再逐档核对清单与 OSS 已确认写入的切片是否一一对应，以及各档时间轴是否一致。重复写入、清单乱序、漏片、多余切片或意外档位都会中止发布。

所有预期产物写入后才会提交转码成功结果。重复写入 `vora/task/<事件 ID>.json` 时以首次提交为准，媒体文件发生写入冲突时中止转码。确定性输入错误在结果中以错误码返回，临时错误导致任务失败或缺失结果，由宿主负责重试与清理。查看任务状态时不要导出调用载荷或 `vora/task/` 中的私有指纹。

在预发布环境上传带内嵌封面的 MP3、单声道 WAV 和带音轨、尾部索引的 1080p 两小时样片（不超过 5 GiB）。核对音频原件参数、单档播放及拖动，确认只有视频生成 JPEG 封面和多档清单。检查每档的 6 秒切片边界、任务耗时、峰值内存和输出字节数，再按实测调整配额和并发。测试新版本时保留旧版目录至在途播放授权到期。
