# BR-1 资源发现 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定；实现已合入（2026-12-28，离线验证通过；基线来源清单待取、真实网络与 115 离线接口待联调） |
| 业务需求 | [BR-1 资源发现](../requirements/v2.md#br-1-资源发现) |
| 相关议题 | T-3.7 搜盘来源接入、T-2.5 网盘限速、T-2.6 前端形态 |
| 前置验证 | V-5 搜盘来源可长期依赖 |
| 阻塞于 | 基线来源清单（需回到 192.168.1.0/24 网络取 PanSou 配置） |

## 业务约束（不可违反）

- BR-1.2 检索来源可插拔，单一来源失效不影响其余来源
- BR-1.5 来源清单与可靠性可见，失效来源被明确标记而非静默少结果
- BR-1.3 支持手动粘贴分享链接入库，不依赖检索
- BR-1.4 记录检索与入库历史
- BR-R3 故障必须落在可见状态上，不允许静默无结果
- 参考实现：PanSou（现状端口 8081），**新系统自研，不保留 PanSou 运行时**

## 技术方案

### 1. 来源模型

PanSou 的「源」实际是两类，新系统把两类都收成统一的**来源适配器**：

| 类型 | 现状对应 | 抓取形态 |
|---|---|---|
| TG 频道 | `CHANNELS` 环境变量（默认 `tgsearchers7`） | 通过 TG 搜索站按频道抓取 |
| 站点 | `plugin/<name>/*.go`（编译进二进制） | 直接抓第三方站点（常带多镜像域名，如 `labi` → `xiaocgege.shop` / `feimo.fun`） |

- 适配器目录：`sources/<name>/`，实现统一接口 `fetch(keyword) → Item[]`
- 元数据：`name`、`kind`（tg-channel / site）、`priority`、`tags`、`enabled`
- 新增一个来源 = 加一个适配器（实现 + 注册），聚合器与前端不改

### 2. 适配器契约

- 输出归一化条目：`{title, share_url, pan_type(115/quark/其他), quality, is_quark, source, published_at?}`
- 失败返回 error，不抛给调用方；聚合器负责记录该源状态
- 归一化：`pan_type` 由链接域名判定（`pan.quark.cn` → quark，`115.com` / `115cdn` → 115，其余 others）
- `quality` 从标题解析（`4K` / `2160p` / `1080p` / `720p` / `未知`）

### 3. 聚合器

- 并发查询所有 enabled 来源，**单源独立超时 4s**（可配置）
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

### 8. 上游来源变更订阅（决策 2）

**核实结论**（已读 PanSou 源码 `config/config.go`、`plugin/plugin.go`、`plugin/labi/labi.go`）：

- PanSou **没有远程订阅/自动更新机制**：`CHANNELS`、`ENABLED_PLUGINS` 都来自环境变量；插件是 Go 代码编译进二进制，没有 registry URL
- 上游更新走 GitHub 仓库 commit（实测近期：2026-10-12 新增插件 `488run`；2026-10-08「移除四个确认失效的数据源插件」+「libvio/pan365/zhizhen 三个插件按实测真因修复」）

**订阅做法**：

- 中枢建低频任务（每日 1 次）拉 `https://github.com/fish2018/pansou/commits/main.atom`（或 GitHub API），只产出「上游来源变更提示」：新增插件 / 移除插件 / 修复插件
- 提示落 BR-11 报告 + 通知渠道（渠道见 BR-7），**不自动改代码**
- 理由：插件是 Go + 站点特化解析逻辑，无法在新系统直接加载；订阅上游 = 订阅「哪些源活了/死了」的线索，不是订代码
- 可选：解析 `plugin/<name>/*.go` 里的域名（如 `sourceURLs`）生成候选来源清单，人工确认后落地适配器

**不保留 PanSou**：迁移完成后 8081 下线，不作为运行时来源适配器。

### 9. 存储对象

| 对象 | 用途 |
|---|---|
| `source` | 来源注册表：id、name、kind、enabled、status、last_ok_at、last_error、fail_count、backoff_until |
| `search_request` / `search_result` | 检索与入库历史 |
| `upstream_notice` | 上游变更提示：repo、sha、kind、plugin、seen_at |

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 基线来源清单 | 重新讨论来源清单 / 用现有 PanSou 启用列表 | **用现有 PanSou 实际启用的来源作基线** | 用户决定；避免拍脑袋选源 |
| 是否保留 PanSou | 留作外部来源适配器 / 不保留 | **不保留**；改为订阅上游 commit 线索 | 用户决定；PanSou 无远程订阅机制，只能订 GitHub 仓库；插件是 Go 代码无法直用 |
| 结果排序 | 相关度加权 / 不排序 | **只按来源分组，不排序** | 避免把主观排序写进代码，由来源分组承担 |
| 已入库标记 | 不做 / 做 | **做** | 成本低，避免重复入库 |
| 来源失效的可见性 | 静默少结果 / 显式标记 | **显式标记**：连续 3 次失败标「已失效」，不自动删除 | BR-1.5、BR-R3 |

## 未决问题

- [ ] **基线来源清单**：现有 PanSou 的 `ENABLED_CHANNELS` / `ENABLED_PLUGINS` 实测（当前本机在 192.168.133.76，`192.168.1.180:8081` 取不到响应；需回到 192.168.1.0/24 网络或由用户提供配置）
- [ ] 上游变更提示要不要接通知（等 BR-7 告警渠道）—— 不阻塞 BR-1 实现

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
| 来源适配器（dmhy/mikan/acgrip/nyaa/anibt/rss/tg-channel/site 等） | `internal/search/sources.go`、`sources_rss.go`、`sources_html.go`、`contract.go`（`BuildSources`） |
| 健康状态机（失败/降级/失效/恢复/空结果计数/退避/手动检查/启停） | `internal/search/health.go`、`search.go`、`store/ext.go`（`RecordSourceCall`、`ListSourceStates`） |
| 检索聚合与已在库 | `internal/search/search.go`（`SearchQuery`；资源级 `HasLandedURL` + 片名级 `CountLibraryItemsByTitle`） |
| 入库历史存储与查询 | `internal/store/landing.go`（`landing_record` 表） |
| 115 云离线接口 | `internal/netdisk/p115_offline.go`（`OfflineAddURL` / `OfflineAddTorrent` / `OfflineList`） |
| 离线提交与幂等 | `internal/transfer/offline.go`（`SubmitOffline` / `RefreshOffline`） |
| HTTP API | `internal/server/search_api.go`：`POST /api/v1/search`、`GET /api/v1/search/history`、重跑、`POST /api/v1/paste`、`GET /api/v1/sources`、启停/检查、`GET /api/v1/landing-history` |
| SSR 页面 | `internal/server/search_web.go`：`/search`、`/sources`、`/history` |
| 配置与接线 | `internal/config/config.go`（`Search.Sources` 默认清单 dmhy/mikan/acgrip/nyaa/anibt）、`internal/server/search_api.go`（`SearchSpecs`/`SyncSources`）、`cmd/pandanexus/serve.go` |

### 实现边界 / 与方案的差异

- 单源超时改为 `context.WithTimeout` 主动取消并记为失败（`status=timeout`）；不再保留旧的“慢源后台继续写缓存”异步语义
- 115 远端任务 ID 暂存于 `transfer_task.raw_error` 的 `115_task_id=<id>` 前缀（未加独立列）
- 115 离线接口按已知 webapi 路径实现并用 httptest 验证；真实账号未联调
- 检索历史 `type/year` 已落库（`search_request` 列 + 老库懒迁移），重跑按历史恢复
- 来源“支持渠道”由 kind/tags 推导，未做独立配置字段
- 已落地的集成修正：`SetSourceEnabled` 允许启停库中已登记来源；停用来源健康展示优先显示 `disabled`
- 验收：`go build ./...`、`go vet ./...`、`go test ./...` 全通过；`pandanexus verify` 88 项 PASS

### 仍需内网/真实环境验证

- M-1 基线来源清单（`ENABLED_CHANNELS` / `ENABLED_PLUGINS`）与真实来源可达性（dmhy/mikan/acgrip/nyaa/anibt）
- 115 云离线真实提交（`offline/add_task_urls` / `add_task_torrent` / `get_list` 路径与返回结构）
- `.torrent` 直链能否直接提交 115 云离线（不能则走 `OfflineAddTorrent` 下载种子文件后上传）
