# BR-1 资源发现 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定；实现已合入（2026-12-28；来源清单实测筛选；115 云离线真实端点已联调并回填） |
| 业务需求 | [BR-1 资源发现](../requirements/v2.md#br-1-资源发现) |
| 相关议题 | T-3.7 搜盘来源接入、T-2.5 网盘限速、T-2.6 前端形态 |
| 前置验证 | V-5 搜盘来源可长期依赖 |
| 阻塞于 | 无（原 M-1 PanSou 基线已取消；真实网络可达性已测，Web 搜盘站点适配器待补） |

## 业务约束（不可违反）

- BR-1.2 检索来源可插拔，单一来源失效不影响其余来源
- BR-1.5 来源清单与可靠性可见，失效来源被明确标记而非静默少结果
- BR-1.3 支持手动粘贴分享链接入库，不依赖检索
- BR-1.4 记录检索与入库历史
- BR-R3 故障必须落在可见状态上，不允许静默无结果
- 参考实现：PanSou（现状端口 8081），**新系统自研，不保留 PanSou 运行时**

## 技术方案

### 1. 来源模型

（原 PanSou 基线口径已于 2026-12-28 取消：PanSou 最后推送 2026-10-12，已搜不到资源。）新系统把来源收成统一的**来源适配器**，首发来源按「活跃开源仓库公开清单 + 实测可达」筛选：

| 类型 | 候选来源 | 抓取形态 |
|---|---|---|
| 网盘搜盘站点 | PanHub 公开插件站点（melost / quark4k / dyyjv / ouge / wanou 已接适配器并默认启用；pansearch 已接适配器但因不可达默认停用） | 抓第三方站点检索接口（JSON/HTML） |
| TG 频道（可选） | 用户自配频道；内置预置 `tg-quanku123` / `tg-aliyundrive` 两条预览页条目（2026-12-29 实测 t.me 与公共 RSSHub 直连均不可达，默认停用，配代理后可启用） | 通过 t.me/s/<频道> 预览页抓取（`tg-channel` 适配器） |
| 番剧 BT 站 | 蜜柑（mikanime.tv）、AnimeGarden（api.animes.garden）、AniBT（/rss/magnets.xml，慢）已接适配器并默认启用；dmhy/acgrip/nyaa 超时，默认停用 | RSS / API |

- 适配器目录：`sources/<name>/`，实现统一接口 `fetch(keyword) → Item[]`
- 元数据：`name`、`kind`（tg-channel / site）、`priority`、`tags`、`enabled`
- 新增一个来源 = 加一个适配器（实现 + 注册），聚合器与前端不改

### 2. 适配器契约

- 输出归一化条目：`{title, share_url, pan_type(115/quark/其他), quality, is_quark, source, published_at?}`
- 失败返回 error，不抛给调用方；聚合器负责记录该源状态
- 归一化：`pan_type` 由链接域名判定（`pan.quark.cn` → quark，`115.com` / `115cdn` → 115，其余 others）
- `quality` 从标题解析（`4K` / `2160p` / `1080p` / `720p` / `未知`）

### 3. 聚合器

- 并发查询所有 enabled 来源，**单源独立超时默认 20s**（`search.timeout_sec` 可配；因 AniBT/dyyjv 实测可达 17s+）
- 到 4s 先返回已有结果，慢源后台继续跑、结果进缓存（参考 PanSou 的「尽快响应 + 持续处理」async 模式）
- 关键词归一化 + 短时缓存 10 分钟（同一关键词不重复打来源）
- 每源并发上限 1，失败指数退避（最长 15 分钟），避免触发目标站风控

### 4. 结果呈现（决策 3 = A，决策 4 = 做）

- **只按来源分组展示，不做跨来源排序/加权**：每组显示来源名 + 该源状态
- 每条结果带「**已在库**」标记：链接 + 归一化标题匹配本地已入库记录
- 来源状态条：成功 / 失败 / 超时 / 耗时；失效来源显式显示「该来源已失效」
- 一键「转存」调 BR-2；无法识别的链接直接拒绝并说明，不静默吞

### 5. 失效判定与标记（BR-1.5 / BR-R3）

- 单次失败 → 记 `failure`，来源状态 `degraded`
- 连续失败 N 次（默认 3）→ 状态 `failed`，页面写「已失效」；**保留在来源清单中不自动删除**，可手动停用/启用
- 成功一次 → 恢复 `ok`
- 判定依据按来源可配：超时 / 非 200 / 结构变更（解析出 0 条且非正常空结果）
- **空结果不单独判失效**（可能只是没命中），连续空结果给提示供人工判断

### 6. 手动粘贴链接（BR-1.3）

- `POST /api/v1/search/links`：解析链接 → 判网盘类型 → 直接创建 BR-2 转存任务，跳过检索

### 7. 检索与入库历史（BR-1.4）

- 每次检索记：keyword、时间、命中来源数、每源结果数、每源状态；历史页可回看并重新触发

### 8. 上游来源变更订阅（2026-12-28 改口径）

**核实结论**：PanSou（`fish2018/pansou`）最后推送 2026-10-12，插件为编译进二进制的 Go 代码、无远程订阅机制，且已搜不到资源 → **不再作为上游订阅目标**。

**新的订阅目标**（都是公开、活跃维护的仓库）：

- `wu529778790/panhub.shenzjd.com` 插件目录：公开站点插件的新增/移除/修复线索（6 个公开插件站点可作为网盘搜盘候选源）
- `Prowlarr/Indexers` 的 definitions YAML（每日同步 Jackett）：公开 BT 站点的定义变更，用来发现哪些站还活着/新增站点（含 acgrip、dmhy、mikan、nyaasi、bangumi-moe 等）

**订阅做法**：

- 中枢低频任务（每日 1 次）拉上述仓库的 commit atom / API，只产出「上游来源变更提示」：新增源 / 移除源 / 修复源
- 提示落 BR-11 报告 + 通知渠道（渠道见 BR-7），**不自动改代码**
- 人工确认后可在 `/sources` 页（或 API）点「采纳」：把提示中提到的新来源以适配器形式并入来源清单并启用；采纳结果持久化在 SQLite（`upstream_notice` 表的 `adopted/adopted_name/adopted_kind/adopted_url/adopted_at` 字段），**不改写 `config.yaml`**；重复采纳幂等
- 理由：插件/站点解析逻辑无法直接加载；订阅上游 = 订阅「哪些源活了/死了」的线索，不是订代码

**不保留 PanSou**：迁移完成后 8081 下线，不作为运行时来源适配器。

### 9. 存储对象

| 对象 | 用途 |
|---|---|
| `source` | 来源注册表：id、name、kind、enabled、status、last_ok_at、last_error、fail_count、backoff_until |
| `search_request` / `search_result` | 检索与入库历史 |
| `upstream_notice` | 上游变更提示：repo、sha、kind、plugin、seen_at；采纳字段 `adopted`、`adopted_name`、`adopted_kind`、`adopted_url`、`adopted_at` |

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 首发来源清单 | 用 PanSou 启用列表 / 活跃开源仓库公开清单 + 实测可达 | **取消 M-1；按公开源清单 + 实测可达筛选**（2026-12-28 用户拍板） | PanSou 停更、已搜不到资源；实测为准避免带一堆死源 |
| 是否保留 PanSou | 留作外部来源适配器 / 不保留 | **不保留**；改为订阅 PanHub 插件目录 + Prowlarr/Indexers commit 线索 | PanSou 停更；订阅活跃上游才拿到“哪些源活了/死了”的线索 |
| 结果排序 | 相关度加权 / 不排序 | **只按来源分组，不排序** | 避免把主观排序写进代码，由来源分组承担 |
| 已入库标记 | 不做 / 做 | **做** | 成本低，避免重复入库 |
| 来源失效的可见性 | 静默少结果 / 显式标记 | **显式标记**：连续 3 次失败标「已失效」，不自动删除 | BR-1.5、BR-R3 |

## 未决问题

- [x] 原 M-1 基线来源清单（**2026-12-28 取消**）
- [x] 首发来源可达性实测（2026-12-28，本机直连无代理）：见下「来源实测」
- [x] 网盘搜盘站点适配器（melost / quark4k / dyyjv / pansearch / ouge / wanou）与 AnimeGarden 适配器已补（2026-12-28 合入）
- [x] AniBT 真实端点已核对：`https://anibt.net/rss/magnets.xml?q=<关键词>`（RSS 2.0 + anibt 命名空间），适配器已对齐
- [ ] 上游变更提示要不要接通知（等 BR-7 告警渠道）—— 不阻塞 BR-1 实现
- [x] 检索输入口径与历史保留期（**2026-12-29 已定并落地**）：① 输入口径：用户手输中文片名或外文原名，不做自动翻译/别名表，检索页输入框加提示「可输入中文片名或外文原名」（SSR `searchInputPlaceholder`）；② 历史保留期：`search.history_days` 默认 90（0/负不清理），启动时与每日定时各清一次超期 `search_request`（`store.CleanupSearchHistoryBefore`，`server.runHistoryRetention` 接线）；③ `pandanexus verify` 新增 12 项断言（采纳闭环 API/幂等/采纳后参与检索、跨来源 also_in_sources、输入提示 SSR、超期清理）共 105 项

### 来源实测（2026-12-28，本机直连）

| 来源 | 结果 | 默认配置 |
|---|---|---|
| 蜜柑 mikanime.tv | 200，搜索返回正常 XML（约 10s） | **启用**（`https://mikanime.tv/RSS/Search`） |
| 蜜柑 mikanani.me | 超时 | 改用墙内镜像 |
| AnimeGarden api.animes.garden | 200，JSON 正常（约 1s，需 HTTP/1.1），聚合 dmhy/moe/mikan/ani | **启用**（`https://api.animes.garden/resources`） |
| dmhy / acgrip / nyaa / bangumi.moe | 直连超时 | 保留清单、默认停用 |
| AniBT anibt.net | `/rss/magnets.xml?q=...` 200，9 条有效（4.8–16.8s，偶发慢流） | **启用**（默认 URL 改 `/rss/magnets.xml`，keywordParam=`q`） |
| PanHub: melost / quark4k / dyyjv | 200；melost 30 条/0.4s、quark4k 1 条/0.8s、dyyjv 2 条/6.7s（偶发慢） | **启用**（`panhub`/`melost`/`quark4k`/`dyyjv` 适配器） |
| PanHub: pansearch（pansearch.me，2026-12-28 补测） | `www.pansearch.me` DNS 解析失败（Could not resolve host），`pansearch.me` 直连 10s 超时；无法返回结构化条目 | **保留清单、默认停用**（`panhub` site=pansearch 适配器已实现；站点恢复后可直接启用） |
| PanHub: ouge / wanou（woog.nxog.eu.org，2026-12-28 补测） | 200（约 3.0s）；`/api.php/provide/vod?ac=detail&wd=<kw>` 返回 `code=1,total=4`，`vod_down_from`/`vod_down_url` 成对可解析（夸克/百度等） | **启用**（两者为同一上游，`panhub` site=ouge/wanou 共用解析，聚合去重） |
| tg-channel：t.me/s/<频道> 预览页（2026-12-29 补测） | 开发机与 xibei16g 直连均超时（`t.me/s/Aliyundrive_Share`、`t.me/s/quanku123` 等多个频道 12–20s 无响应，HTTP 000）；tgstat.com 同样不可达 | 适配器保留，**默认停用**（清单含 `tg-quanku123` / `tg-aliyundrive` 两条 `Enabled: false` 条目） |
| tg-channel：公共 RSSHub 实例（2026-12-29 补测） | `rsshub.app` 直连超时；`rsshub.rssforever.com` 可达但返回 503（上游报「Unable to fetch message feed from this channel」，同样是它到 t.me 出网不通）；`rss.shab.fun` DNS 失败 | 同上，默认停用；配代理（`proxy.url`）或自建 RSSHub 后可启用 |
| 上游仓库：PanHub、Prowlarr/Indexers | 200（GitHub 可达） | 作为上游订阅目标 |

## 风险

- 第三方站点改版即失效（上游 2026-10-08 一次移除 4 个失效插件即为例证）；靠来源可插拔 + 健康度标记兜住
- 高频抓取可能被目标站点封禁；靠缓存、每源并发 1、指数退避
- TG 频道多需代理出网（见 T-3.x）


## 实现落地（2026-12-28）

> 业务口径见 [br-01-resource-discovery.md](../requirements/br-01-resource-discovery.md)，本节只记落地位置与已知边界。

### 代码位置

| 部分 | 位置 |
|---|---|
| 链接解析（115/夸克/百度/其他网盘/磁力/种子/提取码） | `internal/search/links.go`、`internal/search/contract.go`（`ParsePastedLink`） |
| 来源适配器（dmhy/mikan/acgrip/nyaa/anibt/animegarden/panhub/melost/quark4k/dyyjv/pansearch/ouge/wanou/rss/tg-channel/site 等） | `internal/search/sources.go`、`sources_rss.go`、`sources_html.go`、`sources_animegarden.go`、`sources_panhub.go`、`contract.go`（`BuildSources`） |
| 健康状态机（失败/降级/失效/恢复/空结果计数/退避/手动检查/启停） | `internal/search/health.go`、`search.go`、`store/ext.go`（`RecordSourceCall`、`ListSourceStates`） |
| 检索聚合与已在库 | `internal/search/search.go`（`SearchQuery`；资源级 `HasLandedURL` + 片名级 `CountLibraryItemsByTitle`） |
| 入库历史存储与查询 | `internal/store/landing.go`（`landing_record` 表） |
| 115 云离线接口 | `internal/netdisk/p115_offline.go`（`OfflineAddURL` / `OfflineAddTorrent` / `OfflineList`） |
| 离线提交与幂等 | `internal/transfer/offline.go`（`SubmitOffline` / `RefreshOffline`） |
| HTTP API | `internal/server/search_api.go`：`POST /api/v1/search`、`GET /api/v1/search/history`、重跑、`POST /api/v1/paste`、`GET /api/v1/sources`、启停/检查、`GET /api/v1/landing-history` |
| SSR 页面 | `internal/server/search_web.go`：`/search`、`/sources`、`/history` |
| 配置与接线 | `internal/config/config.go`（`Search.Sources` 默认清单：mikan/animegarden/anibt/melost/quark4k/dyyjv/ouge/wanou 启用；dmhy/acgrip/nyaa/pansearch 保留停用；`search.timeout_sec` 默认 20s；`upstream.*` 见下）、`internal/server/search_api.go`（`SearchSpecs`/`SyncSources`）、`cmd/pandanexus/serve.go` |
| 上游来源变更提示（定时同步 + 采纳） | `internal/server/upstream.go`（`POST /api/v1/upstream/sync`、`GET /api/v1/upstream/notices`、`POST /api/v1/upstream/notices/{id}/adopt`、`POST /api/v1/upstream/adopt`、`POST /sources/upstream/sync`、`POST /sources/upstream/adopt`、`UpstreamLoop`）、`internal/store/ext.go`（`GetUpstreamNotice`/`MarkUpstreamNoticeAdopted`/`ListAdoptedUpstreamSources`）、`internal/server/search_api.go`（`mergedSearchSpecs` 合并已采纳来源）、`cmd/pandanexus/serve.go`（常驻每日同步）、`internal/server/search_web.go`（`/sources` 页「上游来源变更提示」区块含采纳按钮） |

### 上游来源变更提示（BR-1 §8，2026-12-28 补齐）

- **配置**（`config.yaml` 的 `upstream` 段，见 `internal/config/config.go`）：
  - `upstream.enabled`：是否启用定时同步，默认 `true`
  - `upstream.interval_hours`：同步间隔（小时），默认 `24`（每日 1 次）；`<=0` 回退默认 24
  - `upstream.feeds`：订阅源列表，元素为 `{ repo: owner/repo, url: <commit atom 源> }`；`url` 留空按 `https://github.com/<repo>/commits.atom` 派生，`repo` 为空或重复的项忽略
  - **默认订阅源**（文档 §8 已列明的两个仓库，未编造）：
    - `wu529778790/panhub.shenzjd.com` → `https://github.com/wu529778790/panhub.shenzjd.com/commits.atom`
    - `Prowlarr/Indexers` → `https://github.com/Prowlarr/Indexers/commits.atom`
  - 注意：显式配置 `upstream.feeds` 会整体替换默认清单（不会把默认源合并进来）；要增删订阅源改 `upstream.feeds` 即可。
- **调度**：`serve` 启动后若 `upstream.enabled && len(feeds)>0`，后台 goroutine `srv.UpstreamLoop(ctx)` 启动即跑一次（不阻塞 HTTP 启动），之后每 `interval_hours` 跑一次；单 feed 失败只记错误、不崩不阻塞其它 feed；`ctx` 取消（信号退出）时 goroutine 立即优雅退出。同步逻辑复用 `search.ParseUpstreamFeed` + `search.SyncUpstreamNotices`，幂等落 `upstream_notice`。
- **API**（鉴权/中间件与现有 `/api/v1/*` 一致，未登录返回 401）：
  - `GET /api/v1/upstream/notices?limit=N`：返回 `{"items":[{"id","repo","sha","kind","kind_label","plugin","title","seen_at","adopted","adopted_name","adopted_url","adopted_at"}],"count":N}`；`kind` 为 `added/removed/fixed`，`kind_label` 为对应中文（新增源/移除源/修复源）；默认 limit 50，上限 500。
  - `POST /api/v1/upstream/sync`：立即同步全部订阅源，返回 `{"ok","feeds","added","failed","errors"}`；部分/全部 feed 失败时 `failed>0`、`ok=false`、`errors` 列出原因，HTTP 仍 200。
- **SSR**：`/sources` 页新增「上游来源变更提示」区块（展示最近 50 条：时间/仓库/类型/插件/标题/commit，以及上次同步时间/错误、订阅源数量、间隔），带「立即同步」表单 `POST /sources/upstream/sync`（成功后 303 回 `/sources?msg=...`）；无数据时显示「暂无上游变更提示」。
- **边界**：提示自动同步只落库并在 `/sources` 页与 API 展示，尚未接入 BR-7 通知渠道 / BR-11 报告（见未决问题）；不自动改代码。同步为串行拉取各 feed，受 HTTP 客户端超时约束。

### 上游提示「采纳 → 一键加来源」（BR-1 §8 收尾，2026-12-29 补齐）

- **持久化**：不改 `config.yaml`。采纳结果落 SQLite `upstream_notice` 表新增列 `adopted`（0/1）、`adopted_name`、`adopted_kind`、`adopted_url`、`adopted_at`（老库 `ensureBR1Schema` 懒迁移 `ALTER TABLE` 补列）；`MarkUpstreamNoticeAdopted` 带 `WHERE adopted = 0`，返回 `changed=false` 即幂等跳过，不重复加来源、不改写已有采纳字段。
- **检索时合并**：`internal/server/search_api.go` 的 `mergedSearchSpecs(ctx)` = `SearchSpecs(cfg)` + `store.ListAdoptedUpstreamSources(ctx)`（已采纳来源恒为启用态，`Priority=20`、`Tags=pan,115,quark,baidu,other`）；`prepareWeb` 与 `/sources` 来源清单都用它，`search.New` 聚合器因此把采纳来源注册为可用适配器；采纳时 `Server.registerAdoptedSource` 立即 `agg.Register` 进运行中聚合器，下一次检索即生效。
- **来源推导**（`deriveAdoptedSource`）：只支持 PanHub 插件目录仓库（`repo` 含 `panhub`）的提示；提示未提到插件名（`plugin == ""`）、`kind == "removed"`（源移除变更）、非 PanHub 仓库、URL 非法 → 400 带原因。插件名用作来源名（如 `ouge2`），`kind` 走 `search.InferPanHubSite(plugin, url)` 映射到内置 PanHub 站点 kind（`melost/quark4k/dyyjv/pansearch/ouge/wanou`，可用站点名当 kind 直接建适配器）；映射不到站点时登记为 `kind=panhub`（适配器侧按未知 site 忽略，已登记但不参与检索）。`url` 可选覆盖（缺省用站点默认地址）。
- **API**（鉴权与现有 `/api/v1/*` 一致，未登录 401）：
  - `POST /api/v1/upstream/notices/{id}/adopt`：单条采纳，可选 JSON/form 字段 `url` 覆盖站点地址；返回 `{"ok","adopted","skipped","sources":[来源名],"errors":[]}`。id 非法 400、提示不存在 404、不可推导 400（`ok=false` + 原因）。
  - `POST /api/v1/upstream/adopt`：批量采纳，body `{"ids":[1,2]}` 或表单 `ids=1,2`（空 ids → 400）；逐条处理，可推导的采纳、已采纳的计 `skipped`、不存在/不可推导的记 `errors`，HTTP 仍 200；重复批量幂等（第二次 `adopted=0`、`skipped=N`）。
- **SSR**：`/sources` 页「上游来源变更提示」区块每条提示新增「操作」列：未采纳显示 `采纳` 按钮（form POST `/sources/upstream/adopt`，隐藏字段 `id`，可选 `url`）；采纳后 303 回 `/sources?msg=...`（失败 `bad=1&msg=原因`；重复采纳提示「已采纳，来源不重复添加」），该行变为「已采纳」+ 新来源名 `code`。
- **单测**：`internal/server/upstream_adopt_test.go`（采纳幂等、落库字段、`/api/v1/sources` 启用态、采纳后真实参与 `POST /api/v1/search` 并返回条目、模拟重启后 `mergedSearchSpecs`/聚合器仍含采纳来源、错误分支、批量、SSR 按钮/跳转/已采纳态）、`internal/store/upstream_adopt_test.go`（`MarkUpstreamNoticeAdopted` 幂等/不改写、`ListAdoptedUpstreamSources`）。
- **边界**：Prowlarr/Indexers 仓库的提示（BT 站 YAML 定义）不能直接映射到内置适配器，采纳返回 400 并说明原因；采纳来源不写进 `config.yaml`，同名来源若已在配置 `search.sources` 中，合并时按 `Name` 去重（先配置后采纳）。

### 跨来源同一资源「其他来源也有」提示（2026-12-29 可选增强）

- **只做提示，不改展示结构**：结果仍只按来源分组，不做跨来源排序/加权/合并去重；每条结果额外标出同类资源在哪些其他来源也命中。
- **判定键**（`internal/search/other_sources.go` 的 `resourceMatchKey`）：
  - 磁力 / 种子：优先用 `info_hash`（hex/base32 统一小写 40 位 hex）；
  - 网盘分享链接：网盘类型 + 分享码（`/s/<code>`、`/share/<code>`、百度 `/share/init?surl=<code>`；`other` 再带 provider 区分阿里云盘/123 云盘等，如 `pan:115:<code>`、`pan:quark:<code>`、`pan:baidu:<code>`、`pan:other:阿里云盘:<code>`）；分享码保留大小写；
  - 无分享码 / 无 infohash：退化为规范化标题（去空白、小写、去符号，仅保留字母/数字/CJK，保留年份数字避免误判）。
- **输出**：`search.Item` 新增 `AlsoInSources []string`（JSON `also_in_sources,omitempty`）；由 `annotateAlsoInSources` 在 `SearchQuery` 聚合末尾统一标注（去重，顺序跟随结果分组顺序，稳定）；不含本来源。`POST /api/v1/search` 的 `sources[].items[].also_in_sources` 直接输出该字段；SSR `/search` 每条标题下方显示小字「其他来源也有：X、Y」。
- **单测**：`internal/search/other_sources_test.go`（同分享码 / 同 infohash / 同标题跨源命中、不同资源不误判、无分享码按归一标题、分组结构与顺序不变）、`internal/server/search_test.go`（API `also_in_sources` 字段 + SSR 提示渲染）。

### 百度网盘可落地（2026-12-29 用户拍板变更）

- **口径变更**：百度网盘由「只做发现」改为「可落地」，链路与夸克一致：百度分享 → 转存到自己百度账号的中转目录 → 取直链下载 → 上传 115 待整理目录（跨盘复制，见 `docs/tech/br-02-transfer-copy.md`）。
- **链接识别**（`internal/search/links.go`）：`pan.baidu.com` / `yun.baidu.com` / `eyun.baidu.com` 分享链接分类为 `baidu`，`Landing=transfer`、`DisplayOnly=false`（其他网盘仍 `Landing=display`）；支持 `?pwd=` / `?password=` 与文本「提取码: xxxx」。
- **手动粘贴**（`internal/server/search_api.go: doPaste`）：百度链接不再走「仅记录/仅展示」分支，改为创建 `baidu_crosspan` 任务（复用 `transfer.Service.Submit`，百度链接自动路由该 kind）；消息为「已创建百度→115 跨盘复制任务 #N」。
- **检索页**：百度条目 `Landing=transfer` 后出现「转存」按钮（落 `/transfers` 提交表单，百度 URL 由 `Submit` 自动路由 `baidu_crosspan`）。
- **边界（真实接口需百度 Cookie 实测）**：`internal/netdisk/baidu.go` 按百度网页版公开接口形态实现（`/share/verify`、`/share/list`、`/share/transfer`、`/api/list`、`/api/create`、`/api/download`、`/api/filemanager`、`/api/gettemplatevariable`），单测全部走 httptest 假服务（`internal/netdisk/baidu_test.go`、`internal/transfer/baidu_adapter_test.go`）；**真实端点参数/响应形态与 errno 口径需绑定百度 Cookie 后实测回填**（同 M-2/M-3 惯例）。不写死、不提交任何真实 Cookie。

### 实现边界 / 与方案的差异

- 单源超时改为 `context.WithTimeout` 主动取消并记为失败（`status=timeout`）；不再保留旧的“慢源后台继续写缓存”异步语义
- 115 远端任务 ID 暂存于 `transfer_task.raw_error` 的 `115_task_id=<id>` 前缀（未加独立列）
- 115 云离线接口已按 2026-12-28 真实账号实测端点修正：`GET/POST https://115.com/web/lixian/?ct=lixian&ac=add_task_url|task_lists`（原 `webapi.115.com/offline/*` 已 404）；任务 ID 为响应 `info_hash`
- 检索历史 `type/year` 已落库（`search_request` 列 + 老库懒迁移），重跑按历史恢复
- 来源“支持渠道”由 kind/tags 推导，未做独立配置字段
- 已落地的集成修正：`SetSourceEnabled` 允许启停库中已登记来源；停用来源健康展示优先显示 `disabled`
- 上游提示默认订阅源按文档 §8 取 PanHub 插件目录与 Prowlarr/Indexers 的 GitHub commit atom 源；`upstream.feeds` 显式配置时整体替换默认（见上「上游来源变更提示」节）
- 验收：`go build ./...`、`go vet ./...`、`go test ./...` 全通过；`pandanexus verify` 105 项 PASS（2026-12-29 BR-1 增强 +12）

### 真实接口回填（2026-12-28，真实 115 账号实测）

- 提交：`POST https://115.com/web/lixian/?ct=lixian&ac=add_task_url`，表单 `url=<磁力或 .torrent 直链>&wp_path_id=<c>`；成功返回 `state=true` + `info_hash`（任务 ID）。
- 失败样例：`{"state":false,"error_msg":"错误的链接","errno":0,"errcode":10004}`（错误提示优先取 `error_msg`，`errno` 可能为 0，取非 0 的 `errcode`）。
- 列表：`GET https://115.com/web/lixian/?ct=lixian&ac=task_lists&page=N`，顶层 `tasks[]`（`info_hash` / `name` / `status` 0 等待、1 下载中或等待、2 完成、-1 失败 / `percentDone` / `display_status` / `status_text` / `errmsg`），按 `page_count` 逐页拉取。
- `.torrent` 直链可直接喂 115 云离线（已实测提交成功）；115 网页版无 seed 文件上传接口（`ac=add_task_torrent` 返回 `undefined action!`），`OfflineAddTorrent` 保留契约但明确报错，不静默。
- 目标目录（`wp_path_id`）由配置 `netdisk.p115_organize_cid` 提供（默认 `"0"` = 115 默认离线目录），即 115「待整理目录」的 cid，是 BR-1 云离线提交与 BR-3 待整理目录共用的**单一事实源**：`internal/config/config.go`（`Netdisk.P115OrganizeCID`，`Default()` 为 `"0"`）→ `internal/transfer/config.go`（`FromConfig`，`Config.P115OrganizeCID`）→ `internal/transfer/offline.go`（`SubmitOffline` 调 `P115.SetOfflinePathID`）→ `internal/netdisk/p115_offline.go`（`OfflineAddURL` 表单 `wp_path_id`，空则回退 `0`）。
- 遗留：默认值保持 `0`；真实环境需先建 115 待整理目录并取其 cid 填到 `netdisk.p115_organize_cid`（文档不臆造具体 cid）。

### 仍需真实环境验证

- 115 待整理目录 cid：需在真实环境创建待整理目录后，将其 cid 填入 `netdisk.p115_organize_cid`（未填时仍走 115 默认离线目录 `0`）；带自定义 cid 的 `wp_path_id` 提交尚未在真实 115 账号实测。

### 目录选择（LitePan/OpenList 模式，2026-12-28）

> 云下载目录（云离线提交的 `wp_path_id`）来源从「手填 config」升级为「/netdisk 页面界面选目录」，对齐 LitePan/OpenList 的凭据纳管 + 界面选目录模式。

- **三个目录槽位**（均可在 `/netdisk` 页「115 目录选择」区块选择）：
  1. **云下载目录**：BR-1 云离线提交 `wp_path_id`（本节）
  2. **待整理目录**：BR-3 扫描入口（见 [br-03](br-03-organize-classify.md)）
  3. **已整理目录**：BR-3 移动产出的媒体库根（见 [br-03](br-03-organize-classify.md)）
- **持久化**：`app_setting` 表（`internal/store/ext.go` 的 `GetSetting`/`SetSetting`），键 `netdisk.p115.dir.download` / `netdisk.p115.dir.inbox` / `netdisk.p115.dir.library`，值为 JSON `{"cid":"…","path":"…"}`
- **兜底顺序**：`app_setting` 优先 → config `netdisk.p115_organize_cid` 兜底 → 默认 `"0"`（115 默认离线目录）。config.yaml 不新增键。
- **API**：`GET /api/v1/netdisk/p115/dirs?parent_cid=<cid>`（只读目录浏览，懒加载子目录；无凭据/冷却/风控均 HTTP 200 + `state:false` + `error`），实现 `internal/server/netdisk_dirs.go`
- **节流与冷却**：与 BR-3 整理共享同一 `organize.Pacer` 实例（读/写间隔 + 抖动）与 `account_cooldown` 阶梯（见 `internal/server/p115_throttle.go`）
- **BR-1 链路改动**：仅目录值来源——`internal/server/web.go` `prepareWeb` 构造 `transfer.Config` 时先查 `app_setting`（`netdisk.p115.dir.download`），取不到用 config 兜底；`internal/transfer/offline.go` 与 `internal/netdisk/p115_offline.go` 本身不动。
