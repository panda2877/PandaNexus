# 待办总表（PandaNexus）

> 十二项业务能力（BR-1–BR-12）的技术方案已全部定稿（`docs/tech/`），跨能力选型已确认（`docs/tech/cross-cutting.md`）。
> 本表汇总所有**还没有结论、需要后续实测或拍板**的项。按「谁能做」分成四类。

最后更新：2026-12-30（BR-4 收尾：可选落地项 + 缺失分类 + Emby 库刷新闭环已落地并部署 xibei16g 验证——commit `6535349` 构建上线，服务器开 `metadata.assets`，全量重刮 182 条（25 分钟、命中率 0.9945、缺失 1→0），附加图片真机落地且 Emby 侧读到 `ImageTags.Logo`；同时回填需求/技术文档口径（BR-4.7 / BR-4.8 / BR-7.13 需求条目、Emby 凭据自取自持、AstrBot 通道暂搁置）。此前：BR-6 客户端接入 S1–S5 已落地并部署 xibei16g 验证：commit `14dd8b1`，verify PASS=146 FAIL=0，`/healthz` ok、`/api/v1/health` db=ok、`/emby/System/Info/Public` 公网 200 且 ServerId 一致、`/emby/Users/Public` 公网 `[]`、`/onboard` 匿名 303→`/login`；服务器 config 已补 `lan_base_url=http://172.16.0.13:8080` / `wan_base_url=http://103.39.66.167:60725`）。

## 一、需要用户侧动作（阻塞在你这）

| # | 待办 | 相关 | 说明 |
|---|---|---|---|
| U-1 ✅ | ~~注册 TMDB API Key~~ **已解决（2026-12-29）**：用户提供 v4 Read Access Token 已写入服务器 `tmdb.api_key`（api.themoviedb.org 验证 200），BR-3/BR-4 真机匹配与刮削已跑通 | BR-4 |
| U-2 | 回内网采集现网配置 | BR-1/2/3/8 | 115 Cookie、夸克 Cookie、二级分类规则导出、OpenClash 订阅地址与规则集（原「PanSou 启用频道与插件清单」已不需要，M-1 取消） |
| U-3 | 提供代理订阅地址与规则集来源 | BR-8/12 | 缺技术信息 4，迁移时用 |
| U-4 | 定迁移窗口具体时间 | BR-12 | 低峰时段，可接受 1–2 小时停机 |
| U-5 | 定非生产演练环境 | BR-12 | 用哪台机器 / 是否复用旧环境快照 |
| U-6 ✅ | ~~分类规则口径细谈~~ **已解决（2026-12-30）**：定稿 `docs/tech/br-03-classify-rules.md`（10 条规则含 kind 条件：综艺/动画电影/国漫/日番/欧美漫/国产剧/日韩剧/欧美剧/华语电影/外语电影），代码改造 commit `8db2d40`（rules.go Condition.Kind/Meta.Kind + 新 DefaultRules；strm 剧集→电视剧 + `{tmdbid=xxx}` 后缀；解析器剥离「第N季」/`(YYYYMMDD)` 作 air_date；权重 contains 0.45 / year_mismatch 仅 movie -0.6 / c.Score 封顶 0.3；Kind 双查短名闸门；集名匹配；`organize.series_bindings` 父栏目绑定）；规则文件 `deploy/rules.json` 已上服务器 `/opt/pandanexus/rules.json` | BR-3 |
| U-7 | 定告警渠道 | BR-7 | 飞书机器人 / 微信服务号，先选一个 | **已定：先用同服务器的 AstrBot 通道**（4.30 Open API，消息直投微信/QQ，不经 LLM、不耗 token）；代码/配置/文档已就绪。**2026-12-30 用户决定：先搁置、回头再说**——通道保持 `enabled: false`、不发任何消息，代码与配置保留待续 |
| U-8 ✅ | ~~定可选刮削落地项~~ **已解决（2026-12-30）**：用户拍板**开启** logo / 演员头像 / 剧照；已实现（`internal/metadata/assets.go`，按 Emby 命名落 `clearlogo.<ext>` / `fanart_2.jpg` 起 / `person/<名>.<ext>`，取图失败不影响 nfo 落地）、服务器已开 `metadata.assets`、全量重刮 182 条实测落地（xibei16g） | BR-4 |
| U-9 | 代理订阅续费 / 换订阅 | BR-4/7/8 | 当前订阅（哆啦ā梦）**2027-02-02 到期、剩 36.58GB**（2026-12-30 读数）。**用户决定：自己换，不在本服务器上处理——迁回盒子（硬盘）时一并换**。中枢已具备「订阅更新 + 节点健康 + 自动换节点」能力，换订阅只改 mihomo 的 provider URL；迁移时把订阅地址写进 `deploy/mihomo/config.example.yaml` 的 provider 即可 |

## 二、需要连内网实测才能拍板

| # | 待办 | 相关 |
|---|---|---|
| M-1 | ~~PanSou 启用来源基线~~ **已取消（2026-12-28）**：PanSou 停更、已搜不到资源；改为活跃开源仓库公开源清单 + 可达性实测（见 `docs/tech/br-01-resource-discovery.md`「来源实测」） | BR-1 |
| M-2 ✅ | 已实测（2026-12-27）：列目录 `GET webapi.115.com/files?aid=1&cid=…&show_dir=1&limit=1150`（条目含 `fid`/`cid`/`n`/`s`/`pc`）；取直链 `POST proapi.115.com/app/chrome/downurl?t=` + m115 加密 `{"pickcode":…}`，响应解密得 `url/client/oss_id/file_name/file_size`；另测 web（`webapi.115.com/files/download?pickcode=…`，≤200MB，f=3）与 android（`proapi.115.com/android/2.0/ufile/download`）。代码：`internal/netdisk/p115_files.go`，CLI：`pandanexus probe p115`。**未测**：转存（share receive）、分片上传 |
| M-2 ✅ | 已落地（2026-12-28）：`internal/transfer/p115_adapter.go` 真实实现了 `List`（逐级解析 cid）、`VerifyUpload`、`ShareFiles`（`share/snap`）、`SaveShare`（`share/receive`）、`Delete`（`rb/delete`）、`UploadFile`（极简上传 ≤5GiB）、`UploadFileMultipart`（4.0 分片/秒传，>5GiB，`internal/netdisk/p115_upload4.go`）；115 实现见 `internal/netdisk/p115_share.go` / `p115_upload.go` / `p115_upload4.go`。**已真机跑通**：跨盘全链路（夸克 28 文件 → 115，6m13s）、`probe p115 --write-upload`（4MB）、4.0 分片上传 10MiB / 700MiB / 6GiB（768 片 1h1m，2026-12-29）；**待测**：115 真分享链 `--write-share`、V-6 风控响应真机识别（限速数值已实测见 M-4）；**分享侧已真机实测（2026-12-30）**：`share/send` 创建、`share/snap` 根层/子目录、`share/updateshare` 取消全链路通过，约 20 次串行请求未触发限流/风控；修复 `ShareSnap` 数字 `cid:0` 解析 bug（根层文件丢失）；**真分享链转存实测完成（2026-12-30）**：用 BR-1 资源发现找到真实分享（斗罗大陆 196GB），`--write-share` 全流程通过（建探针目录→snap→receive→核对→删除）；踩坑：链接必须 `?password=` 格式，`#提取码` 会 990002；删除转存项撞 990007（接收任务未完）→ `DeleteFiles` 重试扩到 990007/990009、递增延迟 2s/10s/30s/60s（提交 `f8203ca`）；**目录型跨盘空目录子任务已实现（2026-12-31，提交 `0b67b44`）**：`ShareFile.IsDir` + `P115.Mkdir`，夸克 `walkShare` 空目录发目录项，服务层只 EnsureDir；详见 `docs/tech/br-02-transfer-copy.md` |
| M-3 ✅ | 夸克 Cookie 接口清单（转存、下载直链有效期）已实测回填（2026-12-28，`internal/transfer/quark_adapter.go`） | BR-2 |
| M-4 ✅ | 已实测（2026-12-29，`probe p115 --rate`）：只读 1 / 2 / 4 req/s 均全部成功（延迟 ~46–264ms）；写（建目录/删目录交替）3s / 1s 间隔均全部成功；**未触发限流/风控响应**。**V-6 高频试探（2026-12-31，`--rate-burst`，用户同意）**：只读 8/16 req/s、零间隔连发 ×20、写 300ms/100ms 间隔全部成功（fail=0）——115 对 ≥16 req/s 只读、100ms 写间隔无限流信号；当前默认值（只读 1000ms、写 3000ms）有 ≥16×/10× 余量；不再继续加压（账号验证风险）；`ClassifyError` 对 429/403/405/418/590075/770004 的分类仅单测覆盖。基础默认值：`MinReadGapMS=1000`、`MinWriteGapMS=3000`、`ReadConcurrency=1`、`BackoffSec=60/120/240/480`；4.0 分片 `8MiB`（实测 2/88/768 片均通过）；`part_size_mb=4`（仅用于下载分片/进度） | BR-2 / T-2.5 |
| M-5 ⏸ | 现有二级分类规则配置导出 | BR-3 | **已降级为可选（2026-12-30）**：U-6 定稿 10 条规则已对齐已整理库结构，当前分类够用；旧规则仅作未来细分（按国家/地区拆分类）的参考基线，并入 `U-2` 回内网采集时顺手导出即可，不单独跑、不阻塞任何验收 |
| M-6 ✅ | 已实测（2026-12-27，BR-5 §2.3 有表）：`t`=过期时间戳，TTL 分档 15min(小文件)/1.25h(74MB)/76.7h(5.6GB)；**直链绑定取链 UA**（`f=1` 必须同 UA，换 UA 或空 UA → 403；`f=3` 还需 cookie）；不绑 IP；不需要 cookie(f=1)；支持 Range(206)；过期/UA 不符均 403。→ **V-1 前提不成立**，纯静态 `.strm` 直链方案被否决 | BR-5 |
| M-7 ✅ | 现状 STRM 生成与神医助手依赖 | BR-5；**2026-12-30 用户定关闭**：服务器 Emby 未安装神医助手（`/Plugins`+插件目录+日志三重确认）→ 不适用；内网核查子项不再追踪（当前阶段只公网部署，不迁盒子） |
| M-8 ✅ | Emby API 实测：API Key 生成、会话播放状态字段、库选项刮削开关字段、UserPolicy/系统转码字段、库刷新接口、ServerId、神医助手配置键 | BR-5 / BR-8；**已实测（2026-12-30）**：见 `docs/tech/br-08-emby-api-probe.md`——Key 已有可用/4 种传法 200、ServerId `27eb353a39c645a7931e577727156acd`、LibraryOptions/UserPolicy/会话字段真实样例、`POST /Library/Refresh` 已知未调用、神医助手未安装 |
| M-9 ✅ | 系统转码设置的读取入口（是否可从 API 读到） | BR-8；**结论（2026-12-30）**：`/System/Configuration` 无转码段，入口为 `GET /System/Configuration/encoding`；无系统级禁转码总开关 → INV-2 判定用 UserPolicy 六个布尔字段（实测 panda 全为 true，待授权修正） |
| M-10 | 盒子磁盘容量与可用空间（缺技术信息 6） | BR-9 / BR-11 |
| M-11 | 配额查询接口实际能力与字段 | BR-9 |
| M-12 | 中枢入口端口号（避开 80/443） | BR-10 |
| M-13 | 中枢账号创建方式与初始凭据交付 | BR-10 |
| M-15 ✅ | ~~已刮削 38 条同名误配回滚/重匹配~~ **已解决（2026-12-30）**：按 U-6 口径回滚（`pandanexus probe rollback`：脏目录「电影/华语、电影/未分类、剧集/华语、未识别」181 条移回待整理）→ 重跑 → 全部 181 条落到 `电视剧/综艺/坑王驾到 (2016) {tmdbid=74747}/Season 0N` done + 已刮削；期间修复集号/集名 bug：`S02E0101` 4 位集号（parse.go episodeRe `\d{1,4}`）、副标题前缀集名匹配（episode.go `episodeNameCandidates` 加分隔符前前缀候选，commit `a3ae1e9`）、分类规则对照夹具跟随 U-6（`9c69481`） | BR-3 |
| M-14 ✅ | Emby 协议路径的具体前缀与客户端配置指引 | BR-6 / BR-10；**结论（2026-12-30）**：入口仅反代一层 `/emby`，客户端地址必须带 `/emby`、公网 `Users/Public` 为 `[]` 需手输账号密码；**BR-6 已落地（2026-12-31）**：入口形态 `http://103.39.66.167:60725`（frp 60725 → gateway 0.0.0.0:8080 → 中枢 127.0.0.1:8081 → Emby 127.0.0.1:8096），LAN/WAN 由 `server.lan_base_url` / `server.wan_base_url` 配置（内网 `http://172.16.0.13:8080`），`/onboard` 页面 + 二维码 + 配置片段 + 5 分钟自测清单，详见 `docs/tech/br-06-client-onboarding.md`「实现落地」 |

## 三、动手前必须验证的假设（V 系列）

| # | 假设 | 判定 | 不通过怎么办 | 相关 |
|---|---|---|---|---|
| V-1 | 播放地址方案在客户端侧兼容：局域网/家外各一个客户端起播、拖动（Range）、302 Location = `.strm` 原始直链、无 header/Cookie 依赖、不经中枢代理、不转码 | 内外网均起播且 Location 原样 | 重选播放后端方案（BR-5 §11；不得私改中枢代理播放） | BR-5 |
| V-2 ✅ | Emby 凭据链能否打通（Emby API Key 生成与验证，含库读取/会话读取/库刷新） | **已通过（2026-12-30）**：Key 四种传法均 200、ServerId `27eb353a39c645a7931e577727156acd` 与实例一致、`POST /Library/Refresh` 已知并在刮削/入库链路真发；Key 由中枢自取自持（Emby `Tokens_2` 表），不向用户索取 | 无需改凭据注入方式 | BR-5 / BR-8 |
| V-3 | 观看记录与收藏可跨实例迁移 | 进度可续、收藏可见 | 改为分项导出方案 | BR-12 |
| V-4 ✅ | 网盘接口限速实测 | 不触发风控（只读 4 req/s + 写 1s 间隔均无异常，2026-12-29 `probe p115 --rate`） | 降并发/加间隔（当前默认值已留余量） | BR-2 |
| V-5 | 巡检对宿主负载影响 | 宿主不掉线 | 拉长周期 | BR-7 |
| V-6 ✅ | 风控边界实测 | 2026-12-31 `probe p115 --rate --rate-burst` 真机高频试探（只读 8/16 req/s、零间隔连发×20、写 300ms/100ms 间隔）全部成功 fail=0，**未触发任何风控响应**（真机风控响应仍未见过，`ClassifyError` 对 429/403/405/418/590075/770004 为单测覆盖）；不再加压 | 已完成，无待办 | BR-2 |

## 四、实现期才能定的数值/默认值

| # | 项 | 现状 | 相关 |
|---|---|---|---|
| I-1 ✅ | 匹配阈值与候选打分权重 **已定并上线（2026-12-30）**：`organize.weights` 默认 `contains 0.45` / `year_mismatch -0.6`（仅 movie 生效）/ `c.Score` 封顶 0.3；Kind 双查加短名闸门 | BR-3 已落地（`8db2d40`） |
| I-2 ✅ | 刮削并发与间隔 | **已定并实测（2026-12-30）**：单并发 + 最小间隔 800ms±50% 抖动（比方案 §4 的「2 并发」更保守，符合 BR-R1 风控优先）；开启附加图片后全量重刮 182 条实测 25 分钟（平均 10.4s/条，剧集分集约 8s/条）；**2 并发未开**（需要时改 `metadata.min_gap_ms` 与并发闸） | BR-4 |
| I-3 | 巡检周期与请求预算 | 框架已定（60s / 5min / 10min），数值实测后定 | BR-7 |
| I-4 | 中枢资源预算 | 常驻 ≤300MB，实测后调 | T-5.1 |
| I-5 | 报告总量上限 | 默认 200MB，实测后调 | BR-11 |
| I-6 | 磁盘阈值 80% / 90% | 待确认是否调整 | BR-9 |
| I-7 | 上游变更提示是否接通知 | 等 AstrBot 通道启用后接（提示同步/API/`/sources` 页展示已落地，2026-12-28） | BR-1 |
| I-8 | agent 转发形态 | 远期，仅接口留位 | BR-7 |

## 五、最近的下一步

- **BR-6 客户端接入：已本地落地（2026-12-31，S1–S5，本地/主干）**。S1–S3 代码 + S5 文档回填：① 配置 `server.lan_base_url` / `server.wan_base_url`（空回退 `server.base_url`，`EntryBaseURL()` / `LanBase()` / `WanBase()`，`deploy/config.example.yaml` 补示例）；② `internal/onboard/onboard.go` 重写 `Info`（推荐/LAN/WAN 地址、二维码 payload=推荐地址、差异说明、认证方式、地址硬要求、3 类设备步骤、矩阵含家外与局域网行、5 分钟自测清单）与 `Snippet()`；③ `/onboard` SSR 页面（推荐/LAN/WAN 地址、二维码 PNG data URI、差异说明、认证方式、硬要求、各设备步骤、矩阵、配置片段、5 分钟自测清单）；④ 单测 `internal/onboard/onboard_test.go`、`internal/server/web_test.go:TestOnboardPageContent`、`internal/config/config_test.go:TestServerAccessURLs`；`go build/vet/test` 全过，BR-6 断言已扩充，见 `docs/tech/verify-offline.md`。文档：`docs/tech/br-06-client-onboarding.md`（新增「实现落地」、未决问题勾掉入口形态）、`docs/tech/br-08-emby-api-probe.md`（§4 标注已由 BR-6 吸收、内网入口形态更新）、`docs/requirements/v2.md`（BR-6.2 口径对齐）、`docs/tech/README.md`。**已部署 xibei16g 验证（2026-12-30，commit `14dd8b1`）**：干净 HEAD 交叉编译 linux/amd64 → `.new` 原子替换 → `pandanexus` + `pandanexus-gateway` 重启（均 active）；`/healthz`=ok、`/api/v1/health` db=ok；公网 `http://103.39.66.167:60725/emby/System/Info/Public` 200（ServerId `27eb353a39c645a7931e577727156acd`、4.10.3.0）、公网 `/emby/Users/Public`=`[]`（需手输账号）、`/onboard` 匿名 303→`/login`；服务器 `config.yaml` 已补 `lan_base_url: "http://172.16.0.13:8080"` / `wan_base_url: "http://103.39.66.167:60725"`（先备份）；离线 `pandanexus verify` PASS=146 FAIL=0。**验收口径**：以 xibei16g 公网入口验证为准，不要求盒子/内网实测（用户 2026-12-30 确认）。

- **BR-2 网盘资源转存与跨盘复制：已完结（2026-12-31）**。BR-2.1–BR-2.9 全部落地并真机验证：115/夸克接入（BR-2.1/2.2）、分享链接转存到 115 待整理目录（BR-2.3，真实 196GB 分享全链路跑通）、夸克→115 跨盘单文件/目录（BR-2.4，含空目录子任务）、幂等（BR-2.5，名+大小查重 skipped）、失败重试与退避不触发风控（BR-2.6）、网盘调用受控（BR-2.7，只读 1000ms/写 3000ms/只读并发 1/指数退避，V-4/V-6 实测余量 ≥16×/10×）、跨盘失败不阻塞其余任务（BR-2.8）、夜间执行窗口（BR-2.9，线上北京时间 02:00-08:00，`night_window_tz=Asia/Shanghai`，服务器系统时区已改 Asia/Shanghai）。无遗留待办；「到窗口结束硬停（每文件检查窗口）」经用户确认不做（m02153 前用户答复「不需要 8 点硬停」）。

- **已完成**：BR-5 的 `.strm` 落地细化（直链生成归属、续期分支、双地址单库、Emby 配置、衔接与幂等、验收口径见 `docs/tech/br-05-library-playback.md`）
- **已完成（2026-12-30，BR-5 W-1~W-6 落地并部署 xibei16g）**：① **W-1/W-2 库视图与条目搜索**（BR-5.6/5.7）：`/library` SSR 页 + `GET /api/v1/library/overview|search|health`，概览给总数/状态分布/分类分布/最近新增，搜索给可播地址（redirect 模式）+ 元数据/链路状态；直链视同凭据，**响应与页面均不出直链原文**（SQL 层就不读 `strm_link.url`）。② **W-3 失效比例可见与告警**（BR-5.4）：分母＝已检测链路数，超阈值落 `alert_state` critical（dedupe `library:invalid_ratio`），回落自动 resolve；阈值 `playback.invalid_alert_ratio`（默认 1%）**已接线到巡检**并接共享告警管理器（BR-7 AstrBot 配好后自动真发）。③ **W-4 入库触发 Emby 库刷新**：新增 `internal/embyclient`（`POST /Library/Refresh` + `X-Emby-Token` 头，密钥不落日志），入库成功后触发，失败只降级不改条目状态——**真机已跑通**（`pandanexus library --action index` → 「emby 刷新已触发」，Emby 侧 item id 7 仍可见）。④ **W-5 302 按请求 Host 派生**：显式配置 `playback.base_url` 后，302 Location 按当次请求 Host 派生（`X-Forwarded-Host` 优先）；**线上实测**：内网 Host → 内网 Location、公网 Host → 公网 Location、公网/内网起播链路无回归（CDN Range 206）。⑤ **W-6 降级自动恢复**：`link_invalid` 降级条目续签成功后自动回到「已入库」（`failure_kind` 清空、`check_result=ok`），`resource_deleted` 失效仍为终态。⑥ 离线断言 `pandanexus verify` 110 → **124 项全 PASS**（服务器上复跑同样 124 全 PASS）。部署：commit `fa46721`、干净 HEAD 交叉编译 linux/amd64、scp `.new` 原子替换、`pandanexus` + `pandanexus-gateway` 双服务重启；`/healthz` ok、`/api/v1/health` db=ok、三个新 API 实测有真实数据（条目 182、分类 综艺 181/未分类 1、链路 ok=1）、未登录 401、`/library` 200（网关侧同样 200）。**待办**：① `X-Forwarded-Host` 未做可信代理白名单（已限字符集）。② 降级条目不能直接重新入库（须先续签成功自动恢复）。③ ~~V-1 局域网端真实客户端起播与 M-7 剩余子项~~（2026-12-30 用户定关闭：当前阶段只公网部署、不迁盒子）。④ **Emby 剧集库是本次新建的**（重建能力已列 BR-5 §16 #7 待办）。⑤ 老条目「扬名立万」是 direct 模式（`.strm` 内是 CDN 直链），随直链过期需靠巡检续期。⑥ **分集在 BR-3/BR-4 的建模是「每集一个 media_item、kind=series」** → 落地上同一剧集目录被重复写系列级图片（`fanart_2/3/4.png` 之类后缀），属 BR-4 口径待办（应按剧集聚合写一次）

**已完成（2026-12-30，W-13 入库自动化落地并真机跑通）**：① **回填 pickcode**：`pandanexus library --action backfill-pickcode` → `scanned=181 matched=181 updated=181 failed=0`（8.3s，只发 8 次列目录）。② **匹配口径修正**（commit `b70ea2e`）：115 侧文件保留原名、`organize_task.target_path` 记中枢规范名 → 精确匹配必然落空（首跑 181/181 全失败），改为「规范名 + 原始名」双候选。③ **批量入库**：`--action index-batch` → 182 条全部「已入库」、182 个 `.strm` 落盘（全部换链地址）、182 行 `strm_link`。④ **自动入库**：刮削落定（done/missing）→ 自动 `library.Index`（幂等），失败/断供不触发；与刮削落盘的 Emby 刷新共用同一节流钩子。⑤ **线上补建 Emby「电视剧」库**（此前只有电影库，剧集根本没被扫）→ 现 Series 1 + Episode 181 + Movie 1，INV-1~4 全 ok。⑥ 新集目播放复验：`.strm` → `/play/<pc>` → 302 → CDN Range 206。部署 commit `b70ea2e`（含匹配修正），verify **PASS=146 FAIL=0**
- **已完成（本地）**：STRM 工程骨架 + `.strm` 渲染/原子写 + SQLite 三表 + P2 取链/续期主干（`docs/tech/strm-local-validation.md`）
- **已完成（工具）**：V-1 / M-6 探测工具链 `pandanexus probe`（url/strm/emby/serve，含假 CDN 自检）——服务器恢复后照 `docs/tech/strm-verify-runbook.md` 实测
- **已完成（部署）**：中枢 HTTP 服务 `pandanexus serve`（`/healthz`、`/api/v1/health`、`/api/v1/config` 脱敏、SSR 首页）+ 配置加载 `internal/config`；已部署到 `xibei16g`（systemd，`/opt/pandanexus`，仅绑 127.0.0.1:8080），步骤见 `deploy/README.md`
- **已完成（本地）**：P3 整理与刮削桩（命名/分类规则/NFO 模板/未识别/挂起恢复，`pandanexus demo p3` 跑通）
- **已完成（2026-12-29，BR-1 收尾小任务：检索输入口径 + 历史保留期 + verify 补断言）**：① 检索页输入框 placeholder/下方提示「可输入中文片名或外文原名」（`internal/server/search_web.go` `searchInputPlaceholder` 常量，SSR `search.html` + `/api/v1` 不变，检索匹配逻辑不变——用户手输中文片名或外文原名，不做自动翻译/别名表，§9 #6 定稿）；② 检索历史保留期：`search.history_days` 默认 90（0/负不清理），`store.CleanupSearchHistoryBefore(cutoff)` 删除超期 `search_request` 及其结果行，`server.runHistoryRetention` 接线（启动时清一次 + 每日定时轮），§9 #7 定稿；③ `pandanexus verify` 新增 `verifyBR1Enhancements` 12 项断言（跨来源同分享码互标 also_in_sources / 独家不标；采纳闭环：首次设置登录 → 上游同步 API 写提示 → 提示清单含新插件 → 采纳 adopted=1 → 重复采纳 skipped=1 → 采纳后来源进入清单并参与检索；检索页 SSR 提示；历史超期清理与保留期内保留），总项数 93 → 105 全 PASS；`deploy/config.example.yaml` 补 `search.history_days: 90` 注释；文档回填 `docs/requirements/br-01-resource-discovery.md`（§1.1/§7.3/§9 #6/#7）、`docs/tech/br-01-resource-discovery.md`、`docs/tech/verify-offline.md`（88→105）。单测：`internal/store/ext_test.go`（TestSearchHistoryRetentionCleanup）、`internal/config/config_test.go`（TestSearchHistoryDaysDefaultAndDisable）、`internal/server/search_web_test.go`（TestSearchInputPlaceholder）；`go build/vet/test ./...` 全过
- **已完成（全功能离线验证）**：`pandanexus verify` 子命令（BR-1–BR-12 端到端、外部依赖用假适配器）→ xibei16g 上 **105 项断言全 PASS**（原 88 项 + 2026-12-29 BR-1 增强 +12 及后续其它扩展），见 [tech/verify-offline.md](tech/verify-offline.md)。顺带修了搜索聚合器未调用 `Normalize`、`onboard.Build` WAN 地址两处缺陷。
- **已完成（2026-12-28，BR-2 转存执行层）**：`internal/transfer` 契约与执行层落地——幂等键/链接规范化、查重（名+大小）→ `skipped`、全局单写 worker + 只读并发上限 + 任务级指数退避、429/403 停该账号并标 `rate_limited`/`auth_invalid`、跨盘分片下载/上传/校验/断点续传/清理中转目录、HTTP Range 下载器、`serve` 常驻 worker、`transfer.*` 配置、转存页（类型/尝试/耗时/子任务进度）与夸克 Cookie 绑定入口；单测 7 项，`verify` 88 项全 PASS。**待实测**：115 分享转存真链、跨盘全链路、限速数值（M-4/V-4/V-6）——详见 [tech/br-02-transfer-copy.md](tech/br-02-transfer-copy.md)「落地状态」
- **已完成（2026-12-28，BR-1 任务 2 收尾：上游来源变更提示）**：`serve` 常驻每日同步（`internal/server/upstream.go` `UpstreamLoop` + `cmd/pandanexus/serve.go`，启动即跑一次不阻塞、失败不崩、ctx 取消优雅退出）；配置 `upstream.enabled/interval_hours/feeds`（默认 24h，默认订阅 `wu529778790/panhub.shenzjd.com` 与 `Prowlarr/Indexers` 的 `commits.atom`）；API `GET /api/v1/upstream/notices`、`POST /api/v1/upstream/sync`；`/sources` 页新增「上游来源变更提示」区块 + 立即同步表单；单测覆盖幂等落库/API/SSR/调度。详见 `docs/tech/br-01-resource-discovery.md`「上游来源变更提示」
- **已完成（2026-12-29，BR-1 可选增强：跨来源同一资源「其他来源也有」提示）**：`internal/search/other_sources.go` 加跨来源重复判定（网盘类型+分享码 / infohash 小写归一 / 无标识退化为归一标题且保留年份）与 `Item.AlsoInSources`（JSON `also_in_sources,omitempty`，去重按分组顺序稳定，仅提示不合并条目、不改按来源分组结构）；`POST /api/v1/search` 直接输出该字段，SSR `/search` 每条显示「其他来源也有：X、Y」小字；单测 `internal/search/other_sources_test.go`、`internal/server/search_test.go`；`go build/vet/test ./...` 全过。详见 `docs/tech/br-01-resource-discovery.md`「跨来源同一资源「其他来源也有」提示」
- **已完成（2026-12-29，BR-1 资源发现收尾增强：上游提示「采纳 → 一键加来源」）**：`POST /api/v1/upstream/notices/{id}/adopt`（单条，可选 `url` 覆盖站点地址）、`POST /api/v1/upstream/adopt`（批量，JSON `{"ids":[...]}` / 表单 `ids=1,2`）；`/sources` 页提示区块每条加「采纳」按钮（form POST `/sources/upstream/adopt`），采纳后变「已采纳」+ 来源名。持久化在 SQLite `upstream_notice` 表新增 `adopted/adopted_name/adopted_kind/adopted_url/adopted_at` 列（不改 `config.yaml`，老库懒迁移）；`mergedSearchSpecs` 合并已采纳来源进检索来源清单/聚合器，采纳即刻生效、重复采纳幂等；来源推导仅支持 PanHub 插件目录仓库（插件名 → 内置 PanHub 站点适配器 kind，`removed` 提示/非 PanHub 仓库/未提插件名返回 400）。单测：`internal/server/upstream_adopt_test.go`、`internal/store/upstream_adopt_test.go`；`go build/vet/test ./...` 全过。详见 `docs/tech/br-01-resource-discovery.md`「上游提示『采纳 → 一键加来源』」
- **已完成（2026-12-29，BR-3/BR-1 115 目录界面选择部署验证）**：LitePan/OpenList 模式落地并合入主干（`a4272f5` + `d0bfe71`）后部署 xibei16g：`/healthz`=ok、`/api/v1/health` db=ok、`/netdisk` 303 跳登录、`/api/v1/netdisk/p115/dirs` 401 未登录（鉴权正常）；启动日志确认「整理扫描已启用（…cid 兜底 0，实际以 /netdisk 页面选择的 app_setting 为准）」。新增能力：`GET /api/v1/netdisk/p115/dirs`（115 目录浏览，共享 Pacer 节流）、`POST /netdisk/p115/dir`（三槽位：云下载/待整理/已整理目录，落 `app_setting`，config 仅兜底）、`P115Mover.LibraryCID`（移动目标相对媒体库根解析）。**待用户操作**：在 /netdisk 页登录并扫码绑 115 后，用界面选目录（替代手填 cid）；115 真实 cookie 绑定后目录浏览可真机复验：三路收尾合入主干（115 离线目录 `netdisk.p115_organize_cid` / 上游提示 `upstream.*` 定时同步+API+`/sources` 展示 / PanHub ouge/wanou 启用、pansearch 停用）后部署 xibei16g 验证：`/healthz`=ok、`/api/v1/health` db=ok、`/sources` 303 跳登录、`/api/v1/upstream/notices` 401（鉴权正常）；启动日志确认「检索来源已配置 12 个」「上游来源变更提示同步已启用（每 24 小时，2 个订阅源）」。铁律已固化到项目 AGENTS.md：默认在 xibei16g 部署验证，用户声明前不提盒子。
- **已完成（2026-12-29，BR-1 增强部署 xibei16g 验证）**：tg-channel 默认停用条目（merge `af9466d`）与上游提示「一键采纳」（merge `f8dcc88`）合入主干后从干净 HEAD 构建部署：`/healthz`=ok、`/api/v1/health` db=ok、`/sources` 303→登录、`/api/v1/upstream/notices` 401（鉴权正常），启动日志确认上游提示同步已启用（每 24 小时，2 个订阅源）、无报错；`upstream_notice.adopted*` 列由启动迁移自动补齐。
- **已完成（2026-12-29，BR-2 跨盘中转目录按任务隔离）**：`internal/transfer/service.go` 每任务独立中转子目录 `<QuarkTempDir>/task-<taskID>`（`taskTempRel`）：`runCrossPan` 转存到该子目录、`transferFile` 取链拼 `task-<id>/` 前缀、批次成功只 `Delete` 自己的子目录（不再删整个 `/pandanexus-transfer`，避免并发任务互删）；`cmd/pandanexus/probe_quark.go --e2e` 改用 `probe-<ts>` 子目录。新增单测 `TestCrossPanUsesPerTaskTempSubdir`；`go test ./...` 全过、`verify` PASS=93 FAIL=0。提交 `8261a08`，已部署 xibei16g（md5 db612b38 校验一致，`pandanexus.service` active，`/healthz`=ok、`/api/v1/health` db=ok）。
- **已完成（2026-12-31，BR-2 夜间执行窗口）**：`internal/transfer/window.go`（`ParseNightWindow`/`NightWindow.Contains`，本地时区 `HH:MM-HH:MM`，支持跨午夜如 `23:00-06:00`）；`transfer.Config.NightWindow` + `config.Transfer.NightWindow`（`yaml:"night_window"`，`Validate` 校验）+ `FromConfig` 映射 + `deploy/config.example.yaml` 示例；`transfer.night_window_tz`（IANA 时区，空=服务器本地时区；服务器 UTC 时必须指定，`main.go` 内嵌 `time/tzdata`）+ `ParseNightWindowIn`；`Service.InNightWindow()` 在 `RunOnce` 入口与任务循环内双重判定（窗口外不启动新任务、任务留 `pending`、到点自动开始；已启动任务跑完当前文件）；`serve` 启动日志打印窗口，`/transfers` 页显示窗口与暂停状态；单测 `window_test.go` + `config_test.go:TestNightWindowValidation`；`verify` 新增 2 项（窗口外留 pending / 窗口内自动 done），PASS=110 FAIL=0。提交 `83868b9`，已部署 xibei16g。**后续修正**：服务器时区为 UTC，写 `02:00-08:00` 会按 UTC 判定（=北京时间 10:00-16:00）→ 新增 `transfer.night_window_tz`（IANA 时区，空=服务器本地时区；`main.go` 内嵌 `time/tzdata`）+ `ParseNightWindowIn`（提交 `d770dd3`），启动日志标明判定时区（`00f10bb`）。xibei16g 配置已设 `night_window: "02:00-08:00"` + `night_window_tz: "Asia/Shanghai"`，部署 md5 `ebd8df233feb4bfc91db7048abb68bdb`（HEAD `00f10bb`），`pandanexus.service` active、`/healthz`=ok、启动日志「夜间窗口 02:00-08:00（Asia/Shanghai）：窗口外不启动新任务」。注：部署期间另一线程并发覆盖 `/opt/pandanexus/bin/pandanexus`（直接写运行中文件 → ETXTBSY、其构建还出现 SEGV 崩溃循环），已用干净 HEAD 构建的 `.new` 原子替换恢复。**时区统一为北京时间**：xibei16g 系统时区 `timedatectl set-timezone Asia/Shanghai`（`date` → CST），配置 `transfer.night_window: "02:00-08:00"` + `night_window_tz: "Asia/Shanghai"`，重启后日志「夜间窗口 02:00-08:00（Asia/Shanghai）：窗口外不启动新任务」，服务 active、`/healthz`=ok。
- **已完成（2026-12-30，BR-2 115 真分享链转存实测 + 目录型跨盘 + V-6 高频试探）**：① 用 BR-1 资源发现找到真实 115 分享（斗罗大陆 196GB）跑通 `probe p115 --write-share`（建探针目录→snap→receive→核对→删除）；踩坑：链接必须 `?password=` 格式（`#提取码` 会 990002）；删除转存项撞 990007 接收任务未完 → `DeleteFiles` 重试扩到 990007/990009、延迟 2s/10s/30s/60s（提交 `f8203ca`）。② 目录型跨盘空目录子任务：`ShareFile.IsDir` + `P115.Mkdir`，夸克 `walkShare` 空目录发独立目录项，服务层 `FilePath` 带尾斜杠只 `EnsureDir` 不下载/查重（单测 `TestCrossPanEmptyDirSubtask`，提交 `0b67b44`）。③ V-6 高频试探 `probe p115 --rate --rate-burst`（只读 8/16 req/s、零间隔连发×20、写 300/100ms）全部成功 fail=0，未触发任何风控响应 → 默认值余量 ≥16×/10×，不再加压。部署 xibei16g：md5 `dfc0f66e340a17839db5ac1672dcc0c2`、`pandanexus.service` active、`/healthz`=ok、`verify` PASS=105 FAIL=0
- **已完成（2026-12-29，BR-1 收尾三项合入并部署验证）**：合并 `t3/br1-verify-retention-orig-name`（`d447133`：检索框提示「可输入中文片名或外文原名」；`search.history_days` 默认 90 天、启动+每日清理；`verify` 93→105 项全 PASS，新增采纳闭环/跨源互标/SSR 提示/历史清理断言）；全量 `go build/vet/test -count=1 ./...` 通过。部署：`git archive HEAD` 构建 → scp `.new` 原子替换 → `systemctl restart`：服务 active，`/healthz`=ok、`/api/v1/health` db=ok、`/search`/`/netdisk`/`/sources`/`/transfers` 均 303→登录、启动日志确认「检索来源 14 个」「检索历史保留期 90 天」。观察：启动时上游同步两订阅源均超时（github.com commits.atom 经 proxy.url 7890 超时，mihomo 服务待查，属 BR-4 侧）；verify 离线 PASS=105 FAIL=0。
- **已完成（2026-12-30，BR-1 tg-channel 补启用）**：t.me 预览机制经出口代理实测可用（durov 198 条 / telegram 225 条 widgets），失败原因是具体频道未开放预览；实测 QuarkShare（夥克）200 OK 且回盘多、yunpanxunlei 200 OK（迅雷云盘为主）。默认清单改为：`tg-quarkshare` / `tg-yunpanxunlei` 启用，`tg-quanku123` / `tg-aliyundrive` 保留停用示例；适配器对未开放预览的频道（302→落地页）明确报错不静默（BR-R3）。需求/技术文档回填。构建部署 xibei16g：服务 active、health ok、启动日志「检索来源已配置 16 个（search.sources）」。
- **已完成（2026-12-30，BR-1 源随 BR-04 代理出口启用）**：xibei16g mihomo 出口规则加 `dmhy.org`/`acg.rip`/`nyaa.si`/`pansearch.me`/`t.me`（服务器 `/opt/pandanexus/proxy/config.yaml` + `deploy/mihomo/config.example.yaml` 同步）后实测：dmhy 200（RSS 2.7MB）、acgrip 200（27KB）、nyaa 200（~1s）、t.me 302→频道主页（预览页无 `tgme_widget_message` 内容，仍不可用）、pansearch TLS 握手被对端拒（decode error 562）。据此默认清单改：dmhy/acgrip/nyaa **默认启用**（commit 见 git log），pansearch/tg-channel 保留停用；需求/技术文档回填。构建部署 xibei16g：服务 active、`/api/v1/health` db=ok、启动日志「检索来源已配置 14 个」「检索历史保留期 90 天」。
- **口径回退（2026-12-29，commit d8a5c9b，已部署验证）**：用户拍板「百度不接入转存，只搜链接，转存只做 115 和夸克」→ `git revert` 百度落地（`7966ef0`：删 `internal/netdisk/baidu.go`、`internal/transfer/baidu_adapter.go`、`baidu_crosspan` 任务、`netdisk.baidu_cookie`/`transfer.baidu_temp_dir` 配置、`/netdisk` 百度卡片）；百度恢复「仅展示链接」口径（`internal/search/links.go` `isDisplayOnlyPanType` 含 baidu），需求/技术文档已同步回退并在 §9 #9 记录已定口径。验证：`go build/vet/test ./...` 全过；`git archive HEAD` 构建部署 xibei16g：服务 active、`/api/v1/health` db=ok、`/search`/`/netdisk`/`/sources`/`/transfers` 均 303，启动日志正常（14 来源、历史保留期 90 天）。
- **已完成（2026-12-29，BR-1 tg-channel 适配器收尾）**：t.me/s/<频道> 预览页与公共 RSSHub 实例在开发机与 xibei16g 直连实测均不可达（t.me 多频道 12–20s 超时 HTTP 000；`rsshub.app` 超时、`rsshub.rssforever.com` 可达但 503 且上游拉不到 t.me、`rss.shab.fun` DNS 失败、tgstat.com 不通），适配器保留、默认不启用：`DefaultSearchSources()` 新增 `tg-quanku123`（t.me/s/quanku123）与 `tg-aliyundrive`（t.me/s/Aliyundrive_Share）两条 `Enabled: false` 条目（Priority 25，pan 类 tags）；单测覆盖默认清单含 tg-channel 时 `BuildSources` / `search.New` 正确构建；配代理或自建 RSSHub 后可直接启用。实测明细见 `docs/tech/br-01-resource-discovery.md`「来源实测」
- **已完成（2026-12-28）**：BR-1 需求细化定稿（`docs/requirements/br-01-resource-discovery.md`）；落地实现合入（三路并行：检索核心/存储+115 云离线/HTTP API+SSR 页面+接线，merge `5c485ec` / `cc154f7` / `7b8d8c3`），`go build/vet/test ./...` 全过，`pandanexus verify` 88 项 PASS；代码位置与边界见 `docs/tech/br-01-resource-discovery.md` 的「实现落地」
- **已完成（2026-12-28，BR-1 真实接口回填 + 收尾）**：来源实测与适配器收口（AnimeGarden `/resources`、AniBT `/rss/magnets.xml`、PanHub 站点 melost/quark4k/dyyjv/ouge/wanou 启用；ouge/wanou 同一上游 `woog.nxog.eu.org`；pansearch 适配器已实现但 2026-12-28 补测 DNS 失败/超时保留停用；dmhy/acgrip/nyaa 超时保留停用；单源超时默认 20s 可配）；115 云离线真实端点联调并修正（`115.com/web/lixian/` `add_task_url` / `task_lists`，任务 ID=`info_hash`，错误取 `error_msg`/`errcode`）；`.torrent` 直链可直接提交，115 网页版无种子文件上传接口（`OfflineAddTorrent` 明确报错）；云离线目标目录 `wp_path_id` 接入配置 `netdisk.p115_organize_cid`（115 待整理目录 cid，单一事实源；默认 `"0"`，真实环境需填待整理目录 cid）；上游来源变更提示接入 `serve` 定时同步 + API + `/sources` 展示（`upstream.*` 配置，默认每日同步 PanHub 插件目录与 Prowlarr/Indexers）
- **已完成（2026-12-29，BR-4 元数据刮削落地）**：`internal/metadata` 从「本地桩」补成真实实现——真实 TMDB 刮削器（v3 api_key / v4 Bearer，按 tmdb_id 取详情 + 下载海报/背景图字节，连续失败达阈值判 `ErrNetwork`）、统一出网 client（`proxy.url` 显式代理，非法代理不静默直连）、队列 worker（串行 + `internal/ratelimit` 单并发抖动 + 失败退避，出网不可达整队挂起并只告警一次、恢复后自动续跑）、缺失标记与清除、字段级锁定、命中率统计（BR-A4）、`.strm` 同目录落地（剧集分集 nfo 落 `Season NN/`）；BR-3 整理完成新增 `OnOrganized` 钩子 → 自动入队刮削，并回填 `media_item.strm_rel_path`；新增 `/api/v1/metadata/*` 与 `/metadata` SSR 页面（概览/条目/缺失/锁定/重刮/统计）；新增 `metadata` 配置段。`pandanexus verify` 93 项全 PASS（BR-4 相关 13 项）。详见 [tech/br-04-metadata-scraping.md](tech/br-04-metadata-scraping.md)「实现落地」
- **已完成（2026-12-29，BR-4 部署 xibei16g + 真机实测）**：commit `0dcd47c`→`0c6a162`→`2966b2d`→`34a9e11`→`d2daa74`。构建方式 `git archive HEAD` → `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build` → scp `.new` → 原子替换 → `systemctl restart pandanexus`（服务 active）。验证结果：`/healthz`=ok、`/api/v1/health` status=ok db=ok；启动日志「刮削服务已就绪（代理 未配置（直连），间隔 800ms±50%，连续失败阈值 3）」「刮削 worker 已启动」；未登录 `/metadata` 303→`/login`、`/api/v1/metadata/*` 401；已登录 `/metadata` 200（概览/条目/缺失/任务/人工修正表单均渲染）、`/api/v1/metadata/overview` 200。**真机出网实测**：xibei16g 到 `api.themoviedb.org` 被 DNS 污染（解析到 108.160.167.148 等保留段）→ 直连不可达，前两次 `state=failed`、第 3 次 `state=suspended_network`，服务日志「刮削出网不可达，队列已挂起（告警一次；恢复后自动续跑）」，媒体目录**零文件写入** ⇒ BR-4.3/§5 在真机成立。实测暴露并修复两处缺陷：客户端超时未计入出网不可达（队列永不挂起）、TMDB Key 泄漏进错误信息（已脱敏为 `***`），均有回归测试。清理：临时条目/会话/任务行已删，库内与日志均无 Key 残留。**剩余阻塞**：真机成功刮削需出网代理（`proxy.url` 仍为空）+ 确认 TMDB Key（服务器 config.yaml 内已有一把 32 位 key，尚未验权）
- **已完成（2026-12-30，BR-3 U-6 分类规则改造上线 + 数据回滚重跑）**：`8db2d40`（U-6 规则/电视剧/tmdbid 后缀/解析匹配/权重/series_bindings）、`9c69481`（规则对照夹具）、`a3ae1e9`（副标题前缀集名匹配）、`38ad061`（回滚工具与 `deploy/rules.json`）已合入 main 并部署 xibei16g（`rules.json` 写到 `/opt/pandanexus/rules.json`，`config.yaml` 补 `organize.rules_file`/`series_bindings`（S02/S03/S04 → 坑王驾到 TMDB 74747）/weights）；115 脏目录 181 条已回滚并重跑完成：`media_item` 已刮削 181（坑王驾到 综艺）+ 已入库 1（扬名立万），`organize_task` done 181、`unmatched_item` 0。
- **已完成（2026-12-29，BR-3 真机匹配/移动链路修复 + 部署验证）**：三个修复合入主干并部署 xibei16g（commit `9bf591a` + `0b252cb`，gateway 亦重启换新二进制 pid 713259）：① TMDB 检索按 BR-4.3 口径经 `proxy.url` 出网并透传 `tmdb.base_url`（境内直连 api.themoviedb.org 被污染导致整理扫描全 failed）；② BR-2 对齐：115 转存等待接收任务完成（990007）；③ **115 mover 路径剥离本地盘前缀**（`organize.Config.MoverAbsPathPrefix` + `Service.srcMovePath`，修复 move_unmatched 报「p115: 源路径不存在: opt/pandanexus/media/待整理/...」——path.Join 把绝对路径洗成相对导致 115 按 cid/逐段解析失败）。服务器 `tmdb.api_key` 已换用户提供的 v4 Read Access Token（api.themoviedb.org 验证 200）。真机验证：新扫描任务 done 3 / unmatched 81，无新前缀类失败；`坑王驾到 S02E01/E0101-E0104` 等匹配成功移动+刮削（media_item 已刮削 51）；`刘罗锅/水浒之宋江/珍珠衫` 等无 TMDB 条目正确入 unmatched（130，可在界面重匹配）。历史中断的 8 条 matching/moving 卡死任务按实际结果修正为 done/unmatched（done 54 / unmatched 135 / failed 111 均为旧 bug 时代遗留，不再重试）。
- **已完成（2026-12-29，BR-4 出网代理出口落地）**：xibei16g 上部署 mihomo v1.19.36 作为**本地代理出口**（`deploy/mihomo/`：config.example.yaml + mihomo.service + install.sh）。订阅取自本机 Clash Verge 的「哆啦ā梦」远程订阅（104 条：88 ss + 16 trojan，其中 16 条 `192.168.1.1:123` 是信息占位节点）；mihomo 以 `proxy-providers` http 方式按小时自动更新，实测 provider 加载 104 节点 / 84 存活，节点组 `自动选择`(url-test) + `故障转移`(fallback) + `出口`(select)。红线落实：`allow-lan=false` + 只绑 `127.0.0.1:7890/9090`（公网访问 7890 实测拒绝）、不开 TUN/redir/tproxy、不改系统路由、配置与 provider 文件 600、订阅 URL 不进仓库与日志。中枢侧 `proxy.url=http://127.0.0.1:7890` 已接线，**经中枢刮削的请求确认穿过代理到达 TMDB**（mihomo 日志 `api.themoviedb.org:443 match DomainSuffix(themoviedb.org) using 出口[...]`），返回 TMDB 自己的 **401 Invalid API key** ⇒ **网络链路已通，唯一阻塞是服务器上那把 TMDB Key 无效**（用户处另发新 key 后直接复跑即可）。顺带实证：中枢 `proxy.url` 非法时**拒绝启动刮削服务**而非静默直连（红线生效）
- **已完成（2026-12-30，BR-1/BR-4 出网按域名分流）**：中枢新增 `proxy.routes`（走代理的域名后缀清单）+ `internal/httpclient.Routing`（按目标域名决定走代理还是直连）+ `Denied`（代理配置非法时命中路由的请求直接失败，绝不静默直连）。搜盘源与上游 feed 改用分流客户端。线上实测（xibei16g）：**11 个启用来源健康状态全部 ok**（此前 dmhy/acgrip/nyaa/anibt 因直连超时被停用）；真实检索命中 melost 30 条 + dmhy 磁力链；mihomo 日志实证 `acg.rip / share.dmhy.org / nyaa.si / github.com → using 出口[日本01×2]`，而国内源（melost 等）无代理记录 —— **境外按需走出口、墙内永远直连**。另修 `anibt` 端点（旧的 `/rss` 是 404 → 真实端点 `/rss/magnets.xml`）。commit `c6c8d7e`
- **已完成（2026-12-30，Emby API Key 归位）**：中枢 `emby.api_key` 里误填了 TMDB v4 Token（244 字符 JWT，与 `tmdb.api_key` 同一把），导致 Emby 侧一律返回 `Access token is invalid or expired`——**Emby 其实一直有 key**：`authentication.db` 的 `Tokens_2` 里 Id=2（AppName=PandaNexus、IsActive=1、32 位十六进制）就是当初我们自己生成的。已在服务器上直接从该表取回并写回配置（不经对话传递），两个凭据字段现已分离。恢复后 `/Items` 实测：Emby 读到「扬名立万」且**有简介、tmdb=895435** ⇒ BR-4 写的 nfo 已被 Emby 消费，闭环成立。教训：凭据字段串位时症状是「Emby 说 key 无效」，排查应先查 Emby 自己的令牌表，别直接找用户要 key。M-8（Emby API 实测）现在部分解锁：ServerId=27eb353a39c645a7931e577727156acd、库读取/Item 字段已验证；**BR-8 仍缺 Inspector 实现**（无 ScrapeSignals/TranscodeSignals/ServerID 的真实实现，guard.Service 未接线）
- **已复核（2026-12-30，Emby API Key 不用重新生成）**：用户交代「Emby Key 是你自己部署的，自己找原来的或重新生成」。**结论：原来的那把还在、且已经在用，不需要重新生成**——服务器 `config.yaml` 的 `emby.api_key`（32 位十六进制）就是 Emby `authentication.db` → `Tokens_2` 里 `AppName=PandaNexus` / `IsActive=1` 的那一行（Id=2，无用户绑定，属应用级 key）；同表另有一条旧的 PandaNexus 令牌已 `IsActive=0`（失效），SenPlayer 的两条属播放器自用、不动。实测复核：`GET /System/Info` 200、`GET /Users` 200（能列出用户 panda）、服务器上跑 `pandanexus guard check` → **INV-1~INV-4 全 ok**（BR-8 Inspector 用这把 key 读 Emby 库选项与服务器配置也通）。**口径**：Emby Key 由中枢自取自持（直接从 Emby 自己的令牌表取回写进配置，不经对话传递、不进仓库）；换机器/迁盒子时同样从那台 Emby 的 `authentication.db` 取，不需要再找用户要。
- **已完成（2026-12-30，BR-8 不变量守护接线 + 真实破坏修复）**：`internal/guard` 从「只有桩 Inspector」补成真实实现 —— Emby Inspector 按实测字段路径读库选项/服务器配置/用户策略（判定口径与 `br-08-emby-api-probe.md` 对齐：INV-1 决定性开关是 `TypeOptions[].MetadataFetchers/ImageFetchers`；INV-2 为 6 个转码开关），INV-3 经代理探 TMDB（连续 2 次失败才判破坏，避免节点抖动刷告警），INV-4 比对入口与原始实例 ServerId。新增周期校验（5 分钟一轮，BR-A8）、`/api/v1/invariants` 与 `/api/v1/invariants/check`、CLI `guard init/check`。**上线即抓到两处真实破坏**：INV-1 四个刮削开关、INV-2 六个转码开关全开；经用户授权后 `guard init --apply --with-transcode` 写入 10 项开关（含补齐的第 6 个转码开关 `EnableTranscodingQuality`）并落 `emby_sync_audit` 10 行，复核 INV-1~4 全 ok、critical 告警自动 resolved；禁转码后播放链路自检通过（302 换链照常、会话无转码）。期间修掉两个真缺陷：告警恢复条件过严（状态被别处改写后告警永久挂着）、INV-3 单次抖动即开告警。真实 Emby API 形状的离线断言已进 `pandanexus verify`（110 项全 PASS）
- **已完成（2026-12-30，BR-7 通知通道接 AstrBot）**：用户决定「先不接飞书/服务号，先用同服务器的 AstrBot」。勘察确认 AstrBot 4.30.5 已提供 Open API（`POST /api/im/message` 直投平台会话、**不经 LLM 不耗 token**；`GET /api/im/bots` 列平台；`POST /api-keys` 建带 scope=im 的 key），面板 `127.0.0.1:16185`，已连微信个人号与 QQ 官方机器人。中枢侧已实现 `internal/health/astrbot.go` 适配器（复用 BR-7 去重/重试/notify_log/恢复通知）、`notifier.astrbot` 配置段、凭据库存 key（AES-GCM）、健康页「通知通道」卡片（绑定 Key / 发测试消息）、`GET /api/v1/notify/channels` + `POST /api/v1/notify/{astrbot/key,test}`、CLI `pandanexus notify test|bots|set-key`。已部署 xibei16g 并验证：通道默认关闭、缺 Key 时明确提示不空投、绑定接口只落密文不回显（测试写入的假 key 已清理）。**剩余**：用户在 AstrBot 面板建一把 scope=im 的 key → 绑定 → 在微信里给 bot 发一句话取 umo → 填 `notifier.astrbot.umo` + `enabled: true` → 重启；详见 `deploy/README.md`「通知通道」
- **已完成（2026-12-30，BR-7 出网管理落地并真机演练）**：新增 `internal/proxy`（mihomo 控制口客户端 + 目标站探活 + 换节点自愈）、`proxy_node_state`/`proxy_switch_log` 落库、`/api/v1/proxy/{status,probe,recover,switch,refresh}` 与 `/proxy` 页面；BR-4 刮削经 `metadata.Service.SetRecover` 联动（出网不可达先换节点自愈再重试，仍失败才挂起）。**真机演练（xibei16g）**：① 手动切节点【极速晚高峰2】香港04×2 → 探活 HTTP 200（786ms）→ 节点健康与切换记录落库；② 停掉 mihomo → 刮削**第一次传输失败即判出网不可达** → 自愈钩子被调用（换节点也失败）→ 整队挂起 + 告警一次（`suspended=true queue_len=1`）；③ 恢复 mihomo → 探活 200 → **手动刮削当场自愈续跑**（`state=done`，`suspended=false`，命中率 0.9945）。过程中修掉三处真缺陷：① 传输级失败原先也走阈值 ⇒ 第一次出网故障不触发自愈；② `do()` 把 HTTP 5xx 当成功清零失败计数 ⇒ 5xx 永远累计不到阈值；③ 队列挂起后手动刮削要等 5 分钟周期才续跑。mihomo 实测口径：provider 节点不在顶层 `/proxies`、节点级 delay 接口 404 ⇒ 「测延迟」不可行，只能切换后按目标站真实请求判定
- **已完成（2026-12-30，BR-4 可选落地项 + 缺失分类，两个子代理并行）**：① **可选落地项**（用户拍板开启）：`internal/metadata/assets.go` 从 TMDB 取 logo/剧照/演员头像，按 Emby 命名落 `clearlogo.<ext>` / `fanart_2.jpg` 起 / `person/<演员名>.<ext>`（与 nfo 同目录）；**取图失败不影响 nfo 落地**；开关 `metadata.assets` 默认全关、服务器上打开。真机实测（真实 TMDB）：扬名立万 落 clearlogo.png(135K)+fanart_2.jpg(45K)+3 个演员头像，单条 8.6s。② **缺失记录按类型区分**：`metadata_missing` 增 `kind` 列（not_found / fetch_error / write_error / unknown，旧库补列兼容），接口支持 `?kind=` 过滤、overview 返回 `missing_by_kind` 分布，页面加类型列与过滤下拉；出网不可达仍只挂起不写缺失记录。`pandanexus verify` 全 PASS（BR-4 收尾提交时 128 项；当前主干含 BR-5 W-13 / BR-6 扩充后 146 项）
- **部署记录（2026-12-30，BR-4 收尾 + 全量重刮）**：① **部署**：commit `6535349`（BR-4 收尾：assets 接线 + 4 条 verify 断言 + config.example + 文档），按铁律用 `git archive HEAD` 干净树交叉编译 linux/amd64 → gzip 管道 scp `.new` → 原子替换 → `systemctl restart pandanexus`；`/healthz` ok、`/api/v1/health` db=ok、`/metadata` `/proxy` `/health` 页面均 200。② **服务器打开 `metadata.assets`**（enabled/logo/stills/person_headshots 全开，`max_stills=3` `max_headshots=5`；config.yaml 已备份 `config.yaml.bak-20261230-160554`）。③ **全量重刮**：入队 182 条（181 集 `坑王驾到` + 1 部 `扬名立万`），25 分钟跑完（16:07–16:32），`total_scrapes` 246→427，命中率 **0.9945**，平均 10.4s/条，`missing_count` 1→0（旧的 `fetch_error` 记录被成功重刮自动清除），四类缺失分布全 0。④ **附加图片真机落地**：`坑王驾到 (2016) {tmdbid=74747}` → `clearlogo.png`(123K) + `fanart_2/3/4.jpg` + `person/郭德纲.jpg`；`扬名立万 (2021)` → `clearlogo.png`(135K) + `fanart_2.jpg`(45K) + `person/` 5 张演员头像。⑤ **未参与重刮的 5 个遗留目录**（`剧集/华语/坑王驾到 (2016)`、`电影/华语/人间正道 (2014)`、`电影/华语/封神第一部：朝歌风云 (2023)`、`电影/未分类/全家福 (1984)`、`电影/未分类/因果报应 (2024)`）：磁盘上有 nfo/海报，但**不在 media_item 台账里**（台账只有 182 条 = 181 集 + 1 部），故不进刮削队列；要补附加图片得先补录条目（W-13 存量批量补录入口）。⑥ 期间另一条并行流程（BR-5 W-13 / BR-6）在同一仓库与同一台服务器并发推进，16:35 用 `14dd8b1` 的构建覆盖了本次二进制——该提交包含 `6535349`，已用字符串校验确认运行中的二进制仍带 BR-4 的 assets 接线与缺失分类校验。
- **进盒子后**：V-1 / V-2 / M-6 / M-7 / M-8 连内网实测并回填 BR-5（尤其 M-6 定续期分支、M-7 核神医助手职责）
- 其后：U-1（TMDB Key）、U-2（内网采集）、U-6（分类规则口径）

## 六、开放事项速览（2026-12-30 盘点）

表里仍开放（未标 ✅ / ⏸）的项，按「谁能推动」归一遍；已关闭的项保留在原表里可追溯。

| 谁来做 | 仍开放的项 | 当前状态 |
|---|---|---|
| **用户侧** | U-2 回内网采集现网配置（115/夸克 Cookie、分类规则导出、OpenClash 订阅与规则集） | 等迁盒子前一次性采集 |
| 用户侧 | U-3 提供代理订阅地址与规则集来源 | 迁移时用；当前订阅 2027-02-02 到期，**用户自己续费/更换**，中枢不代管 |
| 用户侧 | U-4 迁移窗口具体时间 / U-5 非生产演练环境 | 低峰时段、可停 1–2 小时；待定 |
| 用户侧 | U-7 告警渠道（AstrBot 通道已实现） | **用户决定先搁置**，回头再说；期间告警只落库与页面可见，不外发 |
| **连内网实测** | M-7 现状 `.strm` 生成方、MP 插件清单 | 神医助手已确认未安装（该子项不适用） |
| 连内网实测 | M-10 盒子磁盘容量 / M-11 配额接口能力 / M-12 入口端口号 / M-13 账号创建与凭据交付 | 迁盒子前需补 |
| 连内网实测 | V-1 客户端起播与拖动（内外网各一台真客户端） | 公网链路已验证，**内网真客户端**待测 |
| 迁移时 | V-3 观看记录与收藏能否跨实例迁移 | 不通则改分项导出方案 |
| **实测后定数值** | V-5 巡检对宿主负载的影响 / I-3 巡检周期与请求预算 | 框架已定（60s/5min/10min），数值待实测 |
| 实测后定数值 | I-4 中枢资源预算（≤300MB）/ I-5 报告总量上限（200MB）/ I-6 磁盘阈值 80%/90% | 待实测后调 |
| **代码层 backlog** | ~~剧集级图片按剧聚合写一次~~ **已完成（2026-12-30）**：写盘层加内容指纹缓存（路径 → sha256 + size/mtime），同一部剧的剧集级文件（nfo/海报/背景/logo/剧照/演员头像）只读盘一次，后续分集零读盘命中；内容变了照样更新、外部手改仍被纠正。overview 暴露 `write_hits`/`write_misses`，verify 新增 3 条断言 |
| 迁盒子时 | BR-4 台账外的遗留目录：`剧集/华语/坑王驾到 (2016)`（与 `{tmdbid=74747}` 新目录同一剧，重复布局）、`电影/华语/人间正道 (2014)`(tmdb 1289049)、`电影/华语/封神第一部：朝歌风云 (2023)`(856289)、`电影/未分类/全家福 (1984)`(449349)、`电影/未分类/因果报应 (2024)`(1118224) | 有 nfo 与 tmdbid，但**无 `media_item` 行、无 `.strm`**，因此不进刮削队列、Emby 侧也不存在这些条目；单独补刮削意义有限，要真正可见须走「重新整理 + 入库」（BR-3/BR-5），随迁盒子一并做 |
| 代码层 backlog | `X-Forwarded-Host` 未做可信代理白名单（已限字符集） | BR-5 待办 |
| 代码层 backlog | 降级条目不能直接重新入库（须先续签成功自动恢复） | BR-5 待办 |
| **远期** | I-7 上游变更提示接通知（等通道启用）/ I-8 agent 转发形态 | 只留接口位 |

> 另有两项与迁移相关、但不阻塞当前工作：Emby「电视剧」库是本次新建的，迁盒子时需重建（要走 request body 形态）；老条目「扬名立万」是 direct 模式（`.strm` 内是 CDN 直链），随直链过期需靠巡检续期。

## 七、BR-5 网盘直链 / .strm 直连实测（当前主线）

> 用户 2026-12-27 拍板：先不管盒子，在服务器（xibei16g）上把 `.strm` 直链写入 + 客户端直连网盘播放这条链路实测通。
> 链路：115 文件（fileID）→ 中枢取直链 → 写 `.strm` 到 media root → 播放端读 `.strm` → 302/直连 115 CDN → 客户端拉流（不经过中枢）。
> 现状（2026-12-30 更正，原文已过期）：115 真实取链已实现（`internal/linkprovider/p115.go`）、服务器已装 Emby 4.10.3、`/play/<pc>` 302 换链 + UA 学习回写已真机跑通（见 br-05 §13），
> 剩余缺口（见 br-05 §16；V-1 局域网端与 M-7 已于 2026-12-30 用户定关闭）见
> **实施计划** [tech/br-05-workplan.md](tech/br-05-workplan.md)（工作项 W-1~W-12、分阶段 P0–P5）。

### 步骤 0 — 输入（需要用户提供）

| # | 需要什么 | 状态 |
|---|---|---|
| B-0.1 | 115 Cookie（已改为前端扫码绑定，凭据 AES-GCM 加密存 `credential` 表） | ✅ 已完成（账号 594267360，alipaymini，验活有效） |
| B-0.2 | 一个真实测试文件：115 分享链接，或文件在 115 的路径 | ✅ 用用户 115 里的现成文件（`影视/整理/电影/华语电影/扬名立万 (2021) {tmdbid=895435}/扬名立万.2021.mkv`，pickcode c61lekjsvw6k7dmci；小文件 `41d2cb39….torrent`） |
| B-0.3 | 播放端验证方式 | ✅ 选 A：xibei16g 上已装 Emby 4.10.3（容器 emby，127.0.0.1:8096，挂 /media），先用 curl 模拟再上真客户端 |

### 步骤 1 — 115 取链实测（M-2 / M-6，核心未知）

- ✅ B-1.1 Cookie 验证登录态有效（`probe p115 --ls` 列根目录成功）
- ✅ B-1.2 拿 fileID（列目录：根 → 影视 → 整理 → 电影 → 华语电影 → 扬名立万 (2021)；拿到 fid/pickcode）
- ✅ B-1.3 调 115 取链（proapi downurl 返回直链，见 br-05 §2.3）
- ✅ B-1.4 实测：直链 **绑定取链 UA**（f=1；换 UA/空 UA 403）、不绑 IP、不需要 cookie、支持 Range 206、无 302、`t`=过期时间戳（TTL 15min / 1.25h / 76.7h 三档）
- ⛔ **结论：V-1 前提不成立**——客户端 UA 与取链 UA 不一致就 403，静态 `.strm` 写直链方案被否决。
- ✅ 2026-12-27 用户拍板（m02531）：**1+2 组合**（302 换链入口 + UA 学习回写直链），已写入 br-05 §1 / §2.3 并实现。

### 步骤 2 — 真实 LinkProvider + 写 .strm

- ✅ B-2.1 `internal/linkprovider` p115 实现（`NewP115Provider` 按 UA 取链，`UAProvider` 接口）
- ✅ B-2.2 `library.Index` 写 `.strm`（redirect 模式 = `<base_url>/play/<pickcode>`），`strm_link` 记 mode/pickcode/url_hash
- ✅ B-2.3 已核对内容/命名；重复索引 unchanged
- 验收：服务器上 `/opt/pandanexus/media/电影/华语电影/扬名立万 (2021)/扬名立万 (2021) - 1080p.strm` 已生成

### 步骤 3 — 消费端 302 → 直连 115

- ✅ B-3.1 已用 curl 模拟客户端（`Infuse/7.6`）：`/play/<pickcode>` → 302 → CDN 206（不代理）；同 UA 二次命中 → `.strm` 回写直链；见到第二个 UA → `multi_ua=1` 且 `.strm` 复位为换链地址
- ✅ B-3.2 docker 装 Emby 4.10.3 接 media root，扫出条目；接 `/emby` 反代，配 `emby.base_url`（**实测修正**：Emby 对 http `.strm` 是代理不是 302，且其 HttpClient 不带 UA → 由中枢 `/emby` 入口层拦截 static 拉流发 302 到 `/play/<pickcode>`，带转码参数的交回 Emby）
- ✅ B-3.3 客户端（SenPlayer）实看起播：入口 `http://103.39.66.167:60725/emby` → Emby 账号 `panda` → 「扬名立万 (2021)」播放成功；DB 证据 `player_ua=SenPlayer/6.4.3`、`player_ua_hits` 8→18、`last_check_at=2026-12-28T07:29:56Z`（播放期间仍有请求）
- ✅ B-3.4 已确认：播放载荷不经过中枢（中枢只发 302；停中枢后已回写的直链 `.strm` 仍可 206）
- ✅ B-3.5 回写直链分支真机验证（2026-12-28，重置 `multi_ua=0/player_ua=''/hits=0` 后用户用 SenPlayer 再播一次）：第二次请求 hits=2 → `mode=direct`、`.strm` 改写为 115 CDN 直链、`expires_at=2026-12-31T12:43:37Z`（≈3.2 天）、`multi_ua=0`；之后 `/play/<pickcode>`（UA `SenPlayer/6.4.3`）直返已存直链 302，**不再调 115**（`hits` 保持 2 不增长）
- 验收：客户端起播成功、拖动可 seek、服务器侧无大流量
- ✅ 已覆盖（2026-12-30，W-5）：显式配置 `playback.base_url` 后，302 Location 按当次请求 Host 派生（`X-Forwarded-Host` 优先 → `r.Host` → 配置兜底；未显式配置时行为不变）。线上实测：内网 Host → 内网 Location、公网 Host → 公网 Location、`X-Forwarded-Host` 优先生效；`.strm` 内 redirect 地址仍为入库时写死的公网换链地址（改写属批量动作，另行评估）

### 步骤 4 — 失效与续期

- ✅ B-4.1 直链过期 → 403 → `library --action check` 判 link_invalid → 降级（`.strm` 保留）→ `--action refresh` 重签改写 `.strm` → probe 206
- ✅ B-4.2 115 文件不存在（errno 50015）→ 映射 404 → resource_deleted → 状态「失效」、`.strm` 不删
- ✅ B-4.3 中枢停机（`systemctl stop pandanexus`）时已回写的直链 `.strm` 直接 curl → 206（不经中枢）
- ✅ B-4.4 入口层拆成独立常驻网关（`pandanexus gateway`，0.0.0.0:8080；中枢改 127.0.0.1:8081，`pandanexus-gateway.service` 独立 systemd unit）→ 中枢停机后 `/emby` 反代 200、拉流拦截 302、`/play` 换链 302 全正常（`/healthz` 502），NAT 入口同样生效
- ✅ B-4.5 BR-R4 真客户端验证（2026-12-28）：SenPlayer 播放中 `systemctl stop pandanexus`（07:30:25Z 停，至 07:33:43Z 起回）→ 播放/拖动全程正常；期间网关 `active`、`/healthz`=502、`/emby/System/Info/Public`=200、`/play/<pickcode>` 仍 302 到 115 CDN；客户端未再找中枢（hits 19 为手测 curl 所致）
- ✅ 验收记录已写入 `docs/tech/br-05-library-playback.md` §13
- 遗留（部分覆盖）：**降级(link_invalid) 已可自动恢复**（2026-12-30，W-6：续签成功后自动回到「已入库」，`failure_kind` 清空、`check_result=ok`）；**失效(resource_deleted) 仍为终态**（不可续期，不复活）；已接入周期调度（`patrol.Loop`：到期 Renew + 样本抽检 + 失效比例告警，见 B-5.1）；`Refresh` 仍靠手动/API；降级条目**不能直接重新入库**（`Index` 走 `CanTransition` 单向推进，须先续签成功自动恢复）

### 步骤 5 — 风控与观测

- ✅ B-5.1 取链/探测频率遵守 BR-R1（单并发、抖动退避）：`internal/ratelimit`（单并发 + min_gap±jitter + 指数退避）接入 `linkprovider.P115Provider` 与 `internal/patrol`；探针结果落库进报告页（`probe_record` / `strm_link.check_result` / `report` 摘要含 `details`）；真机 `patrol-20261228T065717` 验证通过，`serve` 内置 `patrol.Loop`（默认 600s/轮、每轮 2 条）
  - 运维注意：CLI 手动跑 `patrol`/`library` 必须用 `sudo -u pandanexus`（否则会把 `/opt/pandanexus/data/{raw,derived}/` 下当天文件写成 root 属主，导致服务侧巡逻轮报 permission denied）

### 步骤 6 — 回填文档

- ✅ B-6.1 M-2 / M-6 / V-1 / Emby 行为 / 网关拆分 实测结论已写回 `docs/tech/br-05-library-playback.md`（§1/§2.3/§4.3/§13）、`docs/tech/architecture.md`，提交 623e830 / f288c54 / ad5626a
