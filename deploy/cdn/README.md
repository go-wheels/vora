# 共享 CDN 域名与目录签名

在 OSS 和加速域名上给 Vora 预留同一个目录，默认是 `vora/`。Go 通过 `OSSConfig.Prefix` 配置，示例程序读取 `VORA_PREFIX`。域名可以复用，`CDNConfig.Host` 只填小写主机名，如 `cdn.example.com`。上传仍走直连 OSS 的端点。

| 请求路径示例 | [vora.es](vora.es) 的处理 |
| --- | --- |
| `/vora/v1/<kid>/<exp>/<mac>/vod/<版本>/master.m3u8` | 校验通过后改写为 `/vora/vod/<版本>/master.m3u8` |
| `/vora/v1/<kid>/<exp>/<mac>/original/<对象 ID>/<nameHex>` | 验签后设置下载名，改写为 `/vora/original/<对象 ID>` |
| `/vora`、`/vora/`、`/vora/original/…`、`/vora/vod/…`、`/vora/cover/…`、`/vora/task/…` | 拒绝直访，返回 403 |
| `/images/…`、`/vora-static/…`、`/v1/…`、`/api?q=/vora/` | 返回未命中，交给已有规则，不改写路径或响应头 |

自定义目录时，例如 `apps/team-a/`，同步设置宿主、FC、RAM、生命周期和脚本顶部的 `vora_prefix`。此时票据从 `/apps/team-a/v1/` 开始，`/apps/team-b/` 不受影响。每段只用英文字母、数字、下划线和短横线，以单个斜杠分隔，不带开头斜杠，含结尾斜杠最多 128 字节。宿主与脚本均会补齐结尾斜杠，空值默认使用 `vora/`。接入前确认目录与已有路径没有重叠。更换配置不会搬运已有对象，原目录仍需保护。

## 请求处理与签名

Go 在检查媒资状态和宿主权限后签发 HTTPS 链接。链接可由持有者使用至到期，下架或撤权会阻止新签和续签。公开路径为 `/<prefix>v1/<kid>/<exp>/<mac>/<scope>/<ref><tail>`，其中 `prefix` 已包含末尾斜杠。时间戳 `exp` 为 10 位 UNIX 秒，节点时间达到该值时拒绝新请求。对象 ID 与版本均为 32 位小写十六进制。

签名使用原样的 ASCII 密钥文本计算 [HMAC-SHA256](https://help.aliyun.com/zh/cdn/user-guide/cipher-algorithm-functions)，输出 64 位小写十六进制。

- 播放和封面签名原文为 `host|v1|kid|exp|prefix|scope|ref`，其中 `scope` 为 `vod` 或 `cover`，`ref` 为版本 ID。
- 下载签名原文为 `host|v1|kid|exp|prefix|original|ref/nameHex`，其中 `ref` 为原件对象 ID。替换或删除文件名会使签名失效。

脚本在查缓存之前检查整个保留目录，同时检查[边缘路径和原始请求](https://help.aliyun.com/zh/cdn/user-guide/edgescript-built-in-variables)。对含转义、点段、反斜杠或重复斜杠的路径做额外检查，[解码](https://help.aliyun.com/zh/cdn/user-guide/miscellaneous-functions)只用于识别应拦截的别名。原始路径必须完全符合签名格式并与节点路径一致。默认拒绝所有查询串。脚本从本地配置取前缀参与验签和改写。

| 用途 | 验签后的缓存与 OSS 路径 | 有效期 |
| --- | --- | --- |
| 音视频播放 | `/vora/vod/<版本>/master.m3u8`、同版本 `v0` 至 `v2` 下的 `index.m3u8` 和六位十进制编号的 `.ts` 文件 | 时长的两倍加 15 分钟，最短 1 小时，最长 6 小时 |
| 视频封面 | `/vora/cover/<版本>.jpg` | 30 分钟 |
| 原件下载 | `/vora/original/<对象 ID>`，强制作为附件下载 | 30 分钟 |

音频与视频都用 `play` 申请 HLS 链接，音频只生成 `v0` 一档。主清单使用相对地址 `v0/index.m3u8`，子清单引用 `000000.ts`，播放器解析后自动保留签名目录。脚本对白名单中的后缀逐个检查。视频切换码率沿用原签名，切换版本、用途或目录需重新授权。宿主只为视频签发 `cover`，下载任意原件都需要独立的 `download` 权限。

### 已开启阿里云 URL 鉴权方式 A 的共享域名

若已有域名要求[方式 A](https://help.aliyun.com/zh/cdn/user-guide/type-a-signing)，仅有目录签名的请求仍会被拒绝。保留原有域名鉴权，按以下步骤启用双签。未使用方式 A 的域名保持默认配置即可。

1. 核对域名的[鉴权配置](https://help.aliyun.com/zh/cdn/user-guide/configure-url-signing)。需要使用标准参数 `auth_key`、UID `0` 和 HLS 自动签名（`auth_m3u8=on`）。清单中的相对链接会丢失入口查询串，CDN 必须分别为子清单和切片补签。变更共享域名设置前先评估对已有业务的影响。
2. 在宿主中同时设置 `CDNConfig.TypeAKey` 和 `TypeATTL`。密钥使用域名已有的 A 类密钥，与 Vora HMAC 密钥分开保管。有效期与域名一致，例如域名配置 1800 秒时填 `30 * time.Minute`。票据和 `expiresAt` 按两种有效期的较短值计算。
3. 将脚本顶部的 `vora_type_a` 设为 `true`。Go 对包含目录签名的完整外部路径追加 A 类签名。脚本只允许单个格式正确的 `auth_key`，并独立校验路径中的 HMAC。A 类签名的真伪由 CDN 检查，不能仅启用脚本开关。不要将 A 类密钥写入脚本、前端或日志。
4. 在模拟节点验证两级清单和切片。换票后确认链接仍可用且可命中同一媒体缓存，分别删除或篡改任一层签名均应被拒绝。若子链接未补签，请先核查域名设置，保留目录保护。

### 下载文件名

宿主在签发时从当前 Asset 取名，[清洗文件名](../../download.go)时只保留最后一段，处理控制字符、双向文本控制符、非法字符和设备名。空名称使用 `download`。按 UTF-8 字符边界限制为 180 字节，截短时保留不超过 16 字节的扩展名。清洗后的 UTF-8 字节编码为小写十六进制 `nameHex`。编码可逆，下载权限包含获取该名称的权限，日志中需隐藏完整票据。

验签成功后，边缘脚本将文件名逐字节转为百分号编码，在每次请求中覆盖 [Content-Disposition](https://www.rfc-editor.org/rfc/rfc6266#section-4.3) 的 `filename*` 参数，支持中文。只使用原件对象路径回源和缓存。不要把业务名称写入 OSS 元数据或为整个目录固定下载文件名。重命名后，新票据使用新名称，旧票据到期前仍使用签发时的名称。

## 接入已有域名

1. 备份已有域名配置，记录其他业务正常请求和拒绝请求的响应、缓存及实际源站。检查已有脚本、鉴权、回源、缓存键和跳转规则，确保其他路径不会映射到 Vora 的缓存或 OSS 目录。检查同桶其他域名、公开读策略和 [OSS 软链接](https://help.aliyun.com/zh/oss/user-guide/configure-symbolic-links)，尤其是回源角色能读取链接与目标两者的情况。目录隔离不提供浏览器同源隔离，应核对同域脚本、Cookie 和 Service Worker 的信任范围。
2. 在[控制台模拟环境](https://help.aliyun.com/zh/cdn/user-guide/use-the-console-to-configure-scripts)配置**请求处理开始**规则，置于可能跳过鉴权或重写路径的规则之前。使用 [vora.es](vora.es)，开启 Break。命中并验签通过时返回 `true`，终止本阶段后续脚本。目录外返回 `false`，保留其他业务的鉴权和处理逻辑。参见[执行机制](https://help.aliyun.com/zh/cdn/user-guide/how-edgescript-works)和[脚本监控](https://help.aliyun.com/zh/cdn/user-guide/es-monitoring)。
3. 与已有请求开始脚本合并时，将已有函数定义保留在顶层，用原脚本的执行逻辑替换模板**末尾 `else` 分支中的 `return false`**，保留原脚本的返回行为。保持 Vora 目录内的 `return true` 不变。顶层 `return` 会导致模拟环境预加载失败（`InvalidRule.Malformed`）。若已开通多条规则，可另放一份相同前缀的模板紧跟主规则，设置 `vora_deny_only = true`，无需注入密钥。主规则被停用时它会拒绝整个 Vora 目录。不要使用无条件的全站 `exit(403)`。
4. 在主规则中填写 `REPLACE_HOST`、`REPLACE_KEY_ID` 和 `REPLACE_SECRET`，与 `CDNConfig` 一致。密钥 ID 为 1 至 32 个字母、数字、下划线或短横线。建议用密码学随机源生成 32 字节，再编码成 64 位十六进制文本，两侧均使用这段文本。首次部署保留空的 `previous_kid` 和 `previous_secret`。限制脚本查看权限，对日志中的票据脱敏。
5. 保留现有源站。若已回源至同一 OSS 桶，核实 Vora 路径按原样送往该桶，无需再追加前缀。若源站不同，按[条件源站](https://help.aliyun.com/zh/cdn/user-guide/configure-a-conditional-origin/)配置仅匹配 `/vora/*` 的规则。源站类型选 OSS，指定该桶标准域名作为回源 Host，使用 HTTPS。核对规则优先级、未匹配请求的原源站与 Host，避免把新桶混入其他业务的默认回源池。已使用高级回源时需先核对功能互斥限制。
6. 在允许读取私有对象之前，先发布目录保护并验证拒绝路径。若域名已开启[私有桶回源](https://help.aliyun.com/zh/cdn/user-guide/grant-alibaba-cloud-cdn-access-permissions-on-private-oss-buckets)，先完成保护再写入任何 Vora 数据。该开关无法按目录限制权限。核对同账号 STS 回源角色 `AliyunCDNAccessingPrivateOSSRole` 的实际授权，按需合并 [CDN 回源策略](../aliyun/cdn-policy.json)。允许读取三类媒体，显式拒绝 `vora/task/*` 和按 Vora 前缀列举。已有整桶读取或列举授权无法通过追加允许规则收窄，根目录列举也可能返回 Vora 键。不要覆盖其他业务的授权。
7. 按控制台提示将测试请求指向模拟节点，保留真实域名的 Host 和 TLS SNI。先用非敏感对象完成下表验收，再发布并核实生产节点。需要清理旧缓存时仅刷新保留目录，避免清空共享域名缓存。

## 跨域与缓存

以下设置只作用于 Vora 目录。按路径关联[规则条件](https://help.aliyun.com/zh/cdn/user-guide/rules-engine/)，检查签名路径与改写后路径的实际匹配情况。保留目录外的缓存、跨域、鉴权和响应头配置。

- 在 CDN [出站响应头](https://help.aliyun.com/zh/cdn/user-guide/configure-cors/)配置 `Access-Control-Allow-Origin` 为宿主页面的精确来源。多来源时按请求来源返回匹配值，设置 `Vary: Origin`。覆盖重复头，允许读取 `Content-Range, Accept-Ranges, ETag`，检查 200、206 和 304 响应。播放使用匿名请求。
- Vora 只放行 GET 和 HEAD。清单和切片使用普通 GET，支持[带起点的单区间 Range](https://fetch.spec.whatwg.org/#cors-safelisted-request-header)，如 `bytes=0-1023`。多区间和自定义鉴权头可能触发预检，目录内 OPTIONS 将被拒绝。应用认证头只发给 Go 接口。上传预检由 [OSS CORS](../aliyun/media-cors.xml) 单独处理。
- [rewrite](https://help.aliyun.com/zh/cdn/user-guide/request-processing-functions) 在验签后去掉签名部分，保留完整目录作为缓存键和回源路径。禁止在此目录叠加二次路径改写、额外 URL 解码、其他查询参数或鉴权白名单。可为版本化清单、分片、封面设置 1 天节点缓存，原件按需设置，403 和 404 不缓存。
- 脚本通过 `add_rsp_header` 向客户端发送 `Cache-Control: private, no-store`、`Referrer-Policy: no-referrer` 和 `X-Content-Type-Options: nosniff`。检查[出站响应头配置](https://help.aliyun.com/zh/cdn/user-guide/create-a-custom-http-response-header/)是否覆盖这些值，在命中和未命中缓存的 200、206 响应上分别核实。

## 验证共享域名的 HTTPS 回源

分别检查客户端 HTTPS 与 [CDN 回源协议](https://help.aliyun.com/zh/cdn/user-guide/configure-the-origin-protocol-policy/)。未开启回源协议配置时，只有源站端口 443 默认走 HTTPS。目录签名只影响 Vora 路径，切换回源协议要按整个域名评估。

1. 核对源站 Host、SNI、证书链和 443 端口，记录原有回源配置。准备可只读验证的业务文件以及应被拒绝的路径。先记录原有 GET、HEAD、Range、跨域预检和缓存响应。
2. 先在空闲的模拟环境验证。使用[域名配置 API](https://help.aliyun.com/zh/cdn/developer-reference/parameters-for-configuring-features-for-domain-names)时，可单独设置 `forward_scheme` 的 `enable=on`、`scheme_origin=https`、`scheme_origin_port=443`。避免叠加多种协议配置。保留业务域名与 TLS SNI，确认请求实际到达模拟节点。
3. 切换前后各用一个全新对象触发回源，核对首次 MISS、OSS 请求 ID 和文件摘要，再检查换票后的 HIT 与单区间 206。可通过[回源域变量](https://help.aliyun.com/zh/cdn/developer-reference/cdn-variables) `$proxy_scheme` 核对协议。诊断头缺失时，配置回读成功和客户端 200 都不足以单独证明回源加密。需要逐请求证明时，保留时间和请求 ID 供云侧核验。
4. 复测业务文件，检查节点与回源 5xx。域名指标可能包含模拟请求，记录测试时段并单独核对异常。未取得真实业务样本时，缺失路径的 404 只能验证路由和拒绝行为。确认无其他草稿后回滚测试配置，不发布临时诊断头。

## 验收、轮换和回退

本地执行 `go test -run TestCDN -v .`。安装 Node.js 后会模拟执行脚本，验证 Go 签名与脚本的匹配、拒绝和未命中分支。实际节点的路径规范化、Break、回源与缓存仍需现场确认。

| 请求 | 期望 |
| --- | --- |
| 正确的音视频主清单、子清单和分片 | 200，浏览器可播放、拖动和续签，视频可切换清晰度。原件另用下载票据，检查附件头和单区间 206 |
| 音频申请封面，或将音频播放链接的路径改为封面或原件 | 宿主拒绝签发音频封面，CDN 对篡改路径返回 403 |
| 两个空间复用同一原件，各自命名后交替请求 GET、HEAD 和单区间 Range | 对象路径和内容一致。检查命中缓存时也只返回当前票据指定的附件名，篡改名称返回 403 |
| 缓存预热后直接 GET 或 HEAD 对应对象、访问 `/vora/task/<事件 ID>.json`、篡改版本或用途、过期、附加查询串、目录内 OPTIONS | 403，不产生对应的 OSS 回源 |
| 用编码、重复斜杠、点段访问保留路径，或将有效签名移到另一个配置了 Vora 的目录 | 拒绝。测试客户端需保留原始路径，例如使用 `curl --path-as-is` |
| 同域静态资源、近似路径、原有受保护接口、预检和带参数请求 | 原有状态码、内容、响应头、缓存和源站保持一致，原站拒绝的请求仍应拒绝 |
| 隔一秒重新签发，用两个不同签名 GET 同一分片 | 内容一致。观察第二次的 `X-Cache: HIT`、`Via`、`Age`，核对 OSS 日志和缓存键是否含完整目录 |
| 模拟环境设置 `vora_deny_only = true` | 票据与裸路径均被拒绝，其他业务仍按原规则处理 |

密钥 ID 在每张票据中公开。新旧 ID 均不得与任一 HMAC 密钥或方式 A 密钥相同。Go 校验当前配置，脚本在验签前比对所选 HMAC 密钥和两个 ID。配置过的密钥一旦曾作为 ID 对外发送，应按泄露处理。

轮换时将旧密钥 ID 和密钥移到两个 `previous_` 变量，填入全新的主密钥 ID 和密钥。验证两套签名均可用，待 CDN 全量生效后再切换 Go 签发端。旧票据全部过期后清空旧值并再次发布。若密钥泄露，立即移除旧密钥。

异常时保持 Vora 目录保护，切回已验证的规则或将 `vora_deny_only` 设为 `true`。仅配置一条规则时，直接删除它会失去目录保护。解绑前先阻断该目录的回源并清除其节点缓存。回退过程中保留其他业务的脚本、域名与回源权限。
