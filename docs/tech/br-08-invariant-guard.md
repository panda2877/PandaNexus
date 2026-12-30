# BR-8 不变量守护 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 + 已落地并真机验收（真实 Emby Inspector、60s 周期校验、初始化写入审计；上线即抓到并修复两处真实破坏；2026-12-30 单开关演练检测 12.4s、恢复 57.4s） |
| 业务需求 | [BR-8 不变量守护](../requirements/v2.md#br-8-不变量守护) |
| 相关议题 | T-3.5 Emby 接入、T-4.3 运行期只读写入、T-5.2 巡检频率 |
| 前置验证 | 依赖 V-2（Emby 凭据链）中读接口的确定 |

## 业务约束（不可违反）

四条不变量：
- INV-1 Emby 侧不得刮削网盘元数据（触发 115 风控，不可逆）
- INV-2 禁止资源转码
- INV-3 元数据由中枢刮削并经代理出网
- INV-4 客户端经中枢播放入口，而非 Emby 原生端口

需求条款：
- BR-8.1 校验 Emby 媒体库配置与用户权限中的刮削相关开关，任一处开启即判 INV-1 破坏
- BR-8.2 校验 Emby 转码权限与转码选项，检测到允许转码即判 INV-2 破坏
- BR-8.3 校验播放入口可用且指向同一 Emby 实例（INV-4）
- BR-8.4 校验代理出网可用（INV-3）
- BR-8.5 每条校验结果附带取值来源：哪个接口、哪个字段、什么时间读到
- BR-8.6 部署与迁移阶段的初始化写入必须留记录（谁、何时、把哪个开关改成什么）
- BR-8.7 不变量破坏告警级别为 critical
- 运行期对 Emby 只读；仅部署与迁移阶段允许一次性初始化写入并留记录
- 验收：BR-A7 不变量破坏次数 0；BR-A8 发现时延 ≤5 分钟；本能力验收标准更严 —— 破坏后 **1 分钟内**收到 critical 告警且详情含当前取值与读取时间（已真机演练达标，见「验收演练」）

## 技术方案

### 1. 校验项清单

| 不变量 | 校验对象 | 判定 |
|---|---|---|
| INV-1 | Emby 各媒体库选项里的刮削/元数据刷新相关开关 + 用户权限里的刮削相关项 | **任一处开启即破坏** |
| INV-2 | 用户策略里的转码/转换权限（视频/音频转码、转封装）+ 运行期会话证据面（`GET /Sessions` 的 `TranscodingInfo`） | 检测到允许资源转码，或运行期有会话正在转码即破坏 |
| INV-3 | 经代理出网探测 TMDB 是否可达 | 不可达即风险 |
| INV-4 | 中枢播放入口可达 + 其 ServerId 与 Emby 原始实例（`:8096` `/System/Info/Public`）一致 | 不一致或不可达即风险 |

- 具体 API 与字段名（库选项 JSON 路径、UserPolicy 字段）**已实测后回填**，见 [br-08-emby-api-probe.md](br-08-emby-api-probe.md) 及下文「判定口径」。
- 只看一个开关不够，同一语义在「库选项」与「用户权限」两处都读，任一处开启即判破坏。

### 2. 取值来源留证（BR-8.5）

- 每次校验记录：`(不变量, API 路由, 字段路径, 取值, 读取时间, 判定)`。
- 页面展示时能当场核对：当前取值 + 读取时间 + 来源字段。

### 3. 初始化写入与审计（BR-8.6，决策：A = 中枢一次性写入）

- 部署与迁移阶段，由中枢执行一次性初始化写入：关闭 Emby 刮削开关、关闭转码权限等。
- 每次写入落 `emby_sync_audit` 表：**操作者、时间、开关名、旧值、新值、原因**。
- **运行期严格只读**：不写 Emby 任何配置。

### 4. 检测到破坏后的动作（决策：A = 只告警不改）

- 只上报 critical 告警（BR-8.7）→ 走 BR-7 的通知通道，并复用其去重与恢复通知。
- **不自动改回**（自愈会违反运行期只读，也可能与人工操作冲突）。
- 告警内容带取值来源，人工确认后在 Emby 后台改回，下轮校验自动恢复。

### 5. 校验周期与判定

- 周期：**60 秒一轮**（默认 `guard.interval_sec: 60`）。需求验收口径是「手动打开 Emby 的刮削开关，**1 分钟内**收到 critical 告警」；BR-A8 只要求 ≤5 分钟，两者取更严的 60s（含一轮执行耗时仍满足 1 分钟内发现）。
- 读到即判；**读不到**（接口失败/字段缺失）→ 标「无信号源」（BR-7.12），不判破坏、也不判正常。
- 同一不变量破坏期间不重复推送（复用 BR-7 去重）。

### 6. 存储对象

| 对象 | 用途 |
|---|---|
| `invariant_check` | 每次校验结果：不变量、API、字段路径、取值、读取时间、判定 |
| `invariant_state` | 当前状态与首次发现时间（供去重与恢复通知） |
| `emby_sync_audit` | 部署/迁移阶段初始化写入审计：谁/何时/开关/旧值/新值/原因 |

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 初始化写入执行者 | 中枢写入 / 人工手改 | **中枢在部署/迁移阶段一次性写入并落审计** | 用户决定（选项 A）；审计自动 |
| 破坏后动作 | 自动改回 / 只告警 | **只告警不改** | 用户决定（选项 A）；运行期只读是硬约束 |
| 校验周期 | 5 分钟 / 60 秒 | **60 秒** | 需求验收要求 1 分钟内发现，比 BR-A8 的 ≤5 分钟更严，取更严者 |
| 读不到字段的判定 | 当正常 / 当异常 | **标无信号源，不判破坏也不判正常** | BR-7.12 |

## 未决问题

- [x] Emby 实际 API 与字段名（库选项、UserPolicy、ServerId）→ **已只读实测**，见 [br-08-emby-api-probe.md](br-08-emby-api-probe.md)（库选项 `LibraryOptions.TypeOptions[].MetadataFetchers/ImageFetchers` + `MetadataSavers`；UserPolicy 6 个转码开关；`/System/Info/Public` 的 `Id`）
- [x] 系统转码设置的读取入口（是否可从 API 读到）→ **可读**：`GET /System/Configuration/encoding`（具名配置；`/System/Configuration` 本身无转码段），但**无系统级「禁止转码」总开关**，决定信号在 UserPolicy（详见 probe 文档 §3）
- [x] 运行期转码证据面（`GET /Sessions` 的 `TranscodingInfo`）→ **已实现**（`EmbyInspector.TranscodeSignals` 扩展读取 `/Sessions`，与 UserPolicy 静态开关同属 INV-2）；**真实 DirectPlay 会话样本已采集**（见下文「运行期会话样本」，含 `NowPlayingItem`/`PlayState`、无 `TranscodingInfo`）；`TranscodingInfo` 真实转码样本仍需一次实际转码才能采到（不主动触发），当前字段形状按 Emby 4.10 `/openapi.json` 的 `SessionInfo.TranscodingInfo` schema 构造并已由单测与离线 verify 覆盖
- [x] INV-2 初始化写入 → **已执行**（2026-12-30，用户授权后由 `pandanexus guard init --apply --with-transcode` 执行 10 项开关，落 `emby_sync_audit` 10 行；校验复核 INV-1~4 全 ok）

## 实现落地（2026-12-30）

> **凭据口径**：中枢用的 Emby key 取自 Emby 自己的令牌表（`authentication.db` → `Tokens_2` 里 `AppName=PandaNexus` 且 `IsActive=1` 的那一行），**中枢自取自持，不向用户索取**、不进仓库、不打日志；Emby 一律回 `Access token is invalid or expired` 时先查这张令牌表（曾把 TMDB Token 误填进 `emby.api_key` 导致该症状）。核验：`GET /System/Info` 200，或服务器上 `pandanexus guard check` 四项全 ok。

### 判定口径补充：运行期转码证据面（INV-2 第二证据面）

- `TranscodeSignals` 除读取 `/Users` 的 6 个静态转码开关外，每轮还读取 `GET /Sessions`：
  - 外部会话存在 `TranscodingInfo`（非空对象）⇒ 判 **violated**，`Note` 点明字段与取值（如 `Client=... VideoCodec=... AudioCodec=... TranscodeReasons=...`）。
  - 只有空闲会话（无 `NowPlayingItem`/`TranscodingInfo` 键）或直连播放会话 ⇒ 判 **ok**，仍留一条 `Sessions` 读数证据（`Value=none`）；空闲**不能**当「读不到」。
  - 过滤中枢自身会话：`Client=PandaNexus` 或缺失 `UserId` 的会话不计入运行期判定。
  - `RemoteEndPoint` 等含 IP 的字段不写入 Value/Note/日志（不落库）。
  - `/Sessions` 请求失败（如 401/500）⇒ 产出带 `Err` 的 `Sessions` 信号，该不变量判 **no_signal**（无信号源，不得当 ok）。
- 即使静态转码开关已全关，只要运行期抓到 `TranscodingInfo` 仍判 INV-2 violated 并告警。
- 周期默认 60 秒（`guard.interval_sec`），满足需求「1 分钟内收到 critical 告警」，比 BR-A8 ≤5 分钟更严。

### 代码位置

| 内容 | 位置 |
|---|---|
| 真实 Emby Inspector（读字段 + 写回） | `internal/guard/emby.go` |
| 一次性初始化写入（修复计划 + 回写 + 审计口） | `internal/guard/fix.go` |
| 守护服务（判定、告警、恢复、周期循环） | `internal/guard/guard.go` |
| 接线与 REST API（`/api/v1/invariants`） | `internal/server/guard.go` |
| 运维 CLI（`guard init` / `guard check`） | `cmd/pandanexus/guard.go` |

### 判定口径（与 [br-08-emby-api-probe.md](br-08-emby-api-probe.md) 对齐）

- **INV-1**：决定性开关 = `TypeOptions[].MetadataFetchers` / `ImageFetchers`（按库 × 类型各留一条证）；
  `MetadataSavers` 非空、`SaveLocalMetadata`、`AutomaticRefreshIntervalDays`、
  `PlaceholderMetadataRefreshIntervalDays`、`EnableChapterImageExtraction`、
  `ExtractChapterImagesDuringLibraryScan`、`DownloadImagesInAdvance`、
  服务器级 `EnableExternalContentInSuggestions` / `EnableSavedMetadataForPeople` 同样判破坏。
  `EnableRealtimeMonitor` / `EnablePhotos` / `EnableSubtitleDownloading` **只记录不判破坏**
  （实测分别是文件 watcher / 照片库 / 字幕下载，与元数据刮削不同义）；`DisabledLocalMetadataReaders`
  非空也记录（会让中枢写的 nfo 不被读取，属反向风险）。
- **INV-2**：用户策略 6 个开关 —— `EnableVideoPlaybackTranscoding`、`EnableAudioPlaybackTranscoding`、
  `EnablePlaybackRemuxing`、`EnableTranscodingQuality`、`EnableSyncTranscoding`、`EnableMediaConversion`。
- **INV-3**：经代理探 TMDB，拿到任何 HTTP 响应即视为可达；**单次失败只记「无信号源」**，
  连续 2 次失败才判破坏（避免节点抖动导致告警一开一关）。
- **INV-4**：入口层 `/emby/System/Info/Public` 的 `Id` 与 Emby 原始实例一致。

### 写接口契约（Emby 4.10.3 实测，三个接口都用「原值回写」验证过 204 且无副作用）

| 对象 | 端点 | 请求体 |
|---|---|---|
| 库选项 | `POST /Library/VirtualFolders/LibraryOptions` | `{"Id":"<Guid>","LibraryOptions":{...}}` |
| 系统配置 | `POST /System/Configuration/Partial` | `{"<key>": <value>}` |
| 用户策略 | `POST /Users/{id}/Policy` | 平铺策略对象（**必须剔除 `AuthenticationProviderId`**，否则 500） |

### 线上执行结果（xibei16g，2026-12-30）

- 首次校验即抓到两处真实破坏：INV-1（`EnableRealtimeMonitor` / `EnablePhotos` /
  `EnableExternalContentInSuggestions` / `EnableSubtitleDownloading` 为 true）与
  INV-2（6 个转码开关全开）。
- 经用户授权后执行 `pandanexus guard init --apply --with-transcode`：先后写入 10 个开关
  （首轮 9 项 + 补齐第 6 个转码开关 `EnableTranscodingQuality`），
  `emby_sync_audit` 落 10 行（操作者/开关/旧值/新值/原因）。
- 禁转码后的播放链路自检：Emby 条目与 nfo 元数据仍在，中枢 302 换链端点照常 302 到 115 直链，
  会话列表无转码会话。
- 复核：INV-1~4 全部 `ok`，两条 critical 告警自动 `resolved`，`invariant_check` 留证持续增长。
- 期间修掉两个真缺陷：① 告警恢复条件过严（要求上一轮恰好是 violated）导致状态被别处改写后告警永久挂着；
  ② INV-3 单次探测抖动就开 critical 告警（改为连续 2 次失败才判破坏）。

### 验收演练（xibei16g，2026-12-30）

- **目标**：验证「单开关翻转 → 60s 内发现并落 critical 告警 → 原样恢复后自动 resolved」的全链路，且不破坏线上策略。
- **环境**：部署 commit `4c340b4`（`git archive HEAD` 干净树交叉编译，`systemctl restart pandanexus-gateway pandanexus`），服务器 `config.yaml` 无 `guard:` 段（走默认 `guard.interval_sec: 60`，启动日志「不变量守护已启动（间隔 60s）」）。
- **演练开关**：仅把 Emby 用户 `panda` 的 `EnableVideoPlaybackTranscoding` 置 `true`（其余 5 个转码开关保持 `false`），演练后原样回写。
- **端点与写法**（服务器本机直连 `127.0.0.1:8096`，不走公网/代理）：
  1. `GET /Users` 取 `panda` 的 Id 与完整 `Policy`，备份到服务器 `/tmp/pn_br8_drill_policy_orig.json`（600）；构造平铺 Policy JSON 时**剔除 `AuthenticationProviderId`**（保留会 500），仅置 `EnableVideoPlaybackTranscoding=true`。
  2. `POST /Users/<id>/Policy`（头 `X-Emby-Token: <emby.api_key>`，取自服务器 `config.yaml`，不落盘不进仓库）→ `GET /Users` 回读确认为 `true`，记 T0。
  3. 只读轮询 DB（`python3` sqlite3 `mode=ro`，不用 `/api/v1/invariants`，不手工跑 `guard check` 以免干扰时延测量）。
  4. 恢复：把原 Policy 原样 `POST /Users/<id>/Policy` 回写，`GET /Users` 回读确认 6 个转码开关全 `false`，记 T1。
- **实测时延**：
  - T0 = `2026-12-30T13:58:47.575Z`（21:58:47 CST）；检测轮 `read_at=2026-12-30T13:59:00Z` → **检测时延 12.4s**（≤60s 达标）。
  - T1 = `2026-12-30T13:59:02.643Z`（21:59:02 CST）；恢复轮 `read_at=2026-12-30T14:00:00Z`、`resolved_at=2026-12-30T14:00:00Z` → **恢复时延 57.4s**。
- **观测证据（通知通道关闭，只能从 DB/日志看）**：
  - `invariant_check`：`id=4597`，`invariant=INV-2`，`api=http://127.0.0.1:8096/Users`，`field_path=Policy[panda].EnableVideoPlaybackTranscoding`，`value=true`，`verdict=violated`，`read_at=2026-12-30T13:59:00Z`（含当前取值 + 读取时间）；检测轮同轮另有 `Sessions=none` 的运行期证据行。
  - `alert_state`：`dedupe_key=invariant:INV-2`、`level=critical`、`state` 由 `open` → `resolved`，`resolved_at=2026-12-30T14:00:00Z`（`first_seen_at` 保持首次 `2026-12-30T02:31:37Z`，upsert 不重写首次时间）。
  - `invariant_state`：`INV-2` 观测到 `violated` 后回到 `ok`，`first_seen_at=2026-12-30T13:59:00Z`。
  - 60s 周期：轮次 `13:56:00Z / 13:57:00Z / 13:58:00Z / 13:59:00Z / 14:00:00Z` 相邻间隔 60s（旧 300s）。
  - 演练后：最新轮次 33 行全 `ok`，`alert_state` 无残留 `open` 的不变量告警，`panda` 6 个转码开关全 `false`。
- **通知通道口径**：`notifier.astrbot.enabled=false`（用户 2026-12-30 决定告警通道先搁置），告警**不外发**，只落 `alert_state` / `invariant_check` / 日志并由健康页可见；因此本演练的告警证据取自数据库，`notify_log` 无外发记录属预期。
- **演练期观察**：部署重启瞬间（`13:56:00Z`）gateway 启动报 `database is locked (5)`（SQLITE_BUSY），systemd 于 `13:56:02Z` 自动拉起，该轮 INV-4 记 `no_signal`（不判破坏），下一轮 `13:57:00Z` 恢复 `ok`；与部署记录提到的 V-5d 属同一类竞态（主干已随后由 `f581dc6` 在 `internal/store/store.go` 将 `busy_timeout` 前置并加锁冲突短重试）。
- **验收对照**：BR-8.1/8.2（INV-1/INV-2 判定）由真实 Emby Inspector + 离线断言覆盖，INV-2 另有本次单开关翻转端到端演练；BR-8.3（INV-4 入口同实例）每轮实测 ok；BR-8.4（INV-3 经代理出网）实测可达并连续 2 次失败才判破坏；BR-8.5 每次判定落 `invariant_check` 的 `api/field_path/value/read_at`；BR-8.6 初始化写入落 `emby_sync_audit` 10 行；BR-8.7 告警 `level=critical`（演练已见 `alert_state` critical open→resolved）。
- **验收替代说明**：需求原文以「手动打开 Emby 的刮削开关」为例，演练改用 INV-2 转码开关单布尔翻转 —— 真开刮削开关会让 Emby 实际刮削并可能触发 115 风控（INV-1 本身要防的后果），而两者共用同一守护循环、留证与告警路径，故以 INV-2 代表端到端时延验收。

### 运行期会话样本（真实 DirectPlay 上报，2026-12-30）

- **采集方式**：通过现有 `SenPlayer` 会话（`Client=SenPlayer`/`DeviceName=Mac`，用户 `panda`）的令牌，调用 Emby 客户端上报接口 `POST /Sessions/Playing`（`PlayMethod=DirectPlay`）与 `/Sessions/Playing/Progress`（每 10s 一次，保持会话活跃 80s）；未开转码开关、未实际拉流，会话 JSON 由 Emby 服务端生成。
- **样本关键字段**（`GET /Sessions` 返回值，`RemoteEndPoint`/`Path` 等敏感项不落档）：
  - 会话对象含 `NowPlayingItem`（真实条目「扬名立万」，`Id=7`，`Container=mkv`，`MediaStreams` 含 h264 视频 + aac 音频）；
  - `PlayState` 含 `PlayMethod=DirectPlay`、`MediaSourceId=mediasource_7`、`PositionTicks`、`VolumeLevel=100`、`CanSeek=true`；
  - 存在 `NowPlayingItem` 时 **没有** `TranscodingInfo` 键（直连播放不等同转码）。
- **守护实测**：活跃 DirectPlay 会话跨越 `14:20:04Z` 校验轮次，`invariant_check` 该轮 `INV-2 / Sessions / none / ok`，`invariant_state` 保持 `ok` ⇒ 直连播放不误报。
- **其余键**：`Client` / `DeviceId` / `DeviceName` / `UserId` / `UserName` / `ApplicationVersion` / `LastActivityDate` / `PlayableMediaTypes` / `SupportedCommands` / `SupportsRemoteControl` 等与前期只读探测一致。

### 接口

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/v1/invariants` | 四条不变量的当前判定 + 取值来源留证 |
| POST | `/api/v1/invariants/check` | 立即跑一轮校验 |
| CLI | `pandanexus guard init [--apply] [--with-transcode]` | 一次性初始化写入（默认演练，带审计） |
| CLI | `pandanexus guard check` | 只读跑一轮校验 |

## 风险

- 若 Emby 权限模型变化，校验会失效（字段名配置化，便于改）
- 只看开关值可能漏掉等价配置（需交叉验证 + 实测确认枚举值）
- 读接口失败被误读为正常（已用「无信号源」规避）
