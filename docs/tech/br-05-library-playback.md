# BR-5 媒体库与播放入口 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 + 已落地并收尾（方案 1+2「302 换链 + UA 学习回写直链」2026-12-27 拍板并实现；§16 的 #3~#8 于 2026-12-30 全部收尾并在 xibei16g 真机验收，**BR-5 无未闭合项**；**2026-12-31 追加 BR-5.8 起播预热：spike 实测后改方案 A（入库后中枢主动预热 Emby 探测），已落地部署验收，见 §17**；工作项与实施计划见 [br-05-workplan.md](br-05-workplan.md)，其「挂起项」只涉及迁盒子相关） |
| 业务需求 | [BR-5 媒体库与播放入口](../requirements/v2.md#br-5-媒体库与播放入口) |
| 相关议题 | T-3.5 Emby 接入、T-3.6 Emby 凭据识别、T-4.2 状态机落地 |
| 总架构 | [architecture.md](architecture.md)（§4 `media_item` 主干、§8 播放链路与库刷新） |
| 前置验证 | V-1 播放地址方案客户端兼容（**已测：不通过**，见 §2.3）、V-2 Emby 凭据链可打通、M-6 直链是否过期（**已测：分支 B + UA 绑定**，见 §2.3）、M-7 神医助手依赖、M-8 Emby 侧字段实测 |
| 阻塞于 | —（实现可开工；V-1 不通过时重选播放后端） |

## 业务约束（不可违反）

- BR-5.1 为整理完成的条目产出媒体库索引
- BR-5.2 中枢提供播放入口：客户端请求后换 115 直链并跳转，播放流量不经盒子
- BR-5.3 播放地址客户端可达，返回媒体内容而非网页
- BR-5.4 直链失效能被感知，失效比例可见（区分直链失效与资源删除）
- BR-5.5 / BR-R4 中枢不可用时已入库内容仍可播放（验收 BR-A9 ≥99%）
- BR-5.6 媒体库视图：总数、分类分布、最近新增
- BR-5.7 按名称搜索条目，给出可播地址与元数据状态
- BR-R1 115 风控优先；BR-R7 不制造新单点；BR-10.3 Emby 协议认证由 Emby 负责
- 验收：BR-A5 播放成功率 ≥99%；BR-A9 降级可播比例 ≥99%
- 不变量：INV-1 不刮削、INV-2 禁止转码、INV-4 客户端经中枢入口不连 Emby 原生端口

## 技术方案

### 1. 播放地址方案（决策：302 换链入口 + UA 学习回写直链；单库双入口）

**背景**：M-6 实测 115 直链绑定取链 UA（§2.3），客户端 UA 不可预知 → 原「纯静态 `.strm` 写直链」方案（V-1 判定）不成立。用户拍板（m02531）走 **1+2 组合**。

- 每个媒体条目在**本地 Emby 媒体库目录**生成一个 `.strm` 文件，内容为一单行 URL，两种模式：
  - `redirect`（默认）：`<entryBase>/play/<pickcode>` —— 中枢的 **302 换链端点**；
  - `direct`（UA 学习成功后）：该播放器 UA 的 **115 直链**。
- Emby 播放 `.strm` → 入口层发 302 → 客户端**直连 115 CDN**，播放流量不经盒子、不经网关、不经 frp。
- **2026-12-27 服务器实测（Emby 4.10.3）：Emby 自己不 302，必须由入口层发。**
  - Emby 对 `.strm` 里的 http URL **不是 302，而是由服务端 `HttpClient` 代理拉流**（`/Videos/{id}/stream` 200 把载荷代理给客户端）；
  - 且 Emby 的 `HttpClient` **不带 User-Agent**（实测两跳 `UA=None`），115 直链 `f=1` 要求同 UA → Emby 代理必 403（`MediaBrowser.Model.Net.HttpException: Forbidden`，对外 500）；
  - Emby 的 `ffprobe` 带 `Lavf/59.27.100` 且跟随 302 → 探测/转码路径可用（转码 200 正常出流，但载荷经服务器）。
- **入口层拦截（`internal/server/emby_play.go`）**：中枢的 `/emby/*` 反代在转发前拦「直接播放拉流」请求：
  - 命中路径：`/Videos/{id}/stream`、`/Videos/{id}/stream.{ext}`、`/Videos/{id}/original`、`/Items/{id}/Download`、`/Audio/{id}/stream`；
  - 条件：`static=true`，或**不含**转码/续播参数（`VideoCodec`/`AudioCodec`/`TranscodingContainer`/`MaxStreamingBitrate`/`StartTimeTicks`/…）——带这些参数一律放过给 Emby；
  - 定位：Emby `GET /Items?Ids={id}&Fields=Path`（**注意 Emby 没有 `GET /Items/{id}`，会 404 找不到文件**）→ `Path` 去掉 `emby.media_mount`（默认 `/media`）= `strm_rel_path` → `media_item.p115_pickcode`（5 分钟缓存）；
  - 响应：`302 <PlayBaseURL>/<pickcode>`，`Cache-Control: no-store`；**不碰播放载荷**。
  - 实测链路（xibei16g，公网入口 `:60725`）：客户端 UA `Infuse/7.6` → `/emby/Videos/7/stream?static=true…` → 302 `/play/c61lekjsvw6k7dmci` → 302 `cdnfhnfile.115cdn.net/…mkv?…` → `Range: bytes=0-1023` → **206**。无 `static` 但无转码参数的请求同样 302；带 `VideoCodec/AudioCodec` 的请求放过给 Emby（200，走 Emby 代理/转码）；`/emby/System/Info` 透传 200。
- 302 换链端点：`GET /play/{pickcode}`
  - **公开**（不带中枢会话 cookie/口令）：客户端在此刻只有播放器自己的 UA；
  - 按**当次请求的 UA** 调 115 取链（M-6：`f=1` 要求同 UA），302 到 CDN；
  - `Cache-Control: no-store`（不缓存 302，避免播放器缓存住会过期的直链）；
  - 中枢只做 302，**不代理任何播放载荷**（BR-5 §1 硬需求不变）。
- **UA 学习 + 回写直链**：同一 pickcode、同一 UA 连续命中 **≥2 次** 且从未见过别的 UA → 把该 UA 的直链写进 `.strm`（`mode=direct`）；此后同 UA 播放**不再经中枢**。
  - 见到**第二个 UA** → `multi_ua=1`，**永久关闭回写**，`.strm` 复位为 302 换链地址（两种 UA 都还能 302 播）。
  - 回写失败（目录权限等）**降级为 redirect，不得阻塞播放**。
  - 人工复位：`pandanexus library --action reset`（清 UA 学习，保留 multi_ua）。
- 只维护**一套媒体库目录、一套 `.strm`**。双地址模型只体现在「客户端连哪个 Emby 入口」（见 §5）。
- 边界：中枢/入口反代必须让 Emby 的 302 和 `/play/*` 的 302 原样透传给客户端（不得改写 Location），且**不得代理 115 流量**（见 BR-10 §1）。
- **2026-12-27 服务器端到端实测（xibei16g + 真实 115 账号）**：入库写 `redirect` → `/play/<pc>` 302 → 回放 206；同 UA 二次命中 → `.strm` 变直链（`Infuse/7.6` 206 / `Chrome` 403）；见到第二个 UA → `multi_ua=1`、`.strm` 复位为换链地址、两 UA 仍各自 302 可播。

### 2. `.strm` 文件规格（BR-5.1；直链形态待 M-6 回填）

#### 2.1 内容格式（决策：纯 URL 单行）

- 文件内容 = **一行 URL**（`redirect` 模式 = 中枢 302 换链地址；`direct` 模式 = 该 UA 的 115 直链），LF 结尾，UTF-8 无 BOM，无前后空白、无多余空行。
- **不写 `#EXTINF`、不写 header、不写 JSON/YAML 元数据**。理由：`.strm` 只承载可播放 URL 是最小兼容形态，与现状一致；元数据由同目录 BR-4 的 nfo / 图片承载；写 `#EXTINF` 等做法无实测依据（若 M-6 实测现有 .strm 带 `#EXTINF` 且 Emby 依赖它，作为适配器可配置项回填，默认仍不写）。
- 不允许把 115 Cookie、Authorization、自定义 header 写进 `.strm`：`.strm` 无法承载请求头，且凭据不得落明文（BR-R5）。若 V-1 实测 115 直链必须带 header/Cookie 才能拉流 → 纯 `.strm` 直链方案不成立，按 V-1 不通过处理（见 §11）。
- 同一路径不允许写多行 URL（多地址**不靠** `.strm` 多行解决，见 §5）。

#### 2.2 路径与命名（与 BR-3 对齐）

- 媒体库根目录（容器内 `/media`，宿主路径部署时定）下：
  - 电影：`电影/<二级分类>/片名 (年份) {tmdbid=xxx}/片名 (年份) - 1080p.strm`
  - 电视剧：`电视剧/<二级分类>/剧名 (年份) {tmdbid=xxx}/Season 01/剧名 (年份) - S01E01.strm`
  - 目录名 `{tmdbid=xxx}` 后缀在 tmdbID>0 时追加，tmdbID=0 时不加；分集/文件名不带该后缀（与 BR-3 对齐）
- 由 BR-3 产出的媒体实体路径把媒体扩展名（`.mkv` / `.mp4` 等）替换为 `.strm`，其余段完全一致（质量段取不到则不写，与 BR-3 同规则）。
- 元数据与图片（BR-4）落同一本地目录，`.strm` 与 nfo/图片是不同文件，不存在双写冲突。
- 写入方式：写同目录临时文件 `.<name>.strm.tmp` → `fsync` → 原子 `rename` 覆盖；不留半截文件。

#### 2.3 115 直链形态（2026-12-27 实测，M-6）

实测环境：xibei16g（出口 103.39.66.167），账号 594267360（alipaymini 扫码绑定），样本：`扬名立万.2021.mkv`（5.6 GB，pickcode `c61lekjsvw6k7dmci`）、`41d2cb39…torrent`（140 KB）。工具：`pandanexus probe p115 --ls|--pickcode`（见 `internal/netdisk/p115_files.go`）。

| 待测项 | 实测结果 |
|---|---|
| 取链端点 | `POST https://proapi.115.com/app/chrome/downurl?t=<unix>`，form `data=m115加密({"pickcode":…})`；响应 `data` 用同一 key 解密 → `{"<file_id>":{file_name,file_size,pick_code,url:{url,client,oss_id}}}` |
| 依赖标识 | **pickcode**（不是 file_id）= 列目录 `GET https://webapi.115.com/files?aid=1&cid=…&show_dir=1&limit=1150` 的 `pc` 字段；file_id 另在 `fid` |
| 直链形态 | `https://cdnfhnfile.115cdn.net/<oss_id>/<filename>?t=&u=&s=&d=&c=&f=&k=&us=&uc=&v=`；**无 302**，直接 200/206 |
| 有效期（`t`=过期时间戳） | 随签发时间变化（每次取链 t 都变）。实测 TTL 分档：≤1 MB 的小文件 / 图片 / nfo（`c=0`）≈ **900–950 s（15 min）**；74 MB apk（`c=2`）≈ 4517 s（1.25 h）；5.6 GB mkv（`c=2`）≈ **276 072 s ≈ 76.7 h（3.2 天）**。`c`=允许同时打开数（0=无限） |
| **UA 绑定（关键）** | query `f` 声明要求：**`f=1` 必须带与取链完全相同的 UA**（换 UA / 不带 UA / 只带 Referer 全部 **403**）；**`f=3` 还要额外带取链响应下发的 cookie**（只带 UA 也 403）。实测（同一 mkv，`/app/chrome/downurl`）：取链 UA=`Infuse/7.6` → 回放 Infuse/7.6 **206**、Chrome UA **403**；取链 UA=Chrome 131 → 回放 Chrome **206**、Infuse **403**；取链 UA=`115Browser/27.0.5.7` → `f=3` 且同 UA **403**（缺 cookie）；取链 UA 置空 / `curl/8.0` → 任何 UA 都 403。web 端点 `GET webapi.115.com/files/download?pickcode=`（≤200 MB）恒返回 `f=3`。**未发现任何「UA 无关」的直链形态** |
| IP 绑定 | **不绑**。服务器取链，从本机（14.127.80.105，另一出口）带同 UA Range 请求 → 206 |
| Cookie 依赖 | `f=1` 时**不需要** Cookie（curl 未带 cookie 即 206）；`f=3` 需取链响应的 Set-Cookie |
| Range | `accept-ranges: bytes`；`bytes=0-1023` → 206，`Content-Range: bytes 0-1023/5635535976`，`Content-Type: application/octet-stream` |
| 失效响应 | 过期 / UA 不符 **均 403**，响应体无可区分特征（无法只靠状态码区分「过期」与「UA 不符」） |

**过期后是否真的 403（实测确认）**：15–20 min 后重放同一条直链 → `after_ttl_code=403`（与 UA 不符同码，响应体无可区分特征）。

**结论（V-1 前提不成立，已定方案）**：115 直链**始终绑定取链时的 UA**（`f=1`），`.strm` 无法承载请求头（BR-R5 也不允许把凭据/头写进 `.strm`），所以「`.strm` 写 115 直链 → 播放器直接拉 CDN」仅在**取链 UA == 播放器 UA** 时成立。客户端 UA 无法预知（Infuse / SenPlayer / Emby / VLC 各不相同），因此**纯静态 `.strm` 直链方案不成立**。

**用户拍板（m02531）：走 1+2 组合**，已入 §1 与代码（`internal/library/play.go`、`internal/server/play.go`、`cmd/pandanexus/library.go`）：
1. **302 换链入口**：`.strm` 指向中枢 `/play/{pickcode}`，端点按当次请求 UA 调 115 取链并 302 → 客户端直达 CDN。
2. **UA 学习 + 回写直链**：同一 UA 命中 ≥2 次且无多 UA → 把该 UA 的直链写进 `.strm`（mkv 可签 76.7 h）；见到第二个 UA → 永久只走 302。

（未被选：3. 放弃 Emby 自研播放层，改用支持自定义 header 的播放服务。）

### 3. 直链来源与迁移（目标：中枢自研；M-7 核对现状）

#### 3.1 目标形态：中枢自研生成

- 由 BR-2 的 `p115` 适配器新增能力 **`get_play_url(file_id)`**：用 115 Cookie 换该文件的播放直链（具体端点与所需文件标识——文件 id 还是 pickcode——由 M-2 / M-6 实测确认，适配器封装，业务层不感知）。
- 触发：BR-3 整理完成事件（媒体实体已落到 115 目标目录）→ BR-5 入库任务取直链 → 写 `.strm`。
- **不依赖 MoviePilot**：不复用 MP 插件、不依赖其数据库/任务体系；MP 随迁线下线。
- **不依赖神医助手（StrmAssistant.dll），且 2026-12-31 用户拍板不引入**：接入目标里中枢生成 `.strm` 与续期均自研，不受 Emby 插件存废影响。服务器本未安装（`/Plugins` + 插件目录 + 日志三重确认）；其元数据/代理增强与 BR-4 自研 TMDB 刮削 + INV-1 重叠，且它是 Harmony 注入式第三方 DLL（随 Emby 版本漂移、自带自动更新、可能改动刮削/转码字段干扰 BR-8 不变量守护），延续本方案「不把播放依赖挂到第三方 Emby 插件」的关键决策（并符合 BR-R7 不制造新单点的取向）。唯一仍有价值的「媒体信息预提取 / 首次起播等待」由中枢自研承接为 **BR-5.8**，2026-12-31 实测后定为方案 A（入库后由中枢主动预热 Emby 探测，已落地），见 §17。
- 115 接口调用统一走 BR-2 全局限速与单写 worker；不走盒子 Clash 代理（115 是境内服务，现状代理也只给 TMDB 刮削用——待 M-7 顺带确认现状 115 请求是否直连，如现状走了代理则按实测配置）。

#### 3.2 与现状的迁移路径（BR-12 衔接）

现状（【述·参】参考方案）：MP 插件「115网盘STRM助手」监控 MP 整理 → 生成 `.strm`；神医助手是 Emby 服务端插件（`plugins/StrmAssistant.dll`）。

| 阶段 | 做什么 | 约束 |
|---|---|---|
| A 采集 | 连内网读现状：`.strm` 样本（M-6）、MP 插件安装清单与配置（是否装了 115网盘STRM助手、是否走了代理）、Emby 媒体库与插件配置（M-7 / M-8） | 只读，低频 |
| B 并跑对照 | 中枢在**独立对照目录**生成 `.strm`，与 MP 插件产出逐文件对比（URL 结构、格式、同文件两条链是否都可用） | **不做双写同一目录**（两个写者会互相覆盖）；Emby 仍只扫原库 |
| C 切流 | BR-12 迁移时：中枢按新库目录重新生成全部 `.strm`（不复制旧链，避免过期/旧主机名残留）；停用 MP 的 STRM 生成插件；Emby 指向新库并禁刮削/禁转码 | `.strm` 重建幂等可重跑 |
| D 下线 | MP 整体下线；18096 随 BR-10 废弃，Emby 原生 8096 不再对外 | 旧环境验收通过前保持可运行（BR-12.6） |

#### 3.3 M-7 现状核对清单（不预设结论）

- 装了什么：MP 插件清单（是否含「115网盘STRM助手」）、Emby 插件目录是否有 `StrmAssistant.dll` 及版本。
- 115网盘STRM助手 是否**只**负责生成 `.strm`，输出格式与触发方式（监控整理 / 定时）；其 115 Cookie 配置来源。
- 神医助手实际配置项：是否包含直链刷新/续期类开关、代理服务器设置、是否依赖 MP 插件体系（它是 Emby 插件还是 MP 插件，两者别混）。
  - ⚠️ 参考方案原文把神医助手列在 Emby 插件，用途写的是「中文搜索增强、代理服务器、演职人员增强 TMDB」，**没有**写它负责直链续期；现状文档「神医助手负责 STRM 直链刷新」是【述·参】推断，**必须实测确认**。
- 现状 115 直链生成请求是否经 Clash 代理（看 MP 容器网络/PROXY_HOST 与插件配置）。

### 4. 直链过期、续期与失效（M-6 定分支；BR-5.4 / BR-R4）

#### 4.1 数据模型与状态

`strm_link` 每条记录：`library_item_id`、`file_id`、`url`（加密或脱敏存储，按 BR-R5 视同凭据处理）、`url_hash`、`issued_at`、`expires_at`（可空）、`renewed_at`、`last_check_at`、`check_result`、`failure_kind`（`link_invalid` 直链失效 / `resource_deleted` 资源删除 / `unknown`）、`raw_error`。

- 失效判定分开（拿到 M-6 的响应特征后写死匹配规则）：
  - 直链失效：115 返回 403 / 过期 / 鉴权失败 / 签名错误
  - 资源被删除：115 返回 404 / 文件不存在
- 未知失败（超时、5xx、网络）标 `unknown` 不算失效，下轮重试，避免误报。

#### 4.2 分支决策（M-6 结果落地）

| M-6 结论 | 落地 |
|---|---|
| A. 直链长期有效（无过期参数或观察期不失效） | **不做续期机制**；`expires_at` 留空；只保留低频抽检 + 失效可见（BR-5.4）；BR-A9 承诺无时间边界 |
| B. 直链会过期（有 expires 或旧链失效） | 中枢自研续期：`expires_at` 已知则到期前续；未知则按抽检失效触发续期；续期 = 重新 `get_play_url` → 原子重写 `.strm` → 更新 `strm_link`；失败重试指数退避，连续失败标失效并告警 critical |

**实测结论（2026-12-27）：走分支 B，并叠加 UA 绑定约束。** `t` 参数即过期时间戳，TTL 按文件大小分档（小文件 15 min / 中等 1.25 h / 大文件 ≈76.7 h）；且直链**绑定取链 UA**（`f=1`）——续期时必须用**同一 UA**重新取链，否则签发出来的链对原播放器无效。`expires_at` 可直接取 `t` 写入 `strm_link`，续期提前量按 §4.2 的 RenewSkew 在到期前触发（小文件 TTL 只有 15 min，续期周期必须能覆盖到）。

- 续期归属：**中枢自研**（选项 B 下）。不把续期交给神医助手，避免播放链路依赖 Emby 第三方插件（BR-R7）。2026-12-31 定：不引入神医助手，无兜底分支。
- **UA 绑定下的续期规则（2026-12-27 定）**：`library.Renew` 必须用 `strm_link.player_ua` 重新取链（空则用 `config.playback.default_ua`），否则新链对原播放器 403；`mode=redirect` 无 `expires_at`，续期直接 skipped。（代码 `internal/library/service.go` / `internal/linkprovider` `UAProvider`。）
- 抽检与续期频率：低并发 + 随机抖动 + 失败退避；仅对样本或临近到期条目做探测，**禁止全库高频 HEAD**（BR-R1）。抽检结果进 BR-7 健康项。
- **实现（2026-12-28，`internal/ratelimit` + `internal/patrol`）**：`ratelimit.Limiter` 串行化外部请求（单并发）、下次间隔 `min_gap ± jitter`、连续失败指数退避（`backoff_base` 起、封顶 `backoff_max`，成功后重置）。取链侧由 `linkprovider.P115Provider` 内置限流器保护；巡检侧 `patrol.Patrol` 每轮：① 对 `mode=direct` 且到续期点的 `strm_link` 调 `library.Renew`；② 取 `last_check_at` 最旧的 `sample` 条做探测（`probe.ProbeURL` 跟随 302 到 115 CDN）→ 写 `probe_record`（`/health` 最近探测）、回写 `strm_link.check_result`、并随本轮落 `report` 表（`/reports` 报告页可见摘要与 `details` 明细）。轮间隔 `interval_sec`（默认 600s，+0~25% 抖动）；启动后首轮延后 ≤ interval/4，避开重启时刻打外部接口。配置段 `patrol:`（`enabled` 默认 true、`sample` 2、`min_gap_ms` 1500、`jitter` 0.3、`backoff_base_ms` 30000、`backoff_max_ms` 600000）。
- 直链 URL 若多次取链结果相同（服务端稳定链），入库时比对 `url_hash`，相同则不重写文件（幂等）。

#### 4.3 降级边界（BR-R4 / BR-A9）

- 中枢业务进程不可用（API / SSR / worker 挂掉，**入口网关与 Emby 仍在跑**）：`.strm` 已回写直链的条目直接 302 到 CDN；还在 `redirect` 模式的条目由网关独立完成 Emby 反代 → 拉流拦截 302 → `/play/<pickcode>` 换链 → 客户端直连 115 CDN。**照常播放**，无需中枢进程参与。
- **入口层与中枢拆分（2026-12-27 实现，m03179 用户拍板）**：`pandanexus gateway` 是独立常驻进程（systemd `pandanexus-gateway`，对外 0.0.0.0:8080），只做四件事：`/emby/*` 反代与拉流拦截、`/play/<pickcode>` 换链 302，其余请求反代给中枢（中枢改听 127.0.0.1:8081）。它只读/写同一个 SQLite（WAL + busy_timeout）与 keyring，不依赖中枢进程存活。NAT 映射仍指向入口端口，不需要多开口。
- **验证（xibei16g）**：`systemctl stop pandanexus` 后 `/healthz` → 502（中枢不可用），但 `/emby/System/Info/Public` → 200、`/emby/Videos/7/stream?static=true` → 302 → `/play/c61lekjsvw6k7dmci` → 302 → 115 CDN，全部正常；`systemctl start pandanexus` 后恢复。
- 若直链会过期且中枢长期不可用 → 到期后失效，属**已知边界**（须在报告与验收口径里写明）。中枢重新可用后自动续期修复。
- 若整机 / 盒子掉电或宿主故障 → Emby 与入口同时不可用，继承同一故障域（cross-cutting 单点风险），不计入「中枢进程不可用」口径（见 §12）。
- 资源在 115 被删除 → 直链失效为 `resource_deleted`，不可续期，界面与报告明示。

### 5. 双地址模型（BR-5.3；决策：单库 + 双入口地址）

- `.strm` 内容 = 115 直链，是全公网可解析的云端地址，**与客户端走局域网还是公网无关**；因此不需要两套库/两套 `.strm`（两套会带来双写与不一致风险）。
- 双地址落在**客户端连接 Emby 的入口**：
  - 局域网：`http://<LAN_IP>:<中枢入口端口>/emby`
  - 家外：`http://<frp 公网 IP>:<中枢入口端口>/emby`
  - 两者是同一套认证（BR-10.4）、同一个 Emby 实例、同一套媒体库（ServerId 一致，BR-8.3）。
- 客户端选择方式：BR-6 给出两个地址的配置片段/二维码（局域网与家外各一份），客户端按所在网络手填对应地址；Media 库内容完全一致。
- 待实测的两个点（归入 V-1 / M-6）：
  1. 同一条 115 直链在局域网客户端与家外客户端是否都能起播（是否绑定 IP/UA/网络）；
  2. Emby 返回的 302 `Location` 是否就是 `.strm` 里的原始 URL（未被入口反代或 Emby 改写为自身地址）。
- 若 V-1 发现 115 直链绑定客户端网络环境 → 纯直链方案无法靠「单库」同时覆盖内外网，须在 V-1 不通过分支里重议（不得私自改成中枢代理播放，那会违反「流量走 115」硬需求）。

### 6. Emby 侧配置（BR-8 / M-8）

#### 6.1 媒体库

- 媒体库根目录 = 本地库目录（容器内 `/media`，宿主路径部署时定）；只读 `.strm` + nfo + 图片。
- 库类型：电影库、电视剧库（分类型目录），库路径与 BR-3 二级分类目录一致。
- **INV-1**：Emby 侧全部刮削/元数据下载器**不勾选**；只启用本地 NFO / 本地图片读取，让 Emby 直接消费 BR-4 落地文件。任何一处刮削开关开启即判破坏（BR-8.1）。
- **INV-2**：禁止转码——用户权限里转码权限关闭 + 系统转码设置关闭（参考方案做法：用户界面关闭转码权限、转码里先设置为否；具体字段名与取值留 M-8 实测回填，BR-8.2）。
- 新入库条目如何被 Emby 发现：写 `.strm` 后由**中枢调 Emby 库刷新接口**（用户决策 m00220；触发扫描，不写 Emby 配置）；该接口路由与是否需 API Key 由 V-2 / M-8 确认。**「已入库」以 `.strm` 原子写入成功为准**，刷新调用失败只影响可见延迟（记为降级，不改条目状态）；调度器保留低频兜底扫库。
- **两个触发点共用一个刷新钩子**（2026-12-30）：刮削落盘后（BR-4.2）与入库成功后（BR-5 W-13）都触发扫库，钩子带最小间隔（默认 300s），一次刮削只扫一次库。
- **Emby 侧必须建两个库**（2026-12-30 实测）：此前线上只有「电影」库（`/media/电影`），剧集落在 `/media/电视剧` **根本没被扫** → 条目数长期停在 17。补建电视剧库（`CollectionType=tvshows`）后：**Series 1 + Episode 181 + Movie 1**。
  - ⚠️ **Emby 4.10 的建库端点要 request body**：`POST /Library/VirtualFolders` 收 `{Name, CollectionType, RefreshLibrary, Paths, LibraryOptions}`；用 query 参数（`?collectionType=tvshows&paths=...`）会被**静默忽略**、建成 `movies` 库（实测踩坑，已删除重建）。
  - 新库的 `LibraryOptions` 复制电影库并清空刮削/实时监视（守住 INV-1）；迁移盒子时需重建这两个库。
- Emby 免费版边界：并发会话与官方客户端 1 分钟限制（BR-6 已定走第三方客户端），与 `.strm` 无关，不改 Emby 授权。

#### 6.2 M-8 实测字段清单（连内网只读记录，不预设值）

| 项 | 要记的字段/接口 | 用途 |
|---|---|---|
| Emby API Key | 后台生成步骤、请求头 `X-Emby-Token`（或等价）验证一次 API 调用 | V-2、BR-7/8 采集 |
| 库选项给刮削开关的字段路径 | 各媒体库 options JSON 里 MetadataReaders / MetadataDownloaders / 图片抓取等字段 | BR-8.1 INV-1 校验取值来源 |
| UserPolicy 转码字段 | 用户策略里视频/音频转码、转封装权限字段名与取值 | BR-8.2 INV-2 |
| 系统转码设置 | 是否可经 API 读到、字段名 | BR-8.2（与 M-9 联动） |
| 库刷新接口 | 触发媒体库扫描的路由与参数 | §6.1 入库触发 |
| 会话 API 字段 | `/Sessions` 返回的播放状态 / 条目字段（用于播放状态） | §8 播放状态 |
| 神医助手配置键 | 插件配置在 Emby 配置中的位置、相关开关名 | M-7、避免误配代理/刮削 |

> **实测已完（2026-12-30，只读）**：上述每一项的结果、字段名清单与客户端地址前缀结论见 [br-08-emby-api-probe.md](br-08-emby-api-probe.md)。要点：库选项刮削开关在 `LibraryOptions.TypeOptions[].MetadataFetchers/ImageFetchers`（实测空）；转码在 `UserPolicy` 6 个布尔字段（实测全开）；系统转码配置读 `GET /System/Configuration/encoding`（无总开关）；神医助手未安装（无键可读）；客户端地址必须带 `/emby` 前缀。

### 7. 与 BR-2 / BR-3 / BR-4 的衔接与幂等（BR-R2）

#### 7.1 数据依赖与顺序

```
BR-2 转存/跨盘复制 done
  └─ 115 媒体落「待整理目录」
        └─ BR-3 整理完成（move + 重命名到规范目录，得 file_id + 目标路径）
              ├─ BR-4 刮削 → nfo / 图片写入本地同目录（失败挂起，不写空元数据）
              └─ BR-5 入库 → p115.get_play_url(file_id) → 写 .strm → 通知 Emby 刷新库
                    └─ 条目状态：已整理 →（刮削结束/记录缺失）→ 已刮削 → 已入库
```

- BR-5 入库**不被刮削阻塞**：刮削断供（BR-4 `suspended_network`）时 `.strm` 仍可生成，条目可播但元数据缺失可见；状态机里 `已入库` 以 BR-3 完成 + `.strm` 写好 + 刮削尝试已落结论（命中或 `metadata_missing`）为准。
- 元数据缺失不阻塞播放：只落 `metadata_missing` 记录（BR-4.4），BR-5 视图显示「元数据待补」。
- 任一环节失败只影响该条目，不阻塞其他条目（BR-3/BR-4 同口径）。

#### 7.2 幂等键

| 操作 | 幂等键 | 重复执行行为 |
|---|---|---|
| 生成 `.strm` | `hash(file_id + 媒体库相对路径)`；文件唯一约束 `rel_path` 与 `file_id` | 已存在且 `url_hash` 相同 → skipped 不重写；URL 变 → 原子覆盖 |
| 直链记录 | `library_item_id` 唯一 | upsert；保留 `issued_at`/最近检测 |
| 入库任务 | `library_item_id + organize_task_id` | 同条目重跑返回已有任务，不产生第二个 `.strm` |
| 失效标记 | `(library_item_id, failure_kind, 首次发生时间)` | 同因不重复告警（复用 BR-7 去重） |

- 失败语义同 BR-4：**失败不写空/半截 `.strm`**（临时文件 + rename），任务落 `failed` / `auth_invalid` 等可见状态；115 鉴权失效走 BR-2 的 `auth_invalid` 处理（不自动重登）。

### 8. 播放状态与库视图

- 播放状态：**Emby 会话 API**（流量不经盒子，不能靠网关流量推断播放状态）；字段名 M-8 实测后回填，可选缓存到 `playback_session`。
- 媒体库视图（BR-5.6 / BR-5.7）：条目总数、分类分布、最近新增、按名称搜索 → 给出可播地址与元数据状态；数据从 DB 读，不实时扫盘。**（2026-12-30 已落地：`/library` 页 + `GET /api/v1/library/overview|search|health`；直链视同凭据，视图 SQL 层不读 `strm_link.url`，响应与页面均不出直链原文。）**
- 失效可见（BR-5.4）：展示直链有效/直链失效/资源删除的比例与条目列表，进 BR-7 健康项与告警（失效比例超阈值 → critical，可配，建议初值 1%，实测后调）。**（2026-12-30 已落地：比例分母＝已检测链路数（`check_result` 非空），阈值 `playback.invalid_alert_ratio`（默认 1%），超阈值落 `alert_state` critical（dedupe `library:invalid_ratio`）、回落自动 resolve；告警走共享告警管理器，BR-7 通道配好后自动真发。）**

### 9. Emby 凭据识别（T-3.6、V-2）

- 中枢调 Emby API 需要凭据：部署阶段在 Emby 后台生成 **API Key**（或用户 token），存中枢加密配置（BR-R5），走 V-2 确认链路可通。
- 客户端向 Emby 协议路径出示的是 Emby 自己的凭据（username/password 或 token），入口层放行不覆盖（BR-10.3）。

### 10. 存储对象

| 对象 | 用途 / 关键字段 |
|---|---|
| `media_item`（本文档旧称 `library_item`，见 [architecture.md](architecture.md) §4） | 条目：类型、片名、tmdb_id、115 `file_id`、115 路径、`.strm` 相对路径、元数据处理状态、条目状态、分类 |
| `strm_link` | 直链记录：`media_item_id`、`file_id`、`pickcode`、`mode`（redirect/direct）、`player_ua`、`player_ua_hits`、`multi_ua`、`url`、`url_hash`、`issued_at`、`expires_at`、`renewed_at`、`last_check_at`、`check_result`、`failure_kind`、`raw_error` |
| `library_index_task` | 入库任务：`library_item_id`、`organize_task_id`、幂等键、状态、耗时、失败原因 |
| `playback_session` | 从 Emby 会话 API 取的播放会话（可选缓存） |

### 11. 需要实测验证的项（方法与判定）

| # | 验证什么 | 怎么测 | 通过判定 | 不通过怎么办 |
|---|---|---|---|---|
| V-1 | 播放地址在客户端侧兼容 | 局域网客户端（SenPlayer/Emby 客户端/Infuse 等）与家外（手机蜂窝/外部 Wi-Fi）各一个，播放同一条目：起播、拖动（Range/206）、无转码；同时抓 302 Location 是否等于 `.strm` 内容、是否不经中枢代理 | 内外网均起播、拖动正常、不经中枢代理、不触发转码 | ✅ **服务器侧已验（2026-12-27）**：`.strm` = `/play/<pickcode>` → 302 → 206，不代理；真实客户端仍需验 |
| V-2 | Emby 凭据链可打通 | 生成 Emby API Key，用 `X-Emby-Token` 调 `/System/Info/Public`、库读取、会话读取、库刷新接口 | 调用成功且返回与实例一致的 ServerId | 改凭据注入方式（用户 token / 插件代理） |
| M-6 | 115 直链是否过期、形态如何 | §2.3 的读样本 + 参数键名 + 间隔取链 + 失效响应特征 + 跨 IP/UA 拉流；观察 ≥7 天 | 出明确结论（分支 A 或 B）并回填 §2.3/§4.2 | 未出结论前按分支 B 预留 `expires_at`/续期字段，不写死续期逻辑 |
| M-7 | 神医助手与现状 STRM 依赖 | 读 MP 插件清单/配置、Emby `plugins` 目录与插件配置项、115 请求是否走 Clash | 明确：谁生成 `.strm`、神医助手是否涉续期、是否依赖 MP、是否走代理 | 现状依赖 MP 插件 → 按 §3.2 迁移路径以中枢自研替代；神医助手若与续期无关，保留但非必需 |
| M-8 | Emby 侧配置字段 | 读库选项、UserPolicy、系统转码设置、会话 API、库刷新接口、神医助手配置键 | 取得可用的字段名与取值（BR-8 取值来源留证） | 读不到的字段标「无信号源」（BR-7.12），换其他接口/人工核对补证 |

### 12. 验收与不变量校验（BR-A5 / BR-A9 / INV-4）

- **口径定义（先写清，便于可测）**：
  - 「中枢不可用」= 中枢业务进程（API / SSR / worker）不可用；**入口网关**（`pandanexus gateway`，含 `/emby/*` 反代与 `/play` 换链）与 Emby 仍运行。整机/盒子掉电属同一故障域，不计入本口径（见 §4.3）。
  - 「已入库内容」= `library_item` 状态为已入库的条目集合。
  - 「可播」= 经统一入口的 Emby 协议路径请求播放，返回 302 且直链 Range 拉流成功（不是网页、不需转码）。
- **BR-A9 验收方法**：
  1. 基线扫描：对已入库集合抽样或全量（按 BR-7 周期抽检口径，全量只在演练时做）记录每条的直链校验结果与元数据文件齐全性；
  2. 降级演练：停掉中枢业务进程，保留入口网关（pandanexus gateway）与 Emby，抽查样本（或全量）经 `/emby` 起播，统计成功数；
  3. 可播比例 = 成功数 / 已入库总数，门槛 **≥99%**；不达标的条目要能归因（直链过期 / 资源删除 / 入口 / Emby / 转码设置），并写进演练报告（BR-11）；
  4. 连续观察：BR-7 周期抽检直链有效性并输出失效比例，构成 BR-A9 的持续证据。
- **BR-A5 播放成功率**：客户端发起到起播埋点/服务端会话 API + 探测样本统计，≥99%。
- **不变量校验**（BR-8）：INV-1 库/用户刮削开关、INV-2 转码设置四路读数留证；INV-4 校验 `/emby` 路径可达且 ServerId = Emby 原生实例，且 `.strm` 方案不依赖客户端直连 8096。
- **反例校验**：
  - 中枢停掉时客户端仍能起播（证明非全量失败，BR-R4）；
  - 人工把 `.strm` 改坏/直链失效时，失效可见且比例正确（区分直链失效与资源删除）；
  - 入口反代不乱改 Location、不缓冲/代理 115 流（抓响应头与流量验证）。

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| Emby 授权 | 买 Premiere / 免费版 / 自研播放 | **免费版 + 中枢自研播放链路，不买 Premiere、不引入神医助手** | 用户决定（2026-12-30/31） |
| 播放地址方案 | 中枢代理全流量 / 静态直链 / 302 换链 + UA 学习回写 | **1+2 组合（m02531）**：`.strm` 默认写 `/play/<pickcode>`（302 换链）；同 UA 命中 ≥2 次且无多 UA → 回写该 UA 直链；多 UA → 永久只走 302 | M-6 证实 f=1 绑 UA，客户端 UA 不可预知；既保住「流量走 115、不经中枢」，又尽量满足 BR-R4/BR-A9 |
| `.strm` 内容格式 | 纯 URL 单行 / 带 `#EXTINF` 或 header | **纯 URL 单行（LF、UTF-8 无 BOM）** | 最小兼容、与现状一致；header/Cookie 无法安全承载 |
| 直链生成归属 | 依赖 MP 插件 / 中枢自研 | **中枢自研 `p115.get_play_url`** | 去 MoviePilot 依赖；MP 要下线 |
| 直链续期 | 默认必须续期 / 待实测 / 委托神医助手 | **先 M-6 实测定分支；需要时由中枢自研续期** | 未证实必然过期；不把播放依赖挂到第三方 Emby 插件 |
| 双地址处理 | 双库双 `.strm` / 单库双入口 | **单库单 `.strm` + 客户端按网络选出入口地址** | 直链与客户端网络无关；避免双写不一致 |
| 降级承诺 | 中枢挂就播不了 / 中枢挂仍可播 | **中枢业务进程挂仍可播（入口网关与 Emby 存活）** | 直链写入 + 入口层拆成独立常驻网关进程；中枢停掉时网关仍能做 `/emby` 拦截 302 与 `/play` 换链（实测 B-4.4） |
| 元数据落地 | 115 / 本地库目录 | **本地库目录，与 `.strm` 同目录** | 避免 Emby 扫 115 触发风控 |
| 播放状态来源 | 网关流量 / Emby 会话 API | **Emby 会话 API** | 流量不经盒子，无法靠流量判断 |
| 失败写入 | 写空文件占位 / 失败不写 | **失败不写空/半截 `.strm`，临时文件 + 原子 rename** | 与 BR-4 同口径，避免把失败伪装成可播条目 |
| 神医助手（StrmAssistant） | 安装 / 不安装 | **不引入（2026-12-31 用户拍板）** | 服务器本未安装；播放/续期已自研；元数据增强与 BR-4 + INV-1 重叠；Harmony 注入 DLL 携版本漂移/自动更新/改 Emby 配置的风险（延续「不挂第三方 Emby 插件」决策、符合 BR-R7、BR-8）；残余价值「起播等待」转由中枢自研（BR-5.8 方案 A：入库后预热 Emby 探测，2026-12-31 已落地） |

## 未决问题

- [x] **M-6** ❗已测（2026-12-27）：15min–76h 分档过期；绑取链 UA（f=1）、不绑 IP；过期后 403 → 分支 B + UA 绑定规则（§2.3 / §4.2）
- [x] ~~**M-7**~~（2026-12-30 用户定关闭）：Emby 侧**未安装神医助手**（插件目录/日志/API 三重确认）→ 不适用；内网核查子项不再追踪
- [x] **M-8** ✅已测（2026-12-30）：字段名与取值见 [br-08-emby-api-probe.md](br-08-emby-api-probe.md)（库选项刮削开关在 `LibraryOptions.TypeOptions[].MetadataFetchers/ImageFetchers`；转码在 `UserPolicy` 6 个布尔字段；系统转码读 `GET /System/Configuration/encoding`；库刷新 `POST /Library/Refresh` 已知未调用（2026-12-30 起已由 W-4 落地并在入库后实际调用）；会话字段已取样）
- [x] **V-1** ✅公网端已验（2026-12-27：`.strm`=`/play/<pc>` → 302 → 206，不代理；SenPlayer 公网端真机起播 B-3.3；2026-12-30 复验：Host 派生各自正确、CDN Range 206）；局域网端起播已关闭（2026-12-30 用户定：当前阶段不迁移盒子，只公网部署）
- [x] **V-2** ✅已通（2026-12-30）：Emby API Key 已有可用实例（4 种传法 200，ServerId `27eb353a39c645a7931e577727156acd`）
- [ ] 中枢入口端口号与库根目录宿主路径：线上已定（公网 NAT 入口 60725 / 网关 8080 / 中枢 8081，库根 `/opt/pandanexus/media`）；**迁移盒子时再定**（BR-12，当前挂起）
- [x] ~~失效比例告警阈值初值~~ 已关闭（2026-12-30）：`playback.invalid_alert_ratio=0.01`，线上基线 182 条全 ok 复核保持；样本变大后再调

## 风险

- 直链过期静默失败（靠 M-6 结论 + 续期 + 失效可见兜住）
- 115 直链若要求 header/Cookie 或绑定网络 → 纯 `.strm` 方案不成立，V-1 需早验
- 免费版并发会话与客户端时长限制（走 BR-6 第三方客户端）
- 神医助手若依赖旧环境（MP 插件体系），迁移后可能失效（方案已不依赖它做核心链路）
- 中枢若代理了 115 流量，会把公网带宽重新吃满（必须验证 302 原样透传、不缓冲不代理）
- 失效判定把网络抖动误当失效（用 `unknown` 状态区分，连续失败才判失效）

### 13. 失效与降级演练记录（2026-12-27，xibei16g 真实环境）

演练脚本化入口（新增 CLI，`pandanexus library --action <name>`）：
`index | show | reset | refresh | play --ua <UA> | probe | check`。
其中 `check` = 对已存直链做只读探测（`probe.ProbeURL`，Range 0-0、不跟 302），按 HTTP 结果归类回写并触发状态迁移：
403/401 → `link_invalid` → 降级；404/410 → `resource_deleted` → 失效；超时/5xx → `unknown` 只记录（不迁状态）。

| # | 场景 | 操作 | 实测结果 |
|---|---|---|---|
| B-3.3 | 真客户端起播（SenPlayer, macOS/iOS） | 客户端添加服务器 `http://103.39.66.167:60725/emby`（路径 `/emby`），账号 `panda` → 选「扬名立万 (2021)」点播 | 起播成功；DB 证据：`player_ua=SenPlayer/6.4.3`、`player_ua_hits` 8→**18**、`last_check_at=2026-12-28T07:29:56Z`；请求链 `/emby/Videos/7/stream` → 302 → `/play/c61lekjsvw6k7dmci` → 302 → 115 CDN |
| B-3.5 | UA 学习回写直链（方案 1+2 的「回写」分支） | 重置条目 UA 学习（`multi_ua=0, player_ua='', player_ua_hits=0`）→ SenPlayer 再播一次 | hits 1→2 → `mode=direct`、`.strm` 从 `/play/<pickcode>` 改写为 115 CDN 直链（`t=1798721017`，`expires_at=2026-12-31T12:43:37Z` ≈3.2 天）、`multi_ua=0`；此后 `/play/c61lekjsvw6k7dmci`（UA `SenPlayer/6.4.3`）直接 302 到已存直链，**不再调 115**（hits 保持 2） |
| B-4.1 | 直链过期 → 403 → 失效判定 → 重签 → 再播 | 对 115 `.torrent`（140121 B，TTL≈906 s）建条目（id=2）→ `play --ua Infuse/7.6` 两次（第 1 次 302 换链、第 2 次 UA 学习成功回写直链，`mode=direct hits=2`）→ 等到 `expires_at`(16:24:28Z) 之后 `check` | `status=403 verdict=不可拉流（失败分类 link_invalid）` → `CheckResult=link_invalid` → 条目状态 已入库 → **降级**；`.strm` 文件保留未删。随后 `refresh`：`action=rewritten state=降级 url_changed=true expire_at=16:40:29Z` → `probe` 返回 **206**（`content-range: bytes 0-0/140121`），条目 `check=ok` |
| B-4.2 | 115 文件被删 → 404 → 标失效，不删 `.strm` | 用不存在的 pickcode（`zzzznonexistentpc9`）建条目（id=3，redirect 模式入库不取链）→ `refresh` 触发取链 | 115 返回 `state=false errno=50015 msg=文件不存在或已删除` → 适配器映射 50015 → HTTP 404 → `action=invalidated failure=resource_deleted` → 条目状态 **失效**；`.strm` 保留 |
| B-4.3 | 中枢停机时已回写的 `.strm` 仍可播（BR-A9） | 条目 id=2 处于 `mode=direct` 时 `systemctl stop pandanexus`（服务 inactive）→ 直接 `curl -r 0-1023 -A Infuse/7.6 <strm 里的 CDN URL>` | **206 Partial Content**（`Server: AliyunOSS`，不经中枢）；随后 `systemctl start` 恢复 `health=200` |
| B-4.4 | 入口层拆成独立网关后，中枢挂掉仍可播（`redirect` 模式，含换链） | 新增 `pandanexus gateway`（对外 0.0.0.0:8080；中枢改 127.0.0.1:8081）；`systemctl stop pandanexus` → curl `:8080` | `/healthz` → **502**（中枢不可用）；`/emby/System/Info/Public` → **200**；`/emby/Videos/7/stream?static=true` → **302** → `/play/c61lekjsvw6k7dmci` → **302** → 115 CDN；外部 NAT 入口 `http://103.39.66.167:60725` 结果一致；`systemctl start pandanexus` 后恢复 |
| B-4.5 | BR-R4 真客户端回路：**播放中**停中枢仍不停播 | SenPlayer 播放「扬名立万」期间 `systemctl stop pandanexus`（07:30:25Z → 07:33:43Z 起回） | 全程画面/声音正常（用户确认「都正常」）；期间 `pandanexus-gateway` active、`/healthz`=**502**、`/emby/System/Info/Public`=**200**、`/play/c61lekjsvw6k7dmci`（UA `SenPlayer/6.4.3`）→ **302 → 115 CDN**；客户端未再请求中枢（hits 19 为手测 curl 所致）；起回后 `healthz=200` |
| B-5.1 | 取链/探测频率遵守 BR-R1（单并发、抖动退避），探针结果落库进报告页 | `pandanexus patrol --config …` 跑一轮；服务内 `patrol.Loop` 按 `interval_sec` 周期跑 | 单测 `internal/patrol`（4 个，含未到续期点不续期、探测 403 → failed 落库、Loop ctx 取消退出）全绿；真机 `patrol-20261228T065717`：ok，1 条 `probe link/c61lekjsvw6k7dmci 716ms 可拉流（206 + Range 206）`；`probe_record` 1 行 `ok/deep`，`strm_link.check_result=ok` + `last_check_at` 更新，`report` 表摘要含 `details`；`journalctl` 见「低频巡检已启用（轮间隔 600s，每轮抽检 2 条，取链/探测节流 1500ms 起抖动 30%）」 |

补充修复（演练中暴露）：`netdisk` 取链失败响应原本只解析 `code`，115 新接口把业务码放在 `errno` 且文案在 `msg`，
导致「文件不存在/已删除」被归为 unknown(502)。已在 `internal/netdisk/p115_files.go` 解析 `errno`/`msg`，
`internal/linkprovider/p115.go` 的 `p115Status` 映射 `50015 → 404`。

遗留（2026-12-30 更新：前两条已闭合）：
- ~~降级/失效在 P2 是终态（`library.CanTransition` 不允许自动回滚）~~ → **已闭合（W-6）**：新增 `library.CanRecover`，`link_invalid` 降级条目续签成功后自动回到「已入库」（`failure_kind` 清空、`check_result=ok`）；`resource_deleted` 失效仍是终态、不复活。
- ~~`Renew`/`Refresh` 目前只能由 CLI 或后续巡检任务触发，`serve` 尚无周期性续期/失效巡检调度~~ → **已闭合（B-5.1）**：`serve` 内置 `patrol.Loop`（默认 600s/轮、每轮 2 条）到期续期 + 样本抽检 + 失效比例告警。
- ~~**仍待**：降级条目不能直接重新入库~~ → **已闭合（2026-12-30 §16 #6，提交 `53c3ffa`）**：`state.CanIndex` 放行降级（`link_invalid`）直接重入库并清空 `failure_kind`，失效（`resource_deleted`）仍终态拒绝零副作用；`Refresh` 现已由 W-4 入库后自动触发（巡检仍只做续期与抽检，不做重签）。

### 14. 本轮落地（2026-12-30，W-1~W-6）

| 项 | 落地 | 口径/红线 |
|---|---|---|
| W-1 库视图（BR-5.6） | `internal/store/library_view.go` + `/api/v1/library/overview` + `/library` 页 | 概览：总数、状态分布、分类分布（空分类归「未分类」）、最近新增 20 条 |
| W-2 条目搜索（BR-5.7） | `/api/v1/library/search?q=`（LIKE 参数化 + 转义） | 每条给出可播地址（redirect 模式给 `<play_base>/<pickcode>`；direct 模式只给说明）、元数据状态、链路状态 |
| W-3 失效比例（BR-5.4） | `/api/v1/library/health` + 巡检每轮算比例 | 分母＝已检测链路数；阈值 `playback.invalid_alert_ratio`（默认 1%）；超阈值 critical，回落 resolve |
| W-4 库刷新（§6.1） | 新增 `internal/embyclient`：`POST /Library/Refresh` + `X-Emby-Token` 头 | 入库成功后触发；失败只降级、不改条目状态；密钥不落 URL/日志/错误文本 |
| W-5 302 按 Host 派生（§5 遗留） | `internal/server/emby_play.go` 的 `playBaseForRequest` | 仅在**显式**配置 `playback.base_url` 时生效；`X-Forwarded-Host` → `r.Host` → 配置兜底；host 字符集受限 |
| W-6 降级自动恢复（§4.3 遗留） | `internal/library` 的 `CanRecover` + `applyFetched` 成功路径 | 只恢复 `link_invalid`（降级→已入库）；`resource_deleted`（失效）仍是终态；`.strm` 任何情况不删 |

**凭据红线**：BR-5 视图与 API 一律不输出 `strm_link.url` 原文——视图 SQL 根本不读该列，`direct` 模式只回「已回写直链（按播放器 UA 绑定）」。

**新增决策**：

- 302 Location 的「对外地址」按**当次请求 Host** 派生，而非固定配置值——单库双入口的最后一环（客户端连哪个入口就拿哪个入口的地址）。
- Emby 库刷新由**中枢自研**（`internal/embyclient`）触发，与 guard 的只读巡检包彼此独立、零耦合。

**上线验证（xibei16g）**：`/healthz` ok、`/api/v1/health` db=ok、三个新 API 返回真实数据（条目 182 / 分类 综艺 181·未分类 1 / 链路 ok=1）、未登录 401、`/library` 200（网关侧同样 200）、`/play/<pc>` → 302 → CDN Range 206；内网 Host → 内网 Location、公网 Host → 公网 Location；`pandanexus library --action index` 触发 Emby 刷新成功且 item id 7 仍可见；离线 `verify` 124 项全 PASS。

**本轮新增待办**（截至 2026-12-31 已全部闭合，见 §16）：~~`X-Forwarded-Host` 未做可信代理白名单~~（已由 #5 `playback.trusted_proxies` + gateway 重建转发头落地，提交 `8786a6b`）；~~降级条目不能直接重新入库~~（已由 #6 `state.CanIndex` 放行，提交 `53c3ffa`）；两服务同时重启瞬间一次 `SQLITE_BUSY`（共库，3 秒自恢复，非本次改动引入）。

### 15. W-13 入库自动化落地（2026-12-30）

| 项 | 落地 | 口径 |
|---|---|---|
| 刮削落定 → 自动入库 | `internal/metadata` 的 `SetOnScraped` 钩子（落定为 done/missing 后触发，`failed`/`suspended_network` 不触发）→ `library.Index`（幂等） | 回调失败只记日志，不阻塞刮削链、不改刮削任务状态；与刮削落盘的 Emby 刷新共用同一个带最小间隔的刷新钩子（一次刮削只扫一次库） |
| 存量批量补录 | `pandanexus library --action backfill-pickcode`（回填 pickcode）与 `--action index-batch`（批量入库） | 批量**跳过无 pickcode 的条目**（否则 `Index` 会退化成取 115 直链）；只写本地（redirect 模式不调 115）；条目间限速、可 Ctrl-C 中断；结束时合并触发一次扫库 |
| pickcode 回填 | `library.BackfillPickcodes`（目录逐级下钻 + 按目录缓存 → 115 调用量是「目录数」级）；store 用条件 UPDATE（`WHERE p115_pickcode=''`）并发安全 | 只回填 pickcode 与 file id；不改条目状态、不建 `strm_link`（那是入库阶段的事） |
| **文件名匹配口径** | 候选文件名 = `target_path` 的中枢规范名 → `src_path` 的 115 原始名（前者优先，后者兜底） | **BR-3 只规范「目录 + 中枢侧命名」，115 侧文件保留原名**——只按规范名精确匹配会 181/181 全部落空（首跑实证） |
| Emby 侧库 | 线上补建「电视剧」库（`CollectionType=tvshows`，路径 `/media/电视剧`），此前只有「电影」库 | **Emby 4.10 建库端点要 request body**（`{Name,CollectionType,RefreshLibrary,Paths,LibraryOptions}`），query 参数会被忽略；库选项复制电影库并清空刮削/实时监视，守住 INV-1 |

**上线验证（xibei16g）**：回填 `scanned=181 matched=181 updated=181 failed=0`；批量入库后 182 条全部「已入库」、182 个 `.strm`（全部换链地址）、182 行 `strm_link`；Emby **Series 1 + Episode 181 + Movie 1**；`guard check` INV-1~4 全 ok；新集目 `.strm` → `/play/<pc>` → 302 → CDN Range 206。

### 16. BR-5 仍未闭合的项（2026-12-30；同日晚 #3~#8 全部收尾）

| # | 项 | 阻塞在 | 说明 |
|---|---|---|---|
| 1 | ~~V-1 / W-7 局域网端真实客户端起播~~ | **已关闭（2026-12-30 用户定）** | 当前阶段不迁移盒子、只在公网服务器部署，局域网端起播不再作为待办；公网端已验（302 原样、Range 206、不代理、不转码） |
| 2 | ~~M-7 / W-8 剩余子项~~ | **已关闭（2026-12-30 用户定）** | 当前阶段不再追踪「MP 插件清单 / 现状 `.strm` 由谁生成 / 115 请求是否走代理」；神医助手子项已确认「服务器未安装」→ 不适用 |
| 3 | ~~BR-A5 / BR-A9 比例证据未产出~~ | **已完成（2026-12-30）** | 新增 `internal/playbackdrill` + CLI `library --action baseline-scan\|degrade-drill`，比例/归因报告落 `report` 表；线上基线 182/182 ok（100%）、降级演练 3/3（100%）。见 `docs/tech/br-05-playback-drill.md` |
| 4 | ~~失效比例告警阈值初值 1%~~ | **已关闭（2026-12-30）** | `playback.invalid_alert_ratio=0.01` 经线上基线复核（182 条全 ok）保持；样本变大后再调 |
| 5 | ~~`X-Forwarded-Host` 无可信代理白名单~~ | **已完成（2026-12-30）** | 新增 `playback.trusted_proxies`（默认回环 `127.0.0.1/32`、`::1/128`，非法值启动报错）；仅直连对端命中才采信 XFH/XFP；gateway 对不可信入站重建转发头。见 `docs/tech/br-05-trusted-proxies.md` |
| 6 | ~~降级条目不能直接重新入库~~ | **已完成（2026-12-30）** | `CanIndex` 放行降级(`link_invalid`)直接重入库并清空 `failure_kind`；失效(`resource_deleted`)仍终态拒绝且零副作用 |
| 7 | ~~Emby 剧集库重建能力~~ | **已完成（2026-12-30）** | 新增 `pandanexus emby --action ensure-libraries [--dry-run] [--media-mount /media]`：列库/幂等建库（request body），线上 dry-run/real 均 existing 电影+电视剧。见 `docs/tech/emby-libraries.md` |
| 8 | ~~老条目「扬名立万」是 direct 模式~~ | **已完成（2026-12-30）** | 新增 `library --action reset-direct [--pickcode PC]`，线上已执行：182 条全部 redirect（含扬名立万），重复执行幂等 |

> 2026-12-30 晚 6 个子代理（worktree 隔离）并行完成 #3~#8，合并提交 `53c3ffa`(#6) / `4e9db6e`(#4) / `8786a6b`(#5) / `8e3b5e4`(#7) / `3ea8203`(#8) / `bb6c586`(#3)，`verify` PASS=152。部署 `bb6c586` 后真机验收：基线扫描 182/182 ok；降级演练（停中枢）3/3 通过；`ensure-libraries` 双库 existing；`reset-direct` 后 182 条全 redirect；临时库验证 #6 降级重入库成功/失效拒绝且零副作用。详见 `docs/todo.md` §五。

### 17. BR-5.8 起播媒体信息预热（2026-12-31 实测→方案 A 落地）

**背景**：不引入神医助手后，唯一仍成立的痛点是 Emby 4.10 对 `.strm` 的首次探测——首次取播放信息时 Emby 的 ffprobe 会经 `/play/<pickcode>` 302 跟随到 115 拉字节探测，耗时约 3.4s。

**2026-12-31 真机 spike 实测（xibei16g，Emby 4.10.3.0，临时条目后已删）**：

| 观察点 | 结果 |
|---|---|
| nfo 元数据（Title/Overview/Year） | ✅ 正常读取 |
| nfo `<fileinfo>/<streamdetails>` | ❌ **Emby 完全不读**（扫库后 `MediaStreams=[]`、`RunTimeTicks=None`，与假 nfo 内容无关） |
| 扫库阶段是否探测 | ❌ 不探测；探测是**首次 `POST /Items/{id}/PlaybackInfo`（首次起播）时才发生** |
| 首次取播放信息 | Emby 沿 302 到 115 探测真实信息，**耗时 3.36s** |
| 第二次及以后 | **0.015s / 0.036s / 0.040s** → 结果永久缓存在 Emby 库 DB，**不重复探测** |

**结论对原方案的修正**：
- 原主路径「写 nfo 让 Emby 跳过探测」**实测不成立**（Emby 不消费 nfo streamdetails）；
- 原目标「减少重复探测」**也不成立**（每条整生命周期只探一次，之后永久缓存）；
- 唯一真实痛点 = **每条新条目首次起播多等 ~3.4s（一次性）**。

**落地形态（方案 A，2026-12-31 用户拍板）**：入库后由中枢主动向 Emby 发一次 `PlaybackInfo` 触发探测，把 3.4s 从用户首次起播前移到入库后（用户首次起播变 ~15ms 级）。中枢不需安装 ffprobe、不写媒体信息表、不代理播放载荷；每条仍是 1 次 115 探测，只是提前。

**实现**：
- `internal/embyclient/prewarm.go`：`ItemPath(mount, rel)`（`strm_rel_path` → Emby item `Path`，默认挂载 `/media`）与 `PrewarmPath(ctx, itemPath, PrewarmOptions{UserID, Wait, Interval})`：`GET /Users` 取用户 → 轮询 `GET /Users/{id}/Items?Recursive=true&IncludeItemTypes=Movie,Episode&Fields=Path&Path=<itemPath>` 等扫库建出 item（默认等 20s、间隔 1s）→ `POST /Items/{id}/PlaybackInfo`（body `{"UserId":...}`，单次超时 45s）；错误信息打码 API Key；错误前缀「预热超时」「没有可用用户」。
- `internal/store/library_prewarm.go`：`ListIndexedItemsForPrewarm(ctx, limit)` → 只选 `state='已入库' AND strm_rel_path <> ''` 的条目（降级/失效/未入库不预热）。
- 触发点：① CLI `library --action index`（入库成功后，仅 `state=已入库`）；② CLI `library --action refresh`（刷新后仍为 `已入库`）；③ CLI `library --action index-batch`（全部入库完成后一次性）；④ 服务端自动入库钩子 `Server.onScrapedIndexed`（扫库后异步预热，串行锁 `embyPrewarmMu`，90s 超时，失败只记日志不影响条目）。
- CLI：`pandanexus emby --action prewarm [--pickcode PC] [--limit N] [--wait 20s] [--interval 1s] [--media-mount /media]`（存量回填/单条验证）；`pandanexus emby --action ensure-libraries` 保留。
- 配置：`emby.prewarm`（默认 `true`；需同时 `emby.library_refresh=true` 且 `emby.base_url` 非空才生效），`deploy/config.example.yaml` 已补示例。串行预热避免自动入库连续触发时并发探测 115（BR-R1）。
- 红线不变：不引入神医助手或其他 Harmony 注入式插件；不代理播放载荷（BR-5.2）；不改 INV-1/INV-2 语义；预热失败只降级不阻塞入库。
- 相关代码位置：`cmd/pandanexus/library.go`、`cmd/pandanexus/emby.go`、`internal/server/embyrefresh.go`、`internal/server/metadata.go`、`internal/server/server.go`（`embyPrewarmMu`）。
- 存量 182 条回填（2026-12-31 已执行）：`pandanexus library --action reset-direct`（180 条 direct→redirect）+ `pandanexus emby --config /opt/pandanexus/config.yaml --action prewarm --limit 200`；`PrewarmPath` 现校验 `PlaybackInfo` 响应的 `MediaSources` 是否带 `RunTimeTicks`/`MediaStreams`（空则报「预热未生效」，不会把 403 探测当成功）；回填结果：首轮 178 成功/4 瞬时失败（`坑王驾到` S02E80/82/84、S03E28，重试均成功），复查 Emby 182/182 `RunTimeTicks` 与 `MediaStreams` 均非空。
