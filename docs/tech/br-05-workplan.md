# BR-5 媒体库与播放入口 · 工作项与实施计划

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已收尾（2026-12-31：全部工作项完成；原 P5 内网/迁移相关项经用户定关闭，BR-12 迁移类事项挂起；**2026-12-31 追加 BR-5.8 起播预热方案 A 已落地并部署验收**） |
| 依据 | [br-05-library-playback.md](br-05-library-playback.md)（业务约束 / §1 方案 / §13 演练记录）、[docs/todo.md](../todo.md) BR-5 段 |
| 口径 | 文档口径以 `docs/requirements/`（业务）与 `docs/tech/`（技术）为准；每轮改动落地后回填对应文档与 `docs/todo.md` |
| 铁律 | 任何改动完成后交叉编译 linux/amd64 部署 **xibei16g** 验证（healthz / api/v1/health / 页面与 API 实测）；部署对象必须是**干净 HEAD 的已提交内容** |


## 进展（2026-12-30）

| 工作项 | 状态 | 证据 |
|---|---|---|
| W-1 媒体库视图 | ✅ 已落地 | `/library` + `/api/v1/library/overview`：线上 200，条目 182、分类 综艺 181·未分类 1、状态 已入库 1·已刮削 181、最近新增列表非空 |
| W-2 条目搜索 | ✅ 已落地 | `/api/v1/library/search?q=扬名立万` → 1 条（mode=redirect、link_state=ok、metadata_state=done、playable_url=换链地址）；**响应与页面均不含直链原文** |
| W-3 失效比例 + 告警 | ✅ 已落地 | `/api/v1/library/health`（counts / invalid_ratio / threshold / exceeded）；阈值 `playback.invalid_alert_ratio`（默认 1%）**已接到巡检**并用共享告警管理器落 `alert_state` critical |
| W-4 Emby 库刷新 | ✅ 已落地（真机验证） | 新增 `internal/embyclient`（`POST /Library/Refresh` + `X-Emby-Token` 头）；服务器上 `pandanexus library --action index` → 「emby 刷新已触发」，Emby 侧 item id 7 仍可见 |
| W-5 302 按 Host 派生 | ✅ 已落地（线上实测） | 内网 Host → 内网 Location；公网 Host → 公网 Location；`X-Forwarded-Host` 优先；播放链路无回归（CDN Range 206） |
| W-6 降级自动恢复 | ✅ 已落地 | `CanRecover` + `applyFetched` 成功路径：降级 → 已入库（`failure_kind` 清空、`check_result=ok`）；失效条目不复活 |
| W-7 V-1 局域网端 | ❌ 已关闭（2026-12-30 用户定） | 当前阶段只公网部署、不迁盒子 → 局域网端起播不作验收项；公网端已验（302 原样 + Range 206 + 不代理/不转码） |
| W-8 M-7 剩余子项 | ❌ 已关闭（2026-12-30 用户定） | 神医助手已确认「未安装」→ 不适用；MP 插件清单 / 现状 `.strm` 生成方不再追踪 |
| W-9 V-2 凭据链 | ✅ 已有可用 key | 2026-12-30 确认：Emby API Key 已归位可用（4 种传法 200） |
| W-10~W-12 文档对齐 | ✅ 已完成 | commit `d0e9d64` |

**阶段状态**：P0 ✅ / P1 ✅ / P2 ✅ / P3 ✅（含 W-9 真机）/ P4 ✅ / P5 ✅（比例证据已产出；内网与迁移相关工作项挂起，见下节）。

### 收尾批次（2026-12-31，6 个子代理 worktree 并行）

| 原 §16 待办 | 落地 | 合并提交 | 线上证据 |
|---|---|---|---|
| #3 BR-A5/A9 比例证据 | `internal/playbackdrill` + `library --action baseline-scan\|degrade-drill`，报告落 `report` 表（`docs/tech/br-05-playback-drill.md`） | `34dc6d5` → `bb6c586` | 基线 182/182 ok（100%）；停中枢降级演练 3/3 通过（100%） |
| #4 失效阈值 1% | `playback.invalid_alert_ratio=0.01` 复核保持 | `4e9db6e` | 线上基线 182 条全 ok |
| #5 XFH 可信代理白名单 | `playback.trusted_proxies`（默认回环）+ gateway 重建转发头（`docs/tech/br-05-trusted-proxies.md`） | `8786a6b` | verify PASS=152；公网 302 与内网派生均正常 |
| #6 降级条目重入库 | `state.CanIndex`：降级(`link_invalid`) 直接放行并清空 `failure_kind`；失效仍终态 | `53c3ffa` | 临时库：降级条目 index 成功、失效条目拒绝且零副作用 |
| #7 Emby 双库重建能力 | `pandanexus emby --action ensure-libraries [--dry-run]`（`docs/tech/emby-libraries.md`） | `8e3b5e4` | dry-run / real 均 `existing 电影` + `existing 电视剧` |
| #8 direct 老条目归一 | `library --action reset-direct [--pickcode PC]` | `3ea8203` | 182 条全部 redirect（含扬名立万），重复执行幂等 |

**部署记录**：commit `bb6c586`（干净 HEAD → `git archive` → 交叉编译 linux/amd64 → scp `.new` 原子替换 → 双服务重启；重启瞬间一次 `SQLITE_BUSY` 3 秒自恢复）→ `/healthz` ok、`/api/v1/health` db=ok；随后 BR-7 流程以 `ef5e64a` 重新部署（包含本批提交）。

### 追加（2026-12-31，BR-5.8 起播预热）

| 项 | 结果 |
|---|---|
| 实测结论 | Emby 4.10.3.0 读 nfo 元数据但**不读 `<fileinfo>/<streamdetails>`**；扫库不探测，首次 `POST /Items/{id}/PlaybackInfo` 才沿 302 到 115 探测（3.36s，后永久缓存，二次 0.015s）→ 原「写 nfo 预填」与「减少重复探测」不成立，唯一痛点是每条首次起播 ~3.4s |
| 方案 A 落地 | 入库后中枢主动预热 Emby 探测：`internal/embyclient/prewarm.go`（`PrewarmPath`）、`internal/store/library_prewarm.go`、`emby --action prewarm`、`library index/refresh/index-batch` 与自动入库钩子触发、`emby.prewarm`（默认 true） |
| 提交 | `67ed7da` feat(br-5.8)；`21003f9` fix(verify) 护栏 + 部署/验收/事故文档 |
| 部署与验收 | xibei16g 部署 `67ed7da` → `/healthz` ok、`/api/v1/health` ok；临时条目 `ZZPrewarmTest`（id 204，pickcode `zzprewarmtestpc`）`emby --action prewarm` 后 Emby item 424 `RunTimeTicks=73955620000`、streams=h264 1920×808 + aac、二次 `PlaybackInfo` 0.008s；验收后已删临时条目/目录并刷新 Emby（182 条无残留） |
| 存量回填（2026-12-31 完成） | 首次回填发现 180 条 `mode=direct` 旧直链 403 探测被当成功 → ① `de69628` 给 `PrewarmPath` 加媒体信息校验（HTTP 200 但 `MediaSources` 空→报「预热未生效」）；② 线上 `library --action reset-direct`（`candidates=180 reset=180 written=180 failed=0`，182/182 均 redirect）+ `POST /Library/Refresh`（204）；③ 重跑 `emby --action prewarm --limit 200`：`成功=178 失败=4`（均为 `坑王驾到` 单集，3 超时 + 1 空 MediaSources，重试 3.2~3.7s 均成功）；复查 Emby `total=182 noRunTime=0 noStreams=0`（全部已缓存）；`docs/tech/br-05-library-playback.md` §17 已按实测重写 |
| 同日事故与护栏 | 14:22Z 另一并发流程将 `pandanexus verify` 跑在生产库/媒体根，写入 18 条假 `media_item` 并把 p115 凭据置 `auth_invalid`；已全部清理恢复（media 182、任务/链路 182、p115 凭据 ok）。`verify` 加护栏：未传 `--force` 拒绝在非空 `--db`/`--root` 上运行（`21003f9`，已部署，线上 verify 182 PASS / 误用被拒） |


## 挂起项（2026-12-31 用户定）

BR-5 自身无未闭合项。以下与「迁回 8G 盒子」绑定的工作在用户主动提出迁移前**一律挂起**，不影响当前公网部署：BR-12 迁移与切换（窗口/演练环境/V-3 观看记录迁移）、M-12 入口端口已定案上线、M-13 已关闭（`/setup` 自设凭据），其余：U-2/U-3/U-4/U-5/U-9（内网配置采集、代理订阅、迁移窗口、演练环境、订阅续费）、BR-4 台账外遗留目录补录（M-10 盒容量 128G 已由用户 2026-12-31 确认关闭、M-11 已关闭）。恢复条件：用户明确声明切换部署目标。

**部署记录**：commit `fa46721`（干净 HEAD → `git archive` → 交叉编译 linux/amd64 → scp `.new` 原子替换 → `pandanexus` 与 `pandanexus-gateway` 双服务重启）。
线上实测：`/healthz` ok、`/api/v1/health` db=ok、三个新 API 返回真实数据、未登录 401、`/library` 200（网关侧同样 200）、CDN Range 206；
服务器上 `pandanexus verify` **124 项全 PASS**（本地同样 124 全 PASS）。

**W-13 入库自动化（2026-12-30 已落地并真机跑通）**

| 字段 | 内容 |
|---|---|
| 缺口（已闭合） | `library.Index` 原本**只从 CLI 单条触发**（`pandanexus library --action index --pickcode <pc>`），没有「刮削完成 → 自动入库」的链路，也没有批量补录入口。线上后果：媒体库里 182 条条目中只有 **1 条**真正写了 `.strm`（其余 181 条停在「已刮削」），Emby 只看得到这一条 |
| 目标 | ① 刮削完成（或刮削结论落定）后自动推进「已刮削 → 已入库」：写 `.strm` + 落 `strm_link` + 触发 Emby 库刷新（复用 W-4 的 `internal/embyclient`）；② 批量补录存量：把已在库目录里的条目按 pickcode 批量入库（幂等，重复跑不重写） |
| 改动面 | `internal/metadata` 刮削完成回调 → 新增「入库触发」钩子（参照 BR-3 的 `OnOrganized` 形态）；`cmd/pandanexus/library.go` 增加 `--action index-batch`（按 pickcode 列表 / 按已刮削状态筛选）；`internal/library` 复用现有 `Index`（幂等键 `media_item_id + organize_task_id` 不变） |
| 验收 | ① 一条已刮削条目自动产生 `.strm` 并在 Emby `/Items` 可见；② `index-batch` 对 181 条存量执行后，`media_item` 状态分布变为「已入库 182」，`strm_link` 行数与条目数一致；③ 重复执行不产生重复行、不重写内容（幂等） |
| 依赖 | 取链必须走 115（每个条目一次取链）→ 必须遵守 BR-R1 限速（单并发 + 间隔 + 抖动退避），批量补录按 `internal/ratelimit` 排队 |
| 风险 | 中——一次批量补录会产生上百次 115 取链，**必须分批 + 限速 + 可中断**，不能一把梭；`.strm` 里的 redirect 地址写死为当前配置的公网入口（换地址时需评估存量重写） |
| **落地结果（2026-12-30 真机）** | ① **回填**：`pandanexus library --action backfill-pickcode` → `scanned=181 matched=181 updated=181 failed=0`，耗时 8.3s（目录缓存使 115 调用降到「目录数」级：181 条只发了 8 次列目录）。② **匹配口径修正**：115 侧文件**保留原名**（BR-3 只规范目录与中枢侧命名），`organize_task.target_path` 记的是中枢规范名 → 精确匹配必然落空（首次真机跑 181/181 全失败），改为「target 规范名 + src 原始名」双候选（commit `b70ea2e`）。③ **批量入库**：`--action index-batch` → 182 条全部「已入库」、182 个 `.strm` 落盘、182 行 `strm_link`（181 redirect + 1 direct），全部走换链地址（不取直链）。④ **自动入库**：`metadata` 的 `OnScraped` 钩子在刮削落定（done/missing）后触发 `library.Index`（幂等），失败/断供不触发；与刮削落盘的 Emby 刷新**共用同一个带 300s 最小间隔的刷新钩子**。⑤ **线上补建 Emby「电视剧」库**：此前 Emby 只有「电影」库（`/media/电影`），剧集落在 `/media/电视剧` 根本没被扫 → 新建 `CollectionType=tvshows` 的库（**Emby 4.10 的建库端点要 request body，query 参数会被忽略**——第一次建成了 movies 库，已删除后按 OpenAPI schema 重建）；结果 **Series 1 + Episode 181 + Movie 1**，INV-1~4 全 ok。⑥ 播放链路复验：新集目 `.strm` → `/play/<pc>` → 302 → CDN Range **206** |

**本轮新增待办**（不阻塞，已记入 `docs/todo.md`）：
- `X-Forwarded-Host` 无可信代理白名单（已限制字符集；收紧需新增 config 项与部署口径）
- 降级条目不能直接重新入库（`Index` 走单向推进，须先续签成功自动恢复）
- 两服务同时重启瞬间出现一次 `SQLITE_BUSY`（网关与中枢共库），3 秒后自恢复，非本次改动引入

---

## 0. 现状结论（BR-5.1–5.7 对照）

> **注（2026-12-31 更新）**：本表为 2026-12-30 W 计划开工前的现状快照，表内「剩余工作项」W-1~W-13 及相关收尾项（含 `BR-5.8` 起播预热）**均已落地并上线验收**，逐项状态见 §3 与 `/Users/panyuwen/.t3/projects/pandanexus/docs/tech/br-05-library-playback.md` §14–§17。

| 约束 | 要求 | 现状 | 结论 | 剩余工作项 |
|---|---|---|---|---|
| BR-5.1 | 整理完成的条目产出媒体库索引 | `internal/library.Index` 写 `.strm`（原子 rename）+ `strm_link` + `library_index_task`；真机已生成 `电影/华语电影/扬名立万 (2021)/…1080p.strm` | ✅ | — |
| BR-5.2 | 中枢换 115 直链并跳转，流量不经盒子 | `GET /play/{pickcode}` → 302 到 CDN（不代理载荷）；入口层 `internal/server/emby_play.go` 拦截拉流发 302 | ✅ | W-4（库刷新）、W-5（Host 派生） |
| BR-5.3 | 播放地址客户端可达、返回媒体内容 | 实测 `/play/<pc>` → 302 → CDN 206；SenPlayer 真机起播（B-3.3） | ✅ | W-7（局域网端补验） |
| BR-5.4 | 直链失效能感知，**失效比例可见** | 单条判定已实现（403→`link_invalid`、404→`resource_deleted`、超时→`unknown`）；巡检落 `probe_record`/`strm_link.check_result` | ⚠️ **只到单条，缺比例与告警** | **W-3** |
| BR-5.5 / BR-R4 | 中枢不可用时已入库内容仍可播 | 入口层拆独立网关（`pandanexus gateway`），停中枢后 `/emby` 200、拉流 302、`/play` 换链 302 正常（B-4.4/B-4.5） | ✅ | W-6（降级自动恢复） |
| BR-5.6 | 媒体库视图：总数、分类分布、最近新增 | **无** `/library` 页、无 `/api/v1/library/*`；store 只有 `CountMediaItemsByState`/`ListMediaItemCategories` | ❌ **空白** | **W-1** |
| BR-5.7 | 按名称搜索条目，给出可播地址与元数据状态 | **未实现**（无按名查询、无可播地址输出） | ❌ **空白** | **W-2** |
| BR-A5 / BR-A9 | 播放成功率 ≥99% / 降级可播 ≥99% | 有单条演练证据（B-4.x），**无比例统计** | ⚠️ | W-3 + P5 全量统计 |
| INV-1/2/4 | 不刮削 / 禁转码 / 不连 Emby 原生端口 | BR-8 已接真实 Inspector 并修掉 10 项开关破坏 | ✅ | — |

**结论**：BR-5 的"技术方案 + 核心播放链路"不需要重做；剩余 = **两片界面/查询空白（W-1/W-2）+ 一项失效可见（W-3）+ 三项收尾（W-4/W-5/W-6）+ 真机收口（W-7~W-9）+ 文档对齐（W-10~W-12）**。

---

## 1. 工作项清单

### A 组 · 补业务约束空白

#### W-1 媒体库视图（BR-5.6）

| 字段 | 内容 |
|---|---|
| 目标 | 提供条目总数、分类分布、状态分布、最近新增四类统计，供页面与 API 读取 |
| 改动面 | ① `internal/store/p3_ext.go`（或新 `internal/store/library_view.go`）：`CountMediaItemsTotal`、`CountMediaItemsByCategory`（`GROUP BY category`）、`ListRecentMediaItems`（`ORDER BY created_at DESC LIMIT n`）、复用已有 `CountMediaItemsByState`；② 新增 `internal/server/library_api.go`：`GET /api/v1/library/overview` → `{total, by_state, by_category, recent[]}`；③ 新增 `internal/server/library_web.go`：`GET /library` SSR 页（沿用 `addPage`/`render` 机制） |
| 验收 | 线上 `/api/v1/library/overview` 返回真实库统计（xibei16g 的 `media_item` 现有条目）；`/library` 200 且四类统计与 DB 一致；未登录 303 → 登录 |
| 依赖 | 无（纯只读） |
| 风险 | 低 |

#### W-2 条目搜索 + 可播地址 + 元数据状态（BR-5.7）

| 字段 | 内容 |
|---|---|
| 目标 | 按名称（中文片名/原名）搜索条目，输出**可播地址**与**元数据状态** |
| 改动面 | ① store：`SearchMediaItemsByTitle(ctx, kw, limit)`（`media_item` JOIN `strm_link` JOIN `metadata_task`）；② `GET /api/v1/library/search?q=`，每条返回：`title/year/kind/category/strm_rel_path`、**可播地址**（redirect 模式给 `<play_base>/<pickcode>`；direct 模式只给"已回写直链"标记）、**元数据状态**（`metadata_task.state`：done/missing/suspended_network/…）、**链路状态**（`mode`、`check_result`、`expires_at`） |
| 红线 | **直链 URL 视同凭据（BR-R5）** → API/页面**不吐** `strm_link.url` 原文，只给模式与是否已回写；页面不打印完整直链 |
| 验收 | 搜"扬名立万"返回条目 + 可播地址 + 元数据状态 + 链路状态；响应体中不含完整 CDN 直链 |
| 依赖 | 依赖 W-1 的页面骨架（同一页两个区块，可合并提交） |
| 风险 | 低（注意 URL 脱敏口径） |

#### W-3 失效比例可见 + 阈值告警（BR-5.4）

| 字段 | 内容 |
|---|---|
| 目标 | 聚合"直链有效 / 直链失效 / 资源删除 / 未知"**比例**与条目列表；比例超阈值落 critical 告警状态 |
| 改动面 | ① store：`CountStrmLinksByCheckResult`、`ListStrmLinksByCheckResult(result, limit)`；② `GET /api/v1/library/health` → 计数 + 比例 + 条目列表；③ `internal/patrol` 每轮算比例 → 超阈值走 `health.Manager.Raise(dedupe_key="library:invalid_ratio", level=critical)`（沿用 BR-8 同一套 `alert_state` 落库口径；**U-7 告警渠道未拍板前只落状态不发通知**）；④ 配置 `playback.invalid_alert_ratio`（默认 0.01）+ `playback.invalid_alert_enabled`；⑤ `/library` 页加"链路健康"区块 |
| 验收 | 线上已有 1 条降级 + 1 条失效样本 → 比例与列表正确；人工把一条 `check_result` 改 `link_invalid` → 比例变化且 `alert_state` 落 critical（去重不重复告警） |
| 依赖 | W-1（同一页面） |
| 风险 | 中——阈值初值 1% 需用户拍板（U 系列既有悬空项），实现先给可配置默认值 |

### B 组 · 播放链路收尾

#### W-4 入库后触发 Emby 库刷新（br-05 §6.1）

| 字段 | 内容 |
|---|---|
| 目标 | `.strm` 写入成功后调用 `POST /Library/Refresh`，让 Emby 及时发现新条目（失败只记降级，不改条目状态） |
| 改动面 | 新增 Emby 客户端小工具（复用 `internal/guard/emby.go` 的 Emby HTTP 访问方式，或抽 `internal/embyclient`）；在 `library.Index` 成功后按 `emby.library_refresh`（配置项已存在，代码未用）触发；节流：批量入库时合并为一次刷新 |
| 验收 | 真机入库一条 → Emby `/Items` 能查到该条目（当前靠 Emby 定时扫库）；刷新调用失败只留日志/降级标记 |
| 依赖 | 需一次**允许写入**的实测窗口确认响应码与耗时（br-08 文档记为"已知未调用"） |
| 风险 | 中——写操作，只在服务器实测窗口内做 |

#### W-5 play_base_url 按请求 Host 派生（§5 遗留）

| 字段 | 内容 |
|---|---|
| 目标 | 局域网客户端的 302 不再指向公网地址（当前硬编码公网 `http://103.39.66.167:60725`） |
| 改动面 | `internal/server/emby_play.go`：Location 由静态 `cfg.PlayBaseURL()` 改为**按请求 Host 派生**（`X-Forwarded-Host` 优先 → `r.Host` → 兜底配置值）；scheme 判定（公网入口 http、需 TLS 时 https） |
| 口径 | `.strm` 内 redirect 模式内容是**入库时写死**的公网换链地址，本次不改写存量 `.strm`（改写属批量动作，单独评估）；入口层发出的 302 Location 才是客户端实际跟随的地址 |
| 验收 | 局域网客户端（Host=内网 IP）→ 302 Location 指向内网入口；公网客户端 → 仍指公网；两条均可起播 |
| 依赖 | W-7（要在局域网实机验） |
| 风险 | 中——派生逻辑与 NAT/反代多层场景相关，需 LAN + WAN 各验一次 |

#### W-6 降级条目自动恢复（§4.3 / §13 遗留）

| 字段 | 内容 |
|---|---|
| 目标 | 现在"降级/失效"是终态（`library.CanTransition` 不允许回滚）；续签成功后应能回到"已入库" |
| 改动面 | `internal/library/state.go`：放开 `降级 → 已入库`（仅当 `failure_kind=link_invalid` 且续签成功）；`resource_deleted` **保持终态**（不可续期）；`Renew/Refresh` 成功后回写状态与 `check_result=ok` |
| 验收 | 把线上降级条目重签 → 状态回到"已入库"、`check=ok`、`.strm` 可播（补 BR-4.1 遗留项） |
| 依赖 | 无（状态机 + 巡检） |
| 风险 | 低——但要确认不会与"失效即终态"语义打架 |

### C 组 · 真机收口

| 编号 | 工作项 | 做法 | 验收 | 阻塞 |
|---|---|---|---|---|
| W-7 | V-1 完整口径（局域网端） | 局域网客户端（SenPlayer/Infuse）连内网入口 `http://<LAN_IP>:8080/emby`，起播 + 拖动 + 抓 302 Location 原样 | 内外网均起播、可拖动、不经中枢代理、不触发转码 | 需在局域网内实测（当前只验了公网端） |
| W-8 | M-7 剩余子项 | 内网读取 MP 插件清单、Emby 插件目录，确认"现状 `.strm` 由谁生成、神医助手是否涉续期" | 明确结论并回填 br-05 §3.3 与 M-7 | 需内网访问；神医助手子项已确认"未安装"（不适用） |
| W-9 | V-2 Emby 凭据链回归 | 用现有可用 key 调 `/System/Info/Public`、`/Items`、`/Sessions`、`POST /Library/Refresh` | 4 种传法均 200，ServerId 与实例一致 | `/Library/Refresh` 是写操作（并入 W-4 窗口） |

### D 组 · 文档口径对齐（低成本，先做）

| 编号 | 缺口 | 修法 |
|---|---|---|
| W-10 | br-05 文档头状态仍写"🟨 需重议（V-1 不成立…待用户选 302 换链方案）" | 改为"已定 + 已落地（302 换链 + UA 学习回写，xibei16g 实测通过）"，并更新"未决问题"清单（M-6 ✅、M-8 ✅、V-2 ✅、M-7 部分） |
| W-11 | `docs/todo.md` BR-5 段开头的现状描述过期（"linkprovider 只有 FakeProvider"、"服务器上还没有 Emby"） | 改为现状实况，并把剩余待办指向本计划 |
| W-12 | `docs/tech/README.md` 看板 BR-5 依赖列仍写"V-1 / V-2 / M-6~M-8 待实测" | 更新为"已实测（2026-12-27~30）" + 剩余缺口 |

---

## 2. 分阶段实施计划

| 阶段 | 工作项 | 产出 | 验证 | 部署 |
|---|---|---|---|---|
| **P0** 文档对齐 | W-10 / W-11 / W-12 | 文档三处修正 + 本计划入库 | 自查链接与口径一致 | 不部署（纯文档） |
| **P1** 只读视图与搜索 | W-1 / W-2（+ W-3 的统计部分） | `/library` 页 + `/api/v1/library/overview` + `/api/v1/library/search` | 单测（store 聚合、API 输出、SSR 渲染、无完整直链泄露断言）+ `go build/vet/test ./...` + `pandanexus verify` 新增断言 | 干净 HEAD 构建 → xibei16g → `/healthz`、`/api/v1/health`、页面/API 实测 |
| **P2** 失效可见与告警 | W-3 | 比例聚合 + `/api/v1/library/health` + `alert_state` critical | 人工构造失效样本 → 比例与告警状态正确（去重不重复） | 同上 |
| **P3** Emby 库刷新接线 | W-4 + W-9（写入窗口） | 入库自动触发 `POST /Library/Refresh` | 真机入库一条 → Emby `/Items` 可见 | 需写入窗口，单独一轮 |
| **P4** 遗留收口 | W-5 / W-6 | Host 派生 302 + 降级自动恢复 | LAN + WAN 各一次起播；重签后状态回"已入库" | 与 W-7 合并验 |
| **P5** 真机收口与全量证据 | W-7 / W-8 + BR-A5/BR-A9 统计 | 内网客户端起播证据、M-7 结论、比例统计报告 | 降级演练样本统计 + 报告落 `report` 表 | 与 P4 合并 |

**每阶段通用动作**：
1. `go build ./... && go vet ./... && go test -count=1 ./...` 全过；
2. `pandanexus verify` 断言数只增不减（当前文档记 110 项全 PASS）；
3. 提交（提交信息带 `feat(br-5):` / `docs(br-5):` 前缀）；
4. **部署**（项目铁律，见 [deploy/README.md](../../deploy/README.md)）：`git archive HEAD` 干净检出 → `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build` → `scp` 成 `.new` → 原子替换 → `systemctl restart pandanexus`（网关同步换二进制）→ `/healthz`、`/api/v1/health`、页面与 API 实测；
5. 在 `docs/todo.md` 记录部署版本（commit / 日期 / 验证结果）。

---

## 3. 通用执行纪律（红线）

- **不得打包工作区未提交 WIP**：部署必须用 `git archive HEAD` 的干净内容（BR-3 回滚三件已随 `38ad061` 提交）。
- **CLI 需 `sudo -u pandanexus`**：否则 `/opt/pandanexus/data/{raw,derived}/` 当天文件会写成 root 属主，巡检轮报 permission denied。
- **115 调用纪律**：新增任何取链/探测都走 `internal/ratelimit`（单并发 + 间隔 + 抖动 + 指数退避），禁止全库高频 HEAD（BR-R1）。
- **凭据不落明文**：直链/密钥视同凭据（BR-R5），页面与 API 一律脱敏；文档不贴完整直链。
- **不变量不碰**：INV-1 不刮削、INV-2 禁转码、INV-4 不连 Emby 原生端口 —— BR-5 的改动不得让 Emby 刮削或转码开关被打开。
- **入口层不代理 115 流量**：302 Location 原样透传、不缓冲（BR-5 §1 / BR-10 §1）。

## 4. 风险与待拍板（2026-12-31 已收口）

| 项 | 原说明 | 当前状态 |
|---|---|---|
| 失效比例告警阈值 | 初值 1% 悬空（U 系列） | ✅ 已定（2026-12-30）：`playback.invalid_alert_ratio=0.01`，线上基线 182 条全 ok 复核保持，样本变大后再调 |
| 告警通知渠道 | U-7 未拍板（飞书/微信） | ⏸ 挂起（U-7）：用户 2026-12-30 定先搁置，保持 `enabled: false`，告警暂只落库与页面可见（AstrBot 适配器已实现） |
| `POST /Library/Refresh` | 写操作，未在真机调过 | ✅ 已落地并真机验证（W-4，2026-12-30）：入库后自动触发 + 300s 节流，失败只降级不改条目状态 |
| V-1 局域网端 | 需真实客户端 + 局域网地址 | ⛔ 关闭（2026-12-30 用户定）：当前阶段只公网 xibei16g 部署，局域网端起播不再作为验收项（公网端 SenPlayer 已验） |
| M-7 | 需内网读取 MP/Emby 插件清单 | ⛔ 关闭（2026-12-30 用户定）：Emby 未安装神医助手，子项不再追踪；内网采集并入 U-2（挂起） |
| 降级自动恢复语义 | 与“失效即终态”边界 | ✅ 已定并实现：仅 `link_invalid` 降级可自动恢复（W-6 `CanRecover`）或直接重入库（#6 `CanIndex`）；`resource_deleted` 失效仍终态不回滚 |

> 本表所列均已闭合或转挂起，**BR-5 当前无待拍板风险项**；挂起项统一追踪在 `/Users/panyuwen/.t3/projects/pandanexus/docs/todo.md` G 区。
