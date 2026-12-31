# BR-4 元数据刮削与人工修正 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 |
| 业务需求 | [BR-4 元数据刮削与人工修正](../requirements/v2.md#br-4-元数据刮削与人工修正) |
| 相关议题 | T-3.4 TMDB 接入、T-1.3 代理网络形态、T-2.5 限速 |
| 总架构 | [architecture.md](architecture.md)（§4 `media_item` 主干实体） |
| 前置验证 | 无（依赖代理出网可用；需注册 TMDB API Key） |
| 实现状态 | 代码已落地（2026-12-29），线上实测待 TMDB Key 与代理 |
| 阻塞于 | — |

## 业务约束（不可违反）

- BR-4.1 刮削主源为 TMDB（已去掉豆瓣与 IMDb）
- BR-4.2 元数据与图片落地到媒体目录供 Emby 直接读取，Emby 侧不触发任何刮削（INV-1）
- BR-4.3 所有刮削请求经代理出网；出网不可达时任务挂起并告警，**不写入空元数据**
- BR-4.4 标记缺失元数据的条目（刮削断供的直接证据）
- BR-4.5 人工修正可锁定，锁定后不被自动覆盖
- BR-4.6（P2）记录每个条目的命中来源与耗时
- BR-R2 幂等：刮削重复执行不产生重复结果
- 验收：BR-A4 元数据刮削命中率 ≥95%

## 技术方案

### 1. 数据源与鉴权

- 数据源仅 TMDB（v3 `api_key` 或 v4 Read Token，二者任一，配置项）。
- Key 由用户注册提供；存中枢配置（可加密），不进日志。
- 所有请求经代理出网（代理地址走统一配置）。

### 2. 语言偏好（决策）

- 元数据语言：`zh-CN` 优先，缺字段回退 `en-US`。
- 图片语言：`include_image_language=zh,en,null`，海报优先中文。

### 3. 落地位置（决策，回答「放 115 还是本地」）

**元数据与图片落本地 Emby 媒体库目录（与 `.strm` 同目录结构），不落 115。**

- 与现状结构一致：现状就是「媒体实体在 115，盒子本地只有 `.strm` 索引」。
- 理由：
  1. Emby 只读本地文件扫描，快，且**不触发 115 风控**（INV-1 的由来）
  2. nfo / 海报是大量小文件，放 115 会把 115 操作量放大且增加风控面
  3. `.strm` 由 BR-5 负责生成与续期，BR-4 只写 nfo 与图片，两者写同一本地目录

落地清单（默认）：

| 类型 | 文件 |
|---|---|
| 电影 | `poster.jpg`、`fanart.jpg`、`movie.nfo` |
| 剧集 | `tvshow.nfo`、`poster.jpg`、`fanart.jpg`、`season01-poster.jpg`、每集 `S01E01.nfo` |
| 可选（BR-4.7，默认关） | logo（`clearlogo.<ext>`）、剧照（`fanart_2.jpg` 起）、演员头像（`person/<演员名>.<ext>`） |

> 落盘后必须由中枢显式触发 Emby 库刷新（BR-4.8）：INV-1 已关闭 Emby 实时监视器，不刷新 Emby 读不到新写的 nfo 与图片。刷新失败不影响已落盘文件。

### 4. 触发与限速

- 触发：BR-3 整理完成事件 + 手动重刮。
- 队列串行 + 低并发（保守 2 并发、请求间隔随机抖动），数值可在实测后调。
- 幂等：按 `(条目, tmdb_id, lang, 内容版本)` 判断是否需重写；写入用「临时文件 + 原子 rename」，不产生半截文件。

### 5. 出网不可达的处理（决策，BR-4.3）

- **探测到出网不可达 → 立即挂起整个刮削队列 + 告警一次**（只告警一次，不重复刷屏）。
- 判定：代理探测失败，或 TMDB 连续请求失败（阈值可配，默认 3 次）。
- 挂起状态：`suspended_network`；**恢复后自动续跑**，不重试到死。
- **绝不写空元数据**：任何失败/超时都不产生 nfo 文件。

### 6. 缺失标记（BR-4.4）

- 刮削失败、未命中、字段缺失 → 写 `metadata_missing` 记录（条目、原因、时间），界面与报告可见。
- 记录带 `kind` 类型：`not_found` / `fetch_error` / `write_error` / `unknown`，区分「源真断供」与「取数或落盘失败」。

### 7. 人工修正与字段级锁定（BR-4.5，决策）

- 可修正字段：标题、原名、年份、简介、海报、季/集信息等。
- 锁定粒度：**字段级**——只有被改过的字段进 `locked_fields`；重刮时跳过锁定字段，其余照常刷新。
- 修正来源记为 `manual`，保留原始 TMDB 值以便对照。

### 8. 记录命中来源与耗时（BR-4.6）

- 每条记录：`source=tmdb`、endpoint、lang、命中/未命中、耗时。
- 命中率统计口径（对应 BR-A4）：已整理条目中成功写入元数据的比例。

### 9. 存储对象

| 对象 | 用途 |
|---|---|
| `metadata_task` | 刮削任务：条目、tmdb_id、状态、耗时、失败原因 |
| `metadata_locked_field` | 字段级锁定：条目 + 字段名 + 人工值 |
| `metadata_missing` | 缺失元数据记录：条目、原因、时间 |
| `scrape_stat` | 命中来源与耗时记录 |

**与主干实体的挂接（见 [architecture.md](architecture.md) §4）**：

- `metadata_task` / `metadata_locked_field` / `metadata_missing` / `scrape_stat` 均挂接 `media_item`，通过 `media_item.id` 关联（全部是本模块对同一条目的操作记录，不另立条目主键）。
- 本模块推进 `media_item.state`：`已整理 → 已刮削`——刮削命中，**或**因未命中/失败落 `metadata_missing`，两者都算「已刮削」（BR-4.4，见 architecture.md §4 的状态机与迁移表）；元数据缺失不阻塞状态推进。

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| TMDB Key | 复用现有 / 新注册 | **新注册一个** | 用户决定 |
| 语言 | — | **zh-CN 优先，缺则 en-US；海报优先中文** | 用户决定 |
| 元数据落地位置 | 115 / 本地库目录 | **本地 Emby 媒体库目录（与 .strm 同目录）** | 避免 Emby 扫 115 触发风控；小文件不上云；与现状一致 |
| 锁定粒度 | 整条锁定 / 字段级 | **字段级** | 用户决定，可解释性强 |
| 出网不可达 | 重试到死 / 挂起 | **立即挂起队列 + 告警一次，恢复自动续跑** | 用户决定；不写空元数据 |

## 实现落地（2026-12-29）

### 代码位置

| 内容 | 位置 |
|---|---|
| 真实 TMDB 刮削器（详情 + 图片字节 + 错误分类） | `internal/metadata/tmdb.go` |
| 抓取接口与语言回退 | `internal/metadata/scraper.go` |
| 落地（原子写 + 幂等 + 季目录分集 nfo） | `internal/metadata/writer.go` |
| 刮削服务（队列 worker、挂起/恢复、缺失标记、字段锁定、统计） | `internal/metadata/service.go` |
| 统一出网 client（代理构造，非法代理直接报错不静默直连） | `internal/httpclient/client.go` |
| DB 查询与统计 | `internal/store/p3_metadata.go` |
| 接线 / REST API / SSR 页面 | `internal/server/metadata.go`、`metadata_api.go`、`metadata_web.go` |
| 整理完成事件钩子（自动刮削触发） | `internal/organize/service.go`（`Config.OnOrganized`） |
| 配置 | `internal/config/config.go`（`metadata` 段）、`deploy/config.example.yaml` |

### 接口

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/v1/metadata/overview` | 概览：已刮削/已整理、命中率（BR-A4）、缺失数、队列长度、平均耗时 |
| GET | `/api/v1/metadata/items` | 条目列表（+ 最近刮削状态 + 锁定字段） |
| GET | `/api/v1/metadata/tasks` | 最近刮削任务 |
| GET | `/api/v1/metadata/missing` | 缺失元数据清单（BR-4.4） |
| GET | `/api/v1/metadata/locks` | 条目锁定字段明细（字段/人工值/原始值） |
| PUT | `/api/v1/metadata/locks` | 写入字段级锁定（BR-4.5），可选 `rescrape` 立即重刮 |
| DELETE | `/api/v1/metadata/locks` | 解除锁定 |
| POST | `/api/v1/metadata/scrape` | 立即刮削一个条目（同步返回落地结果） |
| POST | `/api/v1/metadata/scrape-all` | 全部可刮削条目入队（异步串行） |
| GET | `/metadata` | SSR 页面：概览 / 条目 / 缺失 / 任务 / 人工修正表单 |

### 与原方案的差异（落地时的决定）

1. **剧集分集 nfo 落在 `Season NN/` 目录**（与 `.strm` 同目录），`tvshow.nfo`/海报落在剧集根目录。原方案只列了文件名，未定层级；按 Emby 惯例与 `.strm` 同构落地。
2. **状态推进只允许「已整理 → 已刮削」**：状态机逐级单向推进，刮削不越级把「待识别」直接顶成「已刮削」。
3. **落盘成功后清除该条目的 `metadata_missing`**：缺失标记只反映当前事实，避免陈旧的缺失记录长期挂着。
4. **限速按 BR-R1 更保守执行**：复用 `internal/ratelimit` 的单并发 + 间隔抖动 + 失败退避（方案写的是 2 并发，实测前取单并发）。
5. **代理是显式前提**：`proxy.url` 为空即直连（仅本地开发可用）；代理地址非法则刮削服务不启动，不静默降级直连。
6. **`scrape_stat.endpoint` 记真实端点**（如 `movie/157336`、`tv/1399/season/1/episode/3`），修正了原先把 `"tmdb"` 落进 endpoint 字段的问题。
7. **挂起期间的队列在内存**：进程重启后队列不恢复（待刮条目可由「全部重刮」重新入队），DB 里只留任务与缺失记录。

### 出网自愈（2026-12-30 落地）

刮削遇到出网不可达时，**先自愈再挂起**（BR-4 §5「恢复后自动续跑」的前置）：

```
刮削请求 → TMDB 请求失败
        → 判定失败级别：
            传输级（连接被拒/DNS/超时）→ 立即判出网不可达
            HTTP 5xx/429                → 连续达阈值（默认 3 次）才判
        → 调自愈钩子（internal/proxy 换节点后重探目标站）
        → 自愈成功 → 重试本次刮削（不挂起）
        → 自愈失败 → 整队挂起 + 告警一次
```

- 自愈实现见 [br-07-health-alerting.md](br-07-health-alerting.md) §2（`internal/proxy`）。
- 队列处于挂起态时收到新的刮削请求，会**当场试一次恢复**（不必等 5 分钟的周期轮次）。
- 出网恢复后队列自动续跑，缺失记录在成功落盘后清除。

### 实测状态

- 离线验收：`pandanexus verify` 93 项全 PASS（BR-4 相关 13 项，含真实 TMDB 客户端对假 TMDB 服务抓取落盘、连续失败判 `ErrNetwork` 并挂起、缺失标记、命中率统计）。
- 本机端到端：假 TMDB 服务 + 真实中枢进程跑通「接口 → 服务 → TMDB 客户端 → 图片字节 → 原子落盘 → nfo/海报/背景图」全链路，并验证未命中（404 → `metadata_missing` 且不写文件）、字段级锁定（重刮后 nfo 用人工值）、命中率口径。
- xibei16g 真机（2026-12-29，commit `d2daa74`）：部署后 `/healthz`、`/api/v1/health`、鉴权行为与页面渲染均正常；**出网不可达路径真机成立**（DNS 污染导致 TMDB 不可达 → 第 3 次连续失败判 `ErrNetwork` → 整队挂起 + 只告警一次 → 媒体目录零文件写入）。真机成功刮削仍需出网代理（`proxy.url` 未配）。
- 真机实测暴露并已修复：客户端自身超时未计入出网不可达（队列永不挂起）、TMDB Key 泄漏进错误信息（已脱敏）。
- ~~**待办**：配上出网代理 + 确认 TMDB Key 后，跑一条真实条目刮削，验证 nfo/图片落盘与 Emby 侧读取。~~ → **已闭合（2026-12-30）**：直连接入代理（`proxy.url` + `proxy.routes`，mihomo 日本出口）后全量重爬 182 条实测（命中率 99.45%、缺失 0，nfo/clearlogo/fanart/person 落盘），Emby `POST /Library/Refresh` 后 `ImageTags.Logo` / `Images/Logo` 200 png 闭环通过（见本文件「可选落地项与缺失分类」）。
- **真机成功刮削（2026-12-30 已达成）**：服务器上的 TMDB v4 Read Token（`eyJ` 开头，代码自动按 Bearer 处理）有效，经代理刮削《扬名立万》(tmdb 895435) 成功：`movie.nfo` + `poster.jpg`(74K) + `fanart.jpg`(275K) 与 `.strm` 同目录落地，nfo 含中文标题/年份/完整剧情/类型/tmdbid。overview 达 `organized 52 / scraped 52 / missing 0 / hit_rate 1.0`（BR-A4 ≥95% 达成）；此前 3 个「缺失」经重刮确认是**瞬时网络抖动**，非源不可达。
- **出网分流**：中枢侧新增 `proxy.routes` + `httpclient.Routing`，境外搜盘源与 GitHub feed 按域名走代理出口，墙内源直连；代理配置非法时命中路由的请求直接失败（不静默直连）。
- **Emby 侧已验证消费**：Emby API Key 归位后 `/Items` 读到「扬名立万」条目且带简介与 tmdb=895435 —— 本模块写出的 `movie.nfo` 确实被 Emby 读取，BR-4 到播放链路闭环成立。
- **出网代理（2026-12-29 已落地）**：xibei16g 已部署 mihomo 本地出口（订阅 104 节点 / 84 存活，`自动选择`+`故障转移`+`出口` 三组），中枢 `proxy.url` 已接线，实测请求穿过代理到达 TMDB（返回 401）。**仍阻塞：服务器现有 TMDB Key 无效（`Invalid API key`）**，需换新 Key 后复跑真实刮削。
- **下一步（第 2 步，中枢侧代理管理）**：`internal/proxy` 模块（Clash 9090 API 封装、按**目标站可达性**探活而非节点延迟、挂起时自动换节点重试、`/proxy` 页面、INV-3 实现）+ 凭据库存订阅 URL（`CredStore` 泛化）+ 按域名多代理组（把 BR-1 搜盘源、GitHub feed、BR-3 匹配搜索也接上代理）。

## 未决问题

- [x] TMDB API Key 实际值 → **已解决（2026-12-29）**：用户提供的 v4 Read Access Token 已写入 `tmdb.api_key`（`eyJ` 开头，代码自动按 `Authorization: Bearer` 处理）
- [x] 线上代理地址与凭据 → **已解决（2026-12-30）**：宿主跑 mihomo（只绑 127.0.0.1），中枢 `proxy.url` + `proxy.routes` + 控制口出网管理（详见 [br-07-health-alerting.md](br-07-health-alerting.md) §2）
- [x] 刮削并发与间隔数值 → **已定（2026-12-30 实测）**：单并发 + 最小间隔 800ms±50% 抖动（比方案 §4 的「2 并发」保守，符合 BR-R1 风控优先）；实测单条电影 6–17s、剧集 70–80s
- [x] 可选落地项（logo / 演员头像 / 剧照）是否开启 → **已决定开启**（2026-12-30 用户拍板）。实现形态：`metadata.assets` 开关段（默认全关，服务器上打开），logo 落 `clearlogo.png`、剧照落 `fanart_2.jpg` 起、演员头像落 `person/<名>.jpg`，与 nfo 同目录；图片取不到**不影响** nfo 落地（降级只记日志）
- [x] 缺失记录的类型区分 → **已落地（2026-12-30）**：`metadata_missing` 增 `kind` 列（`not_found` / `fetch_error` / `write_error` / `unknown`），接口支持 `?kind=` 过滤、overview 返回 `missing_by_kind`、页面加类型列与过滤下拉；出网不可达仍只挂起不写缺失记录
- ⏸ 2 并发：方案 §4 的目标值，当前按 BR-R1 取单并发。**2026-12-30 用户决定：暂不开启**（不是待办）——开启附加图片后全量重刮 182 条实测 25 分钟（平均 10.4s/条），不慢，且并发闸要改代码；真嫌慢时再调 `metadata.min_gap_ms` 与并发闸
- [x] 剧集级图片按剧聚合写一次 → **已落地（2026-12-30）**：见下文「剧集级文件按剧聚合写一次」。原本的现状是 BR-3/BR-4 把分集建模为「每集一个 `media_item`、`kind=series`」，同目录 11 个系列级文件被 181 个分集各读盘比对一遍（≈2000 次「内容相同→跳过」）；现已改为写盘指纹缓存，剧集级文件只读盘一次

### 可选落地项与缺失分类（2026-12-30 落地）

**可选落地项（logo / 剧照 / 演员头像）**——`metadata.assets` 开关段（默认全关，服务器上已打开）：

| 类别 | 落地文件名 | 取图来源 |
|---|---|---|
| logo | `clearlogo.<ext>` | `GET /movie\|tv/{id}/images` 的 `logos[]`（优先 PNG） |
| 剧照 | `fanart_2.jpg` 起（`fanart.jpg` 保留为主背景，不覆盖；与详情 `backdrop_path` 相同的那张跳过） | 同上接口的 `backdrops[]` |
| 演员头像 | `person/<演员名>.<ext>`（演员名清洗：非法字符→`_`，最长 80） | `GET /movie\|tv/{id}/credits` → `GET /person/{id}/images` 的 `profiles[]` |

- 全部与 nfo/poster/fanart **同目录**；数量上限 `max_stills`（默认 3）/ `max_headshots`（默认 5）。
- **取图失败不影响 nfo 落地**（只记日志并计入 `WriteResult.AssetErrors`）；写盘失败同样不判刮削失败。
- 下载全部经既有 ratelimit 节流器；附加图片有 5 分钟短期缓存，避免语言回退时重复出网。
- **语言回退也补全附加图片**（2026-12-30 修复）：`mergeCard` 原先只补标量字段，若 zh-CN 分支的图片清单/演职员表请求失败、en-US 分支取到图，这批图会被丢掉（等于白取）。现 `Logo` / `Stills` / `PersonImages` 各自独立参与回退补全，主分支已有的不被覆盖（优先中文）。
- 真机实测（xibei16g，真实 TMDB）：打开 `metadata.assets` 后全量重刮 182 条（25 分钟，命中率 0.9945，缺失 0，平均 10.4s/条）——`扬名立万 (2021)` 落 `clearlogo.png`(135K) + `fanart_2.jpg`(45K) + `person/` 5 张（尹正/邓家佳/喻恩泰/杨皓宇/陈明昊）；`坑王驾到 (2016) {tmdbid=74747}` 落 `clearlogo.png`(123K) + `fanart_2/3/4.jpg` + `person/郭德纲.jpg`。
- **Emby 侧闭环实测**：附加图片落盘后需显式 `POST /Library/Refresh`（INV-1 已关实时监视器）—— 刷新后 Emby 条目 `ImageTags` 出现 `Logo`，`GET /Items/7/Images/Logo` 返回 200 `image/png` 136KB（就是 `clearlogo.png`），`Images/Primary` 200 jpeg 75KB（`poster.jpg`）。
- 已知边界（⏸ **已挂起，迁盒子时一并处理**）：只有**在 media_item 台账里的条目**会进刮削队列；磁盘上存在但未入库的 5 个遗留目录不会被重刮，要可见得走「重新整理 + 入库」（见 `docs/todo.md` §六 C 档挂起清单）。

**缺失记录按类型区分**（BR-4.4：网络故障 ≠ 源断供）：

| kind | 含义 |
|---|---|
| `not_found` | TMDB 未命中（真断供） |
| `fetch_error` | 取数/网络失败 |
| `write_error` | 落盘失败 |
| `unknown` | 兜底（含历史旧行） |

- 出网不可达仍走**挂起**、不写缺失记录（BR-4 §5 语义不变）。
- 接口：`GET /api/v1/metadata/missing?kind=not_found` 过滤（非法值 400）；`GET /api/v1/metadata/overview` 返回 `missing_by_kind` 分布。
- 页面：缺失表格加「类型」列 + 按类型过滤下拉（各类型带数量）。


### 剧集级文件按剧聚合写一次（2026-12-30 落地）

**问题**：BR-3/BR-4 把分集建模为「每集一个 `media_item`、`kind=series`」，于是同一部剧的**每个分集**都会把剧集根目录的 `tvshow.nfo` / `poster.jpg` / `fanart.jpg` / `seasonNN-poster.jpg` / `clearlogo.*` / `fanart_2..N.jpg` / `person/*` 全部走一遍写盘流程（读整份文件 → 逐字节比对 → 内容相同才跳过）。线上实测：181 个分集 × 约 11 个系列级文件 ≈ **2000 次读盘 + 比对**，纯浪费 IO。

**做法**：写盘层加**内容指纹缓存**（`internal/metadata/fingerprint.go`）——按文件路径记内容 sha256 + 写入时的 size/mtime：

| 情况 | 判定 | 结果 |
|---|---|---|
| 指纹一致，且磁盘 size/mtime 未变 | 磁盘内容就是我们刚写的那份 | **零读盘直接跳过**（hit） |
| 指纹不同（TMDB 更新了元数据） | 内容确实变了 | 正常写盘，更新照旧（miss） |
| size/mtime 对不上（有人手改了文件） | 磁盘被外部改动 | 退回读盘比对，**仍会纠正回去**（miss） |

- 既有语义一条不丢：内容相同不重写、内容变了照样更新、外部手改仍被纠正；`Write` 传 `nil` 缓存时行为与改动前完全一致。
- 缓存只在进程内有效：重启后第一次写仍会读盘比对一次，正确性不受影响。
- 落地路径：`metadata.WriteWithCache(root, dirRel, episodeDir, card, locked, fc)`；刮削服务持有唯一缓存实例（`metadata.Service.fingerprints`），所有分集共享。
- 可观测：`GET /api/v1/metadata/overview` 的 `write_hits` / `write_misses`（页面「剧集级文件按剧聚合」卡片同源）。**真机实测（xibei16g，2026-12-30 全量重刮 182 条）**：`write_hits=1611`、`write_misses=202` —— 即**每集只读盘 1 次（自己的分集 nfo），9 个剧集级文件（tvshow.nfo/poster/seasonNN-poster/fanart/clearlogo/fanart_2..4/person 头像）全部零读盘命中**；改前同样的全量重刮要读盘约 1800 次（每集 10 个文件），读盘次数下降约 **89%**。
- 离线断言：`pandanexus verify` 的「剧集级图片按剧聚合写一次（第二集不再重复读盘剧级文件）」「剧集级文件真实落盘」「聚合写盘不牺牲更新能力（内容变化仍重写）」3 条 + `internal/metadata/fingerprint_test.go` 5 条单测。

## 落地补记（2026-12-30）

- **刮削落盘后必须触发 Emby 库刷新**（BR-4.2）：INV-1 关闭了 Emby 实时监视器，Emby 不会自己发现新写的 nfo/图片。刮削成功后由中枢调 `POST /Library/Refresh`（带最小间隔节流，`metadata.emby_refresh_min_gap_sec` 默认 300s）。实测：刮削 → 日志「已触发 Emby 库刷新」→ Emby 侧读到简介 215 字、tmdb 895435、类型 喜剧/悬疑/剧情。

## 风险

- 代理节点批量失效 → 刮削静默停摆（靠挂起状态 + 告警可见）
- 空元数据写入会掩盖断供（原子写 + 失败不落文件）
- TMDB 条目中文资料不全（靠回退 en-US + 人工修正）
