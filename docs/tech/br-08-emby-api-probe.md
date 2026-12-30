# BR-8 附：Emby API 只读实测（M-8 / M-9 / M-14 预研）

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已实测（只读；未调用任何写接口） |
| 实测日期 | 2026-12-30 |
| 实例 | Emby **4.10.3.0**（容器 `emby`，`127.0.0.1:8096`），`ServerName=493f33657859`，**ServerId `27eb353a39c645a7931e577727156acd`** |
| 入口 | 公网 `http://103.39.66.167:60725/emby`（= 4711→ `pandanexus gateway` `:8080` → `/emby/*` 反代到 `:8096`） |
| 凭据 | 中枢 `config.yaml` 已有 `emby.api_key`（32 位十六进制，**值一律打码 `***`**，不入文档/日志）；实测时用请求头 `X-Emby-Token` 传递 |
| 只读约束 | 全程仅 `GET`；`POST /Library/Refresh`、`POST /System/Configuration/{Key}`、`POST /Auth/Keys` 等写接口**只记录端点名、未调用** |
| 关联 | [BR-8 不变量守护](br-08-invariant-guard.md)（字段回填目标）、[BR-5 媒体库与播放入口](br-05-library-playback.md)（§6.2 M-8 清单）、[BR-6 客户端接入](br-06-client-onboarding.md)、[BR-10 统一入口](br-10-entry-auth.md) |

## 1. 端点实测结果

调用位置：xibei16g 本机（`127.0.0.1:8096` 直连 Emby，或 `127.0.0.1:8080` 经入口反代）；另有一组从开发机经公网 `103.39.66.167:60725` 匿名验证。

| 端点 | 鉴权 | 结果 | 要点 |
|---|---|---|---|
| `GET /emby/System/Info/Public`（公网匿名） | 无 | **200** | `{"ServerName":"493f33657859","Version":"4.10.3.0","Id":"27eb353a39c645a7931e577727156acd"}`；与原生 `:8096/System/Info/Public` **同 ServerId**（INV-4 可比对） |
| `GET /System/Info/Public`（公网根路径，无 `/emby`） | 无 | **303** → `/login` | 入口把非 `/emby/*` 请求发给中枢自己（中枢未登录即跳 `/login`）⇒ **客户端地址必须带 `/emby` 前缀**（M-14） |
| `GET /System/Info` | `X-Emby-Token` | 200（818 B） | 含 `Id`(ServerId)、`Version`、`ServerName`、`HasPendingRestart`、`IsShuttingDown`、`HttpServerPortNumber`、`HasUpdateAvailable`、`OperatingSystemDisplayName` 等；未带 token → **401** `Access token is invalid or expired.` |
| `GET /System/Configuration` | token | 200（1712 B） | 序列化后的 `ServerConfiguration`：`IsStartupWizardCompleted=true`、`EnableRealtimeMonitor` 不在此处、`RemoteClientBitrateLimit=0`、`SimultaneousStreamLimit=0`、`MigratedLibraryOptionsToDb=true`、`EnableUPnP=true`、`ProxyHeaderMode=AllAddresses`。**无任何 transcod*/编码类字段**（见 §3 M-9） |
| `GET /System/Configuration/encoding` | token | **200**（477 B） | Emby 4.10 把转码设置放在**具名配置**里（`GET /System/Configuration/{Key}`）：`{"EncodingThreadCount":-1,"ExtractionThreadCount":1,"DownMixAudioBoost":2,"EnableThrottling":false,"ThrottleBufferSize":120,"ThrottleHysteresis":8,"ThrottlingMethod":"ByStreamBufferSize","H264Crf":23,"EnableHardwareEncoding":true,"EnableSubtitleExtraction":true,"EnableOnTheFlyAttachmentExtraction":true,"CodecConfigurations":[],"HardwareAccelerationMode":1,"EnableHardwareToneMapping":false,"EnableSoftwareToneMapping":false,"TranscodingMaxWidth":0,"EnableHevcEncoding":false}` —— **这就是 M-9 的读取入口** |
| `GET /System/Configuration/branding` / `metadata` / `xbmcmetadata` / `dlna` | token | 200 | `{}` / `{"UseFileCreationTimeForDateAdded":true}` / `{"ReleaseDateFormat":"yyyy-MM-dd","SaveImagePathsInNfoFiles":false}` / `{"EnablePlayTo":true,"EnableServer":false,"EnableDebugLog":false}` |
| `GET /System/Configuration/zeroconf` | token | **500** | `Sequence contains no matching element`（该具名配置不存在，属正常缺省；说明 `{Key}` 未做键白名单，缺键 500） |
| `GET /Sessions` | token | 200（1337 B） | 见 §2.4 会话字段；当前 2 个会话：`Client=PandaNexus`（中枢自己，`PlayableMediaTypes=[]`，空闲）与 `Client=SenPlayer`（`DeviceName=Mac`、`ApplicationVersion=6.4.3`、`PlaylistLength=1`，空闲无 `NowPlayingItem`） |
| `GET /Library/VirtualFolders` | token | 200（1988 B） | **只有 1 个库**：`Name=电影`、`Locations=["/media/电影"]`、`CollectionType=movies`、`ItemId=3`、`Guid=8c0a0591…`；`LibraryOptions` 65 个字段全量返回（见 §2.2）。**无剧集库** |
| `GET /Users` | token | 200（2071 B） | 1 个用户 `panda`（`IsAdministrator=true`、`HasPassword=true`、`LastLoginDate=2026-12-28T08:02:56Z`），含完整 `Policy`（47 字段，见 §2.3）。用户 `Id` 打码 `b383***0e` |
| `GET /Users/Public` | 无 | 200 | 经公网入口 → **`[]`**（有密码用户不列出）；经 `127.0.0.1:8080` → 列出 `panda`。⇒ 公网客户端**不能靠公开用户列表**，必须手输用户名/密码 |
| `GET /Plugins` | token | 200（2633 B） | 19 个插件，**全部是 Emby 自带/官方**：Backup & Restore、Bluray/Dvd Folder Support、Cinema Intros、DLNA、Emby Guide Data、Fanart.tv、M3U TV Tuner、MusicBrainz、Nfo Metadata、OMDb、Open Subtitles、Port Mapper、Studio Images、TheAudioDb、TheMovieDb、TheTVDB、Webhooks、XmlTV。**无 StrmAssistant（神医助手）** |
| `GET /Items?Ids=7&Fields=Path,ProviderIds` | token | 200 | `Name=扬名立万`、`Id=7`、`Path=/media/电影/华语电影/扬名立万 (2021)/扬名立万 (2021) - 1080p.strm`、`ProviderIds={"Tmdb":"895435"}`、`ServerId=27eb…`（BR-4/BR-5 已通） |
| 磁盘复核 `/opt/emby/config/plugins` | — | — | `ls` 20 个 dll：AudioDb、BlurayMounter、DvdMounter、Emby.Dlna、Emby.M3UTuner、Emby.PortMapper、Emby.Server.CinemaMode、Emby.Webhooks、Emby.XmlTV、EmbyGuideData、Fanart、MBBackup、MovieDb、MusicBrainz、NfoMetadata、OMDb、OpenSubtitles、StudioImages、Tvdb + `Emby.Server.Implementations`。**无 `StrmAssistant.dll`**；Emby 日志里也搜不到 `StrmAssistant` |
| `GET /openapi.json`（Emby 自带 OpenAPI 3.0.1） | 无 | 200（3.5 MB） | 433 paths / 338 schemas，字段名的权威来源（本次用它对字段名） |
| `POST /Library/Refresh` | token | **已知端点，未调用** | OpenAPI `summary="Starts a library scan"`，无参数。中枢 `config.yaml` 已开 `emby.library_refresh: true` |
| `POST /System/Configuration/{Key}`、`POST /System/Configuration`、`POST /System/Configuration/Partial` | token | 已知端点，未调用 | 写配置用 |
| `POST /Library/VirtualFolders/LibraryOptions`（及 `/Paths/Update`、`/Name`、`/Delete`） | token | 已知端点，未调用 | 改库选项（部署/迁移阶段一次性初始化写入要走这里，须落 `emby_sync_audit`） |
| `GET|POST|DELETE /Auth/Keys`、`POST /Auth/Keys/{Key}/Delete` | token | 已知端点，未调用（**也不提供只读列表实测**：返回体含明文 Key，会污染日志） | API Key 增删 |
| `POST /Sessions/Playing`、`/Sessions/Playing/Progress`、`/Sessions/Playing/Stopped`、`/Sessions/Playing/Ping` | 客户端 token | 已知端点，未调用 | 客户端上报播放状态（中枢不写） |
| `GET|POST /Items/{Id}/PlaybackInfo` | token | 已知端点，**未调用**（`POST` 会登记设备/生成播放会话，按只读红线跳过） | 播放计划；**注**：(GET) 也会返回 `TranscodingUrl`/`PlayMethod`，BR-5 已证明「带转码参数的拉流请求会放过给 Emby 转码」 |

### 1.1 API Key 验证方式（M-8 第 1 项）

四种传法实测均可用（200），坏 key 一律 401 `Access token is invalid or expired.`（35 B 纯文本）：

| 传法 | 实测 |
|---|---|
| 头 `X-Emby-Token: ***` | 200（**推荐**，不进 URL，不落访问日志） |
| 查询串 `?api_key=***` | 200（会进日志/Referer，不建议） |
| 头 `Authorization: Emby Token="***"` | 200 |
| 头 `X-Emby-Authorization: Emby Client="probe", Device="probe", DeviceId="probe", Version="1.0", Token="***"` | 200 |

- Key 归属：`authentication.db` 的 `Tokens_2` 表 `Id=2 / AppName=PandaNexus / IsActive=1`（既有记录，见 `docs/todo.md` 2026-12-30 条目）；长度 32 位十六进制。**无需重新生成**。
- 生成步骤（如将来要换 Key，用户操作）：Emby 后台 → 右上齿轮 **高级 / Advanced** → **API Keys** → 新建 → 填名称（如 `PandaNexus`，对应 `AppName`）→ 复制生成值 → 写入 `/opt/pandanexus/config.yaml` 的 `emby.api_key` → `systemctl restart pandanexus`。（本次未调用 `POST /Auth/Keys`。）
- 401 的排查顺序：先查 `emby.api_key` 是否被别的凭据（如 TMDB v4 JWT，244 字符）串位；再从 `authentication.db` 的 `Tokens_2` 取回原 key。

### 1.2 前缀与路径细节（M-14 证据）

| 请求 | 结果 | 说明 |
|---|---|---|
| `/emby/System/Info/Public` | 200 | 正确写法 |
| `/emby`、`/emby/` | 302（0 B，无 Location 体） | 入口对空尾路径重定向 |
| `/emby/web/index.html` | 200（14266 B） | Emby 自带 Web UI 可经入口打开 |
| `/emby/emby/System/Info/Public` | **200** | 入口只剥一层 `/emby`，Emby 自己又容忍一层前缀 ⇒ **多写一层也能通，但不能依赖**（客户端若自带补前缀逻辑会变双前缀） |
| `/System/Info/Public`（无前缀） | 303 → `/login` | 落到中枢页面，**不是 Emby** |
| `/emby/System/Info`、`/emby/Sessions`（匿名） | 401 | 透传 Emby 的 401 原文，鉴权不被入口接管（BR-10.3 一致） |
| `/emby/System/Info`、`/emby/Users`（带 token） | 200，与直连 `:8096` 同字节数 | 入口原样透传头与体 |

## 2. M-8 逐项结论

### 2.1 库选项 → 刮削开关（INV-1 取值来源）

`GET /Library/VirtualFolders` 每库带 `LibraryOptions`（65 字段）。Emby 4.10 已把库选项迁到 DB（`ServerConfiguration.MigratedLibraryOptionsToDb=true`），**没有独立的库配置文件可读**，只能读这个接口。

刮削相关的字段路径（`LibraryOptions.<字段>`）：

| 字段 | 语义 | 当前实测值（电影库） | INV-1 判定 |
|---|---|---|---|
| `TypeOptions[].MetadataFetchers` | 按类型的**元数据下载器**勾选列表（= 真正会去外网刮的开关） | `TypeOptions` 为 **空数组 `[]`** | 无勾选 ⇒ 未破坏 |
| `TypeOptions[].MetadataFetcherOrder` | 下载器顺序 | 同上（空） | — |
| `TypeOptions[].ImageFetchers` / `ImageFetcherOrder` | 按类型的**图片抓取器**勾选列表 | 同上（空） | 无勾选 ⇒ 未破坏 |
| `TypeOptions[].ImageOptions` / `Type` | 图片语言选项 / 类型名（如 `Movie`） | 同上（空） | — |
| `MetadataSavers` | 元数据**写回**器（NFO 写入等） | `[]` | 未启用写回（不触发网盘刮削） |
| `DisabledLocalMetadataReaders` | 本地 NFO/图片读取器**禁用**列表（**反向**字段：空 = 本地读取全开） | `[]` | 本地 NFO 读取开启 ⇒ BR-4 产物可被消费 |
| `SaveLocalMetadata` | 是否把元数据写回媒体目录 | `false` | 不写盘 |
| `DownloadImagesInAdvance` | 入库前预下载图片 | `false` | — |
| `EnableChapterImageExtraction` / `ExtractChapterImagesDuringLibraryScan` | 章节图抽帧（会带动转码/ffmpeg） | `false` / `false` | 与 INV-2 也相关，已关 |
| `EnableRealtimeMonitor` | 实时文件监控（仅文件系统 watcher，不涉刮削） | `true` | 不影响 INV-1 |
| `SaveLocalThumbnailSets`、`EnablePhotos`、`ImportPlaylists` | 其它库选项 | `false` / `true` / `true` | 与四个不变量无关，记此备查 |

- 判据建议（写进 `ScrapeSignals`）：`TypeOptions[].MetadataFetchers` 或 `ImageFetchers` **任一非空** → INV-1 破坏；`MetadataSavers` 非空同样报警（等价刮削写入）。库数量按 `Library/VirtualFolders` 遍历，**每库每类型各出一条 Signal**（BR-8.5 要「哪个接口、哪个字段、什么取值」）。
- 用户侧刮削相关权限：`UserPolicy` 里 **没有**「允许刮削」字段（刮削是管理员级、按库配置的），故 BR-8.1 的「用户权限里的刮削相关项」在 Emby 4.10 **无对应字段** ⇒ 该处按「无信号源（字段不存在）」处理，不要伪造 ok。真正与用户相关的外网抓取开关是 `EnableSubtitleDownloading`（字幕下载，当前 `true`，与 INV-1 的「元数据刮削」不同义，建议**不**纳入 INV-1，避免误判）。
- ⚠️ 只读限制：`TypeOptions` 为空是「从未勾选」还是「未初始化」无法在只读下区分。若要确认字段名与结构，只能在 Emby 后台勾一次再取消（**需用户操作，违背本次只读**），或用 `POST /Library/VirtualFolders/LibraryOptions` 读回写（禁止）。当前把「空数组 = 无勾选 = 未破坏」定为判据，并在页面上原样展示 `[]`。

### 2.2 UserPolicy → 转码字段（INV-2 取值来源）

`GET /Users` → `[].Policy`（47 字段）。转码/转换相关（全部为 `boolean`，OpenAPI `UserPolicy` 已确认字段名）：

| 字段路径 | 语义 | 当前实测值（用户 `panda`） | INV-2 |
|---|---|---|---|
| `Policy.EnableVideoPlaybackTranscoding` | 允许视频转码 | **`true`** | **破坏** |
| `Policy.EnableAudioPlaybackTranscoding` | 允许音频转码 | **`true`** | **破坏** |
| `Policy.EnablePlaybackRemuxing` | 允许转封装（remux，不重编码） | **`true`** | **破坏** |
| `Policy.EnableTranscodingQuality` | 允许客户端选择转码质量 | **`true`** | **破坏** |
| `Policy.EnableMediaConversion` | 允许媒体转换（下载式转换） | **`true`** | **破坏**（转换任务同样吃 NAS/CPU、且会拉全量文件） |
| `Policy.EnableSyncTranscoding` | 允许离线同步转码 | **`true`** | **破坏** |
| `Policy.EnableMediaPlayback` | 允许播放（须保持 `true`，不是转码开关） | `true` | — |
| `Policy.RemoteClientBitrateLimit` / `Policy.SimultaneousStreamLimit` | 远程码率限制 / 并发流限制 | `0` / `0`（=不限） | 非转码开关；限流会诱导客户端降码率→触发转码，建议一并记录**值**但**不判**破坏 |

- 采集时实机状态（2026-12-30 只读探测快照）：`panda` 是**管理员**且上表 6 个转码开关**全开** ⇒ 当时若接上紧守护 INV-2 会立刻判 violated（真实读数，不是脚本错误）。**已解决（2026-12-30 当晚）**：用户授权后由 `pandanexus guard init --apply --with-transcode` 一次性写入关闭 6 个开关，`emby_sync_audit` 落 10 行；当前 6 开关全 `false`、INV-2 判 `ok`。上表「当前实测值」为探测时快照。
- 写入通道（将来用）：`POST /Users/{Id}/Policy`（OpenAPI 有对应路由）或 `POST /Users/{Id}`；判定要**读回校验**。

### 2.3 会话 → 播放状态字段（BR-5 §8 播放状态）

`GET /Sessions`（参数 `Id`、`DeviceId`、`ControllableByUserId`）返回 `Session.SessionInfo[]`。真实会话实测（当前两个都是空闲会话，故无 `NowPlayingItem` 键）：

```json
{"PlayState":{"CanSeek":false,"IsPaused":false,"IsMuted":false,"RepeatMode":"RepeatNone","SleepTimerMode":"None","SubtitleOffset":0,"Shuffle":false,"PlaybackRate":1},
 "AdditionalUsers":[],"RemoteEndPoint":"112.97.87.118","Protocol":"HTTP/1.1","PlayableMediaTypes":[],
 "PlaylistIndex":0,"PlaylistLength":1,"Id":"0cbb***28","ServerId":"27eb353a39c645a7931e577727156acd","UserId":"b383***0e","UserName":"panda",
 "Client":"SenPlayer","LastActivityDate":"2026-12-28T08:02:43.0361693Z","DeviceName":"Mac","InternalDeviceId":5,
 "DeviceId":"6F35***9A","ApplicationVersion":"6.4.3","SupportedCommands":[],"SupportsRemoteControl":false}
```

字段路径清单（`Session.SessionInfo` 由 `/openapi.json` 确认，共 26 个字段）：

| 用途 | 字段路径 | 说明 |
|---|---|---|
| 是否在播 | `NowPlayingItem`（`BaseItemDto`）/ `NowPlayingItem.Id` / `.Name` / `.Type` / `.Path` | **播放中才出现**；空闲会话整个键缺失 ⇒ 判「空闲」不能判「读不到」 |
| 会话身份 | `Id`、`DeviceId`、`DeviceName`、`Client`、`ApplicationVersion`、`RemoteEndPoint` | `Client=SenPlayer` 即用户现用客户端；`RemoteEndPoint` 是公网 IP（**打码后再入日志**） |
| 谁在看 | `UserName`、`UserId`（无登录的会话如 `Client=PandaNexus` 无这两个键） | 中枢自己那条会话 `Client=PandaNexus` 需**过滤掉**（`UserId` 缺失 或 `Client==中枢自身`） |
| 播放进度 | `PlayState.PositionTicks`、`PlayState.IsPaused`、`PlayState.IsMuted`、`PlayState.PlaybackRate`、`PlayState.PlayMethod`、`PlayState.MediaSourceId`、`PlayState.AudioStreamIndex`、`PlayState.SubtitleStreamIndex`、`PlayState.VolumeLevel`、`PlayState.CanSeek` | `PlayState` 为 `PlayerStateInfo`（OpenAPI 16 字段）；空闲会话只有 `CanSeek/IsPaused/IsMuted/RepeatMode/SleepTimerMode/SubtitleOffset/Shuffle/PlaybackRate` 出现，**`PositionTicks`/`PlayMethod`/`MediaSourceId` 等播放中才有** |
| **是否在转码** | `TranscodingInfo`（播放中走转码才出现即表示实际转码）及其 `VideoCodec`、`AudioCodec`、`Container`、`IsVideoDirect`、`IsAudioDirect`、`Bitrate`、`VideoBitrate`、`AudioBitrate`、`TranscodeReasons`（`TranscodeReason` 枚举）、`CompletionPercentage`、`VideoDecoder/VideoEncoder(+IsHardware/HwAccel)`、`CurrentCpuUsage`、`CurrentThrottle` | 这是**运行期**检测「发生了转码」的字段（INV-2 的第二个证据面，可与 `UserPolicy` 静态开关互补）；OpenAPI 路由里**没有** `/Transcoding/*` 端点，转码在此暴露；**直连播放（`PlayMethod=DirectPlay`）会话整个键缺失**，不得据此判「无法判断」或误报转码 |
| 队列 | `PlaylistIndex`、`PlaylistLength`、`PlaylistItemId`、`PlayableMediaTypes` | `SenPlayer` 会话 `PlaylistLength=1` |

✅ **已补一条播放中样本（2026-12-30，DirectPlay）**：经现有 `SenPlayer` 会话令牌调 Emby 客户端上报 `POST /Sessions/Playing` + `/Sessions/Playing/Progress`（每 10s）维持 80s，未开转码开关、未拉流。实测 `GET /Sessions`：`NowPlayingItem` 有真条目（`Id=7`「扬名立万」，`Container=mkv`，h264 视频 + aac 音频，25 章），`PlayState` 含 `PlayMethod=DirectPlay`、`MediaSourceId=mediasource_7`、`PositionTicks`、`VolumeLevel=100`、`CanSeek=true`；**无 `TranscodingInfo` 键**；`POST /Sessions/Playing/Stopped` 后回空闲会话。`TranscodingInfo` 字段名仍取自 `/openapi.json`（转码场景真实样本需临时开转码开关，按用户决定不触发，待补录；见 `docs/tech/br-08-invariant-guard.md`「运行期会话样本」）

### 2.4 库刷新接口

- `POST /Library/Refresh`（无参数，`summary="Starts a library scan"`）——**已知端点，未调用**。与现有 `config.yaml` 的 `emby.library_refresh: true` 对应。
- 只刷一个库的情况下 Emby 还有 `POST /Library/Media/Updated`（客户端上报新增/改动路径，`Path/UpdateType`）与 `POST /Library/VirtualFolders/...` 系列；BR-5 §6.1「写 `.strm` 后触发扫描」用 `/Library/Refresh` 即可（全库扫；若量大再评估 `Media/Updated` 精准上报）。
- 鉴权：需管理员 token（`panda` 是管理员，同一把 key 可用）。

### 2.5 神医助手（StrmAssistant）配置键

- `GET /Plugins` 19 个插件里**没有** StrmAssistant；`/opt/emby/config/plugins` `ls` 里**没有** `StrmAssistant.dll`；Emby 日志 0 命中。⇒ **当前 Emby 实例未安装神医助手**，因此**没有「插件配置键」可读**，M-8 的这一项**不适用 / 无信号源**。
- 与 BR-5 §3.1 一致：中枢自研 `.strm` 生成与续期，**不依赖** StrmAssistant；M-7 的结论亦可据此收敛（现网根本没有它，播放链路已由 `gateway` + `/play/<pickcode>` 跑通）。

### 2.6 ServerId

- `27eb353a39c645a7931e577727156acd`，三处一致：公网入口 `/emby/System/Info/Public`、原生 `127.0.0.1:8096/System/Info/Public`、`GET /System/Info` 的 `Id`、`GET /Items` 的 `ServerId`、`GET /Users` 的 `ServerId`。
- INV-4 校验可直接比对「入口 `/emby/System/Info/Public` 的 `Id`」与「原生 `:8096/System/Info/Public` 的 `Id`」，**匿名即可，不需要 key**（与 `internal/guard/guard.go` 现有 `ServerID(ctx, baseURL)` 设计吻合；注意字段名是 `Id`，不是 `ServerId`——`ServerId` 是 `SessionInfo`/`BaseItemDto`/`UserDto` 里的字段名）。

## 3. M-9：系统转码设置的读取入口（结论：可读，但只是「编码参数」不是「总开关」）

1. **`GET /System/Configuration`（`ServerConfiguration`）里没有转码段** —— 复核成立；OpenAPI 的 `ServerConfiguration` 属性里含 `ranscod`/`ncod` 的只有 `RemoteClientBitrateLimit` 一个（远程码率上限，当前 0）。
2. **真正的转码设置入口 = `GET /System/Configuration/encoding`**（Emby 4.10 的具名配置 `{Key}=encoding`，返回 `EncodingOptions` JSON，见 §1 实测值）：`EnableHardwareEncoding=true`、`HardwareAccelerationMode=1`（硬解模式）、`EnableHevcEncoding=false`、`EnableThrottling=false`、`H264Crf=23`、`TranscodingMaxWidth=0`、`EncodingThreadCount=-1`、`ExtractionThreadCount=1`、`EnableSubtitleExtraction=true`、`EnableOnTheFlyAttachmentExtraction=true`、`EnableHardwareToneMapping/EnableSoftwareToneMapping=false`、`CodecConfigurations=[]`。OpenAPI 里 `EncodingOptions` schema 为空壳（自由对象），字段名只能靠实测拿，已在此记录。
3. **没有任何「禁止转码」的系统级布尔总开关**：Emby 4.10 的转码开关粒度在**用户策略**（`UserPolicy.EnableVideoPlaybackTranscoding` 等，§2.2），系统层只有编码参数/硬件加速/限流。OpenAPI 433 条路由里**没有任何 `/Transcoding*` 路径**（只有 schema `TranscodingInfo`/`TranscodingProfile`/`TranscodeReason`）。
4. ⇒ **给 BR-8.2 的落地口径**（建议）：
   - INV-2 的**决定性好信号**＝每个用户的 `UserPolicy` 六个字段（§2.2），任一为 `true` 即 violated；
   - `GET /System/Configuration/encoding` 作为**辅助记录项**（`EnableHardwareEncoding`、`HardwareAccelerationMode`、`EnableThrottling`、`EnableHevcEncoding`、`TranscodingMaxWidth`），取值只记录不判破坏；若 `EnableHardwareEncoding=true` 且策略层被关，属「软开关开着但无权限」——**告警文案应点明是哪个字段**；
   - 运行期补充证据面：`GET /Sessions` 的 `TranscodingInfo` 存在即说明真的在转码（BR-8.2 的「已发生」判定）。
5. 写通道（将来初始化写入用）：`POST /System/Configuration/encoding`（未调用）。

## 4. M-14：`/emby` 前缀与客户端配置指引草稿（已由 BR-6 定稿吸收）

> 本节口径已由 BR-6 实现定稿吸收，正式指引以 [br-06-client-onboarding.md](br-06-client-onboarding.md)「实现落地」与 `/onboard` 页面为准。

### 4.1 结论（入口前缀行为）

- 入口网关只对 **`/emby` + 一层剩余路径**做 Emby 反代：`/emby/System/Info/Public` → 200；`/System/Info/Public`（无前缀）→ **303 到中枢 `/login`**（不是 Emby）；`/emby/emby/...` 也 200，因为 Emby 自己会再容忍一层前缀（**不可依赖**）。
- ⇒ **客户端地址必须显式包含 `/emby`**，且**只能含一层**。
- 公网/局域网：入口同一套地址形态，只是主机端口不同（BR-5 §5）。公网入口 `http://103.39.66.167:60725/emby`（frp `60725` → gateway `0.0.0.0:8080` → 中枢 `127.0.0.1:8081` → Emby `127.0.0.1:8096`）。内网入口形态已定：xibei16g 网卡 IP `172.16.0.13`、gateway 监听 `0.0.0.0:8080`，即 `http://172.16.0.13:8080/emby`，由 `server.lan_base_url` 配置（留空回退 `server.base_url`）；**验收以 xibei16g 公网入口为准，不要求盒子/内网实测**。
- 匿名可探：`GET /emby/System/Info/Public`（200，ServerId 可核对）；`GET /emby/Users/Public` 公网返回 **`[]`**（有密码用户不列）⇒ 登录页/客户端不要指望「自动列出用户」，直接输用户名密码。
- 鉴权仍由 Emby 负责（`/emby/System/Info`、`/emby/Sessions` 匿名 401，原文透传；入口不改写）。

### 4.2 客户端配置指引草稿（已由 BR-6 定稿吸收，见 [br-06-client-onboarding.md](br-06-client-onboarding.md)「实现落地」）

**通用（任何支持 Emby 协议的客户端，含 Android/电视/Apple TV 等）**

| 项 | 填什么 |
|---|---|
| 服务器地址 | `http://103.39.66.167:60725/emby`（家外）／`http://<内网 IP>:<入口端口>/emby`（家里）——**末尾必须带 `/emby`**，不要写 `:8096`，不要写 `:18096`，不要带结尾斜杠以外的路径 |
| 用户名 / 密码 | Emby 用户 `panda` 与自己的密码（**手输**，客户端自动列用户会得到空列表） |
| 不要做 | 不要用「自动发现/搜索服务器」（SSDP 只有绿联 agent 应答，现实测公网也扫不到） |
| 连接到别的实例的判定 | 「已连上」的核对方式：`GET <地址>/System/Info/Public` 应返回 `Id=27eb353a39c645a7931e577727156acd`、`Version=4.10.3.0`；看到登录页是中枢自己的页面 ⇒ 地址漏了 `/emby` |

**SenPlayer（iOS/macOS，用户现用，实测会话 `ApplicationVersion=6.4.3`、`DeviceName=Mac`）**

1. 「添加服务器 / Add Server」→ 选 **Emby**（不要选 Jellyfin，后者 API 路径不同）。
2. 地址栏填 `http://103.39.66.167:60725/emby`（家外）或 `http://<内网 IP>:<入口端口>/emby`（家里）。
   - 有的版本把「主机」和「端口」分两栏：**主机只填 IP**（`103.39.66.167`）、**端口填 `60725`**，然后在「路径 / Path」栏填 **`/emby`**；若该版本没有路径栏，就把完整地址贴进单栏输入框。
   - 若该客户端会在地址后自动拼 `/emby`（部分版本会），请用单栏完整地址并核验最终请求是 `/emby/System/Info/Public`（一层），不要写成 `/emby/emby/...`。
3. 用户名 `panda` + 密码登录；不勾「记住密码」以外的额外选项。
4. 进入后确认能看到「电影」库与条目（`扬名立万`），点开能起播（`.strm` → 中枢 302 → 115 CDN，载荷不经盒子）。

**PC（Emby 客户端，破解版，用户现用且正常，不干预）**

- 同样填 `http://103.39.66.167:60725/emby` 即可；若其「服务器地址」要求带端口与路径，按上面单栏写法填完整 URL。

**核对清单（指引自测，5 分钟内完成）**

| 检查 | 期望 |
|---|---|
| `curl -m 8 http://<入口>/emby/System/Info/Public` | 200，`Id=27eb353a39c645a7931e577727156acd`、`Version=4.10.3.0` |
| `curl -m 8 http://<入口>/System/Info/Public` | 303 → `/login`（= 地址漏了 `/emby` 的典型症状） |
| 登录后播一部 | 起播成功；`/emby/Sessions` 可见该客户端会话（`Client`/`DeviceName`/`PlayState`） |

## 5. 被阻塞 / 待用户操作项

| 项 | 现状 | 需要谁做什么 |
|---|---|---|
| Emby API Key | **已有**（`config.yaml` 的 `emby.api_key`，32 位 hex，`***`），本次全部只读实测已跑通 | 无需操作（若将来要换：后台 高级 → API Keys → 新建 → 写入 config → 重启中枢） |
| INV-2 初始化写入 | ✅ **已完成（2026-12-30）**：探测时 6 个转码开关全开，用户授权后由中枢 `guard init --apply --with-transcode` 一次性关闭并落 `emby_sync_audit` 10 行；现全 `false`、INV-2 `ok` | 无需操作（本行保留为历史记录） |
| 库选项刮削字段结构确认 | `TypeOptions=[]` 为空，字段名取自 OpenAPI `TypeOptions`（`MetadataFetchers`/`ImageFetchers`/`MetadataFetcherOrder`/`ImageFetcherOrder`/`ImageOptions`/`Type`），**无实测非空样本** | 需人工在 Emby 后台给电影库勾一次再取消（写操作），或接受「空数组=无勾选=未破坏」判据 |
| 播放中会话样本 | ✅ DirectPlay 样本已采（2026-12-30：`POST /Sessions/Playing`+`Progress` 经 SenPlayer 会话上报，`NowPlayingItem`/`PlayState=DirectPlay` 有实测取值，无 `TranscodingInfo`）；`TranscodingInfo` 真实转码样本未采 | DirectPlay 无需再操作；真实转码样本需临时开转码开关（与 INV-2 口径相背），按用户决定不触发，降级待补录 |
| 内网入口地址 | 已定（`server.lan_base_url`；xibei16g 网卡 `172.16.0.13`、gateway `0.0.0.0:8080` ⇒ `http://172.16.0.13:8080/emby`）；验收以 xibei16g 公网入口为准 | 不要求盒子/内网实测（用户 2026-12-30 口径） |
| 神医助手配置键（M-8 末项） | 插件未安装（`/Plugins` + `plugins/` 目录 + 日志三重确认）⇒ 无键可读 | **2026-12-31 已决策不引入**（见 BR-5 关键决策记录）；残余价值「起播探测预提取」归 BR-5.8（**2026-12-31 已按方案 A 落地：入库后中枢主动预热 Emby 探测，实测首次探测 3.4s → 预热后二次 PlaybackInfo 8ms**） |
| 剧集库 | `GET /Library/VirtualFolders` 只有「电影」一个库，**无剧集库** | 待 BR-3/BR-4 剧集目录落地后再建库（属配置动作，本次不改） |
| 库刷新接口 | `POST /Library/Refresh` 已知但未调用（写操作） | 需一次允许写入的实测窗口（可观测 `HasPendingRestart`/扫描状态）来确认响应码与耗时 |
| `GET /Auth/Keys` | 未调用（返回明文 Key，避免污染日志） | 无需操作 |

## 6. 给 BR-8 实现的字段对照（可直接落到 `internal/guard` 的 Inspector）

| Inspector 方法 | 接口 | 字段路径（逐条一条 Signal） | 判定 |
|---|---|---|---|
| `ScrapeSignals` (INV-1) | `GET /Library/VirtualFolders` | 每库每类型：`LibraryOptions.TypeOptions[].MetadataFetchers`、`LibraryOptions.TypeOptions[].ImageFetchers`；每库一条 `LibraryOptions.MetadataSavers` | 非空 ⇒ violated |
| `ScrapeSignals` (INV-1) 辅助 | 同上 | `LibraryOptions.SaveLocalMetadata`、`LibraryOptions.DownloadImagesInAdvance`、`LibraryOptions.DisabledLocalMetadataReaders` | 记录值；`SaveLocalMetadata=true` 单独提示（写回） |
| `ScrapeSignals` (INV-1) 用户侧 | `GET /Users` | 无对应字段 ⇒ 按「无信号源」记录（不要伪造 ok）；可选记录 `Policy.EnableSubtitleDownloading`（不判破坏） | — |
| `TranscodeSignals` (INV-2) 主 | `GET /Users` → `Policy` | `EnableVideoPlaybackTranscoding`、`EnableAudioPlaybackTranscoding`、`EnablePlaybackRemuxing`、`EnableTranscodingQuality`、`EnableMediaConversion`、`EnableSyncTranscoding` | 任一 `true` ⇒ violated |
| `TranscodeSignals` (INV-2) 辅助 | `GET /System/Configuration/encoding` | `EnableHardwareEncoding`、`HardwareAccelerationMode`、`EnableThrottling`、`EnableHevcEncoding`、`TranscodingMaxWidth`、`H264Crf` | 记录值，不判破坏 |
| `TranscodeSignals` (INV-2) 运行期 | `GET /Sessions` | 会话存在 `TranscodingInfo` ⇒ 记录「正在转码」 | 建议独立 Signal，violated |
| `ServerID` (INV-4) | `GET /System/Info/Public`（匿名，入口 + `:8096` 各一次） | `Id` | 两值不一致或不可达 ⇒ violated / 无信号源 |
| 健壮性 | 全部接口 | 401/403/超时 → Signal `Err` ⇒ 「无信号源」，不得当 ok | 与 BR-8/BR-7.12 一致 |
