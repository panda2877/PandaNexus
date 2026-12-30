# BR-3 整理与分类 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定；核心+适配器已落地（2026-12-28）；U-6 分类规则/权重/解析改造已落地（2026-12-30） |
| 业务需求 | [BR-3 整理与分类](../requirements/v2.md#br-3-整理与分类) |
| 相关议题 | T-4.4 分类规则迁移、T-2.4 幂等键 |
| 总架构 | [architecture.md](architecture.md)（§4 `media_item` 主干实体） |
| 前置验证 | 无 |
| 阻塞于 | 无（分类规则口径 U-6 已定稿） |

## 业务约束（不可违反）

- BR-3.1 识别待整理目录资源，判定类型与片名（待整理目录递归扫描，最大深度 `max_subdir_depth`，默认 3；真实待整理目录为嵌套结构：`S02/剧名/文件`；空目录不清理（115 无 delete）；移动单文件 + 其附属文件）
- BR-3.2 移动并重命名到规范目录
- BR-3.3 剧集按季归并，识别季号与集号
- BR-3.4 分类沿用现有二级分类策略（kind / 语种 / 国家 / 类型），规则可配置
- BR-3.5 无法识别的进未识别目录并单独标记，不阻塞其余资源
- BR-3.6 分类规则可配置，规则声明与实际产出目录可对比
- BR-R2 幂等：整理重复执行不产生重复结果
- BR-R3 失败落在可见状态

## 技术方案

### 0. 与 BR-4 的分工（决策）

- **BR-3 只做解析与匹配**：文件名解析 → TMDB 查询候选 → 选定时确定 target 路径与命名。
- **BR-4 单独负责刮削与元数据写入**（nfo / 海报 / 简介）与人工修正。
- 两者不重叠写媒体目录；BR-3 只做移动与重命名。

### 1. 触发方式

- **主触发**：BR-2 转存/复制完成时的完成事件。
- **兜底**：定期扫描「待整理目录」（低频，如 10 分钟一次），处理漏掉的事件。
- 扫描与事件都走同一套幂等逻辑，重复触发无副作用。
- 115「待整理目录」的 cid 配置键为 `netdisk.p115_organize_cid`（默认 `"0"` = 115 默认离线目录），与 BR-1 云离线提交 `wp_path_id` 共用这一条单一事实源（上线后可在 /netdisk 页界面选目录写入 `app_setting`，见「目录选择」）。

### 2. 识别与解析（BR-3.1 / BR-3.3）

- 输入：115「待整理目录」下的条目名（文件或目录），父目录参与解析（`S02/剧名/文件` 嵌套结构）
- 文件名解析：片名、年份、季号、集号、质量、语言等
  - 剥离中文季后缀 `第N季`（如 `坑王驾到第4季` → 标题 `坑王驾到`、季号 `4`）
  - `(YYYYMMDD)` 不作为 Year，作为 `air_date` 候选传给匹配（用于 TMDB 分集定位）
  - 保留中文括号序号（如 `天残岭（七）`）；文件名只有序号/日期/季号时用父目录名兜底标题
  - 段子名（季/日期之后的剩余部分，如 `人间正道（四）再遇有缘人`）用于 TMDB 集名匹配
- 匹配：调 TMDB 搜索（复用 BR-4 的查询能力），多候选按标题/年份/外部相关度打分
  - 默认权重：`exact 1.0`、`contains 0.45`、`other 0.2`、`year_match 0.2`、`year_mismatch -0.6`（**仅 movie 生效**，series 不按首播年扣分）；外部 `Score` 封顶 `0.3`
  - `contains 0.45 < threshold 0.5`：单边包含不再自动过阈
  - Kind 双查时加短名闸门：短标题/泛词且无年份/季/集信息时不跨 kind 匹配
  - 剧集集号定位：文件名带 `SxxEyy` 时直接使用；否则按 TMDB 分集 `air_date`（来自 `(YYYYMMDD)`）或 episode name（去空格/全半角归一后与段子名比对）定位
- 父栏目绑定（`organize.series_bindings`）：配置 inbox 子目录/季目录 → TMDB TV ID 与剧名（如 `待整理/S02|S03|S04` → 坑王驾到 TMDB `74747`），命中的文件跳过检索/阈值，直接绑定该剧集并按季/集名/播出日定位集号；未绑定走原流程
- 判定类型：movie / series（`kind`）；剧集解析出 `season` / `episode`
- 未过阈值（或解析不出片名）→ 走未识别分支（BR-3.5）

### 3. 目标路径与命名（BR-3.2，决策：Emby 友好命名）

- 一级：类型目录（`电影` / `电视剧`；`internal/strm` 的 `kindSeries = "电视剧"`）
- 二级：分类规则产出的目录（kind / 语种 / 国家 / 类型），规则来自可配置的规则表；U-6 定稿 10 条规则：
  - 电视剧：`综艺` / `国产剧` / `国漫` / `日番` / `欧美漫` / `欧美剧` / `日韩剧`
  - 电影：`动画电影` / `华语电影` / `外语电影`
  - 未命中任何规则 → `未分类`
- 命名（目录名带 `{tmdbid=xxx}` 后缀，tmdbID=0 时不加；分集/文件名不带）：
  - 电影：`电影/<二级分类>/片名 (年份) {tmdbid=xxx}/片名 (年份) - 1080p.mkv`
  - 电视剧：`电视剧/<二级分类>/剧名 (年份) {tmdbid=xxx}/Season 01/剧名 (年份) - S01E01.mkv`
- 质量段从文件名解析，取不到则不写该段

### 4. 移动（BR-3.2，决策：一并带走附属文件）

- 使用 115 同盘 move（快、不重传）
- **附属文件一并移动**：nfo、字幕、图片等随主文件/目录一起
- 移动前校验目标是否存在同名项（幂等）；已存在 → `skipped` 不覆盖
- 失败记录状态与原错误，可重试

### 5. 未识别与人工介入（BR-3.5，决策：提供入口）

- 未识别资源进 `未识别/` 目录，并写入 `unmatched_item` 记录（原路径、文件名、解析出的候选、失败原因）
- **界面提供**：对未识别条目搜索匹配（输入片名或 **IMDb ID** → 走 TMDB 检索候选 → 选定后重跑整理）
  - 注：刮削数据源仍只有 TMDB（BR-4.1 已去掉 IMDb 作源）；IMDb ID 只作为检索输入键
- 未识别不阻塞其余资源的整理

### 6. 分类规则可配置（BR-3.6，决策）

- 规则表可配置：条件（`kind` / 语种 / 国家 / 类型 / 年份等） → 目标二级目录；条件内字段间 AND、列表内 OR，按顺序首个命中生效
- `kind` 取 `movie` / `series`；`language` 用 TMDB 原始码（`zh`/`cn`/`ja`/`ko`/`en`，粤语 `cn` 并入华语）；`genre` 用 TMDB zh-CN 名（兼容英文 `Animation`）
- U-6 定稿规则（`DefaultRules()`，可用 `organize.rules_file` 覆盖）：
  1. 综艺：`series` + genre 脱口秀/真人秀/综艺/评书 → `综艺`
  2. 动画电影：`movie` + genre 动画/Animation → `动画电影`
  3. 国漫：`series` + genre 动画/Animation + language zh/cn → `国漫`
  4. 日番：`series` + genre 动画/Animation + language ja → `日番`
  5. 欧美漫：`series` + genre 动画/Animation + language en → `欧美漫`
  6. 国产剧：`series` + language zh/cn → `国产剧`
  7. 日韩剧：`series` + language ja/ko → `日韩剧`
  8. 欧美剧：`series` + language en → `欧美剧`
  9. 华语电影：`movie` + language zh/cn → `华语电影`
  10. 外语电影：`movie` → `外语电影`
- 提供「规则声明 vs 实际产出目录」对照视图，可发现规则与实际不符

### 7. 幂等

- 幂等键：源文件 id / 源路径 → 目标路径
- 重复执行：目标已存在 → skipped；未识别记录不重复插入
- 整理任务状态机：`pending → parsing → matching → moving → done / unmatched / failed`

### 8. 存储对象

| 对象 | 用途 |
|---|---|
| `organize_rule` | 分类规则表（条件 → 目标目录） |
| `organize_task` | 整理任务：源路径、目标路径、匹配结果、状态、耗时 |
| `unmatched_item` | 未识别条目：原路径、文件名、候选、原因 |

**与主干实体的挂接（见 [architecture.md](architecture.md) §4）**：

- `organize_task` / `unmatched_item` 都挂接在 `media_item` 上，通过 `media_item.id` 关联（任务与未识别记录都是 `media_item` 的操作记录，不另立条目主键）。
- 本模块推进 `media_item.state`：`待识别 → 已识别`（识别出类型/片名/年份，BR-3.1/3.3）、`已识别 → 已整理`（已移动到规范路径，BR-3.2），与 architecture.md §4 的状态机迁移表一致。
- 「未识别」仍只落 `unmatched_item` 记录（进 `未识别/` 目录并单独标记），**不创建/不阻塞** `media_item` 的状态推进（与 BR-3.5「不阻塞其余资源」同口径）。

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 分类规则口径 | 原样沿用 MoviePilot / 重新校准 | **重新校准，U-6 定稿 10 条规则（2026-12-30）；功能做成可配置** | 用户决定 |
| 一级目录命名 | 剧集 / 电视剧 | **电视剧**（对齐已整理库 `影视/整理/电视剧`） | 用户确认 |
| 匹配权重 | 保守旧值 / U-6 收紧 | **contains 0.45、year_mismatch -0.6 仅 movie、外部 Score 封顶 0.3、Kind 双查配短名闸门** | 防同名/短名误配，避免剧集播出日误扣分 |
| 命名规范 | 自定义 / Emby 友好 | **Emby 友好格式** | 用户决定，Emby 直读无需二次改名 |
| 未识别处理 | 静默跳过 / 提供人工入口 | **进未识别目录 + 界面可搜片名/IMDb ID 匹配后重跑** | 用户决定 |
| 移动范围 | 只移主文件 / 附属一起 | **一并带走附属文件** | 用户决定 |
| BR-3 / BR-4 分工 | 整理时同步刮削 / 分开 | **BR-3 只解析匹配，BR-4 刮削与修正** | 避免两处写媒体目录 |

## 未决问题

- [x] 分类规则的具体口径（U-6 定稿 2026-12-30）—— `Condition.Kind` 已支持，`DefaultRules()` 落 10 条规则，可用 `organize.rules_file` 覆盖
- [ ] 现有二级分类规则配置导出（缺技术信息 3，需连盒子读取）——**导出/导入工具链已落地**（`pandanexus migrate --action rules-export|rules-import`，幂等，真机导出当前 DB 10 条规则）；旧盒子配置读取执行随 U-2 迁移时做
- [x] 匹配阈值与候选打分权重 —— `organize.threshold` 默认 0.5，`organize.weights` 默认 exact 1.0·contains 0.45·other 0.2·year_match 0.2·year_mismatch -0.6（仅 movie 生效），外部 Score 封顶 0.3
- [x] 父栏目绑定 —— `organize.series_bindings`（inbox 子目录/季目录 → TMDB TV ID/剧名等），未绑定走原流程
- [x] `wp_path_id` / 待整理目录映射 —— 已统一为 `netdisk.p115_organize_cid`（BR-1 云离线与 BR-3 待整理目录单一事实源）；云下载/待整理/已整理三槽位由 `/netdisk` 页界面选择（`app_setting`），config 仅兜底

## 落地状态

- ✅ 解析/打分/规则/扫描/移动/未识别/重匹配/幂等：`internal/organize/{parse,rules,rules_store,service,service_ext,episode}.go` + `internal/store/p3.go`（`organize_rule` / `organize_task` / `unmatched_item`）；含中文季/播出日/中文括号序号解析、Kind 规则与短名闸门、集名/air_date 定位、父栏目绑定
- ✅ 待整理目录递归扫描：`P115Lister` 按 `max_subdir_depth`（默认 3，0/-1=仅顶层）DFS 下钻，`Path` 保留相对子路径、`Name` 为 base 文件名；真实待整理目录为嵌套结构（`S02/剧名/文件`），顶层无散媒体文件；移动单文件 + 其附属文件；空目录不清理（115 无 delete）
- ✅ 真实适配器：`internal/organize/tmdb_searcher.go`（TMDB v3 key / v4 bearer、movie+tv 搜索、IMDb `/find`、详情补全、FallbackLang）、`internal/organize/p115_mover.go`（逐级建目录 + `files/move`、附属文件一并、已存在 skipped、嵌套源路径从 `inboxCID` 起步逐段按目录名下钻：`resolveSrcParentCID`）、`internal/organize/p115_lister.go`（按 115 待整理目录 cid 递归列媒体文件）
- ✅ 配置：`internal/config` `organize.{enabled,threshold,rules_file,inbox_dir,scan_interval_sec,max_subdir_depth,weights,series_bindings}`
- ✅ 与 BR-1 对齐：115 待整理目录 cid 统一用 `netdisk.p115_organize_cid`（与 BR-1 云离线提交 `wp_path_id` 共用单一事实源；默认 `"0"`，线上以 `/netdisk` 页选目录写入 `app_setting` 为准）
- ✅ 与 BR-2 对齐：115 请求按 BR-2 口径节流（只读 ≤1 req/s 间隔 1s / 写间隔 3s + 抖动），并共享 `account_cooldown` 持久化冷却阶梯（60s/5m/15m/30m；命中风控经 `OnRateLimit` 升级冷却，冷却中 `Scan` 返回 `ErrOrganizeBlocked`）
- ✅ 与 BR-2 对齐：转存完成事件通过 `transfer.Config.OnCompleted → organize.Service.TriggerScan()` 触发扫描（主触发），10 分钟 `ScanLoop` 仅兜底
- ✅ HTTP API + SSR 整理页（`/organize`）：`internal/server/organize*.go`
- ✅ 演示链路：`pandanexus demo p3`（`cmd/pandanexus/demo_p3.go`）
- ✅ 真机验证（2026-12-30，xibei16g + 真实 115）：181 条待整理全部解析/绑定/移动/刮削完成，落 `电视剧/综艺/坑王驾到 (2016) {tmdbid=74747}/Season 02|03|04`；`files/move`（移动 + 附属文件）真机通过；误整理回滚工具 `pandanexus probe rollback`（`38ad061`）可用
- 不做：115 媒体库根下旧空目录不清理（Emby 不扫无媒体文件的目录，统计读 DB 不读盘）；旧盒子二级分类规则导出（M-5）降级可选并并入 U-2

## 风险

- 分类规则细节遗漏形成长期隐性缺陷（靠可配置 + 对比视图）
- 移动/重命名需可重试、可回滚（move 语义，失败可恢复原位）
- 文件名解析失败率高会导致大量进未识别（靠人工匹配入口兜住）

## 目录选择（LitePan/OpenList 模式，2026-12-28）

> 待整理 / 已整理目录的来源从「手填 config」升级为「/netdisk 页面界面选目录」，对齐 LitePan/OpenList 的凭据纳管 + 界面选目录模式。云下载目录见 [br-01](br-01-resource-discovery.md)。

- **三个目录槽位**（`/netdisk` 页「115 目录选择」区块，SSR + 渐进 JS，无前端框架）：
  1. **云下载目录**：BR-1 云离线提交 `wp_path_id`（键 `netdisk.p115.dir.download`）
  2. **待整理目录**：BR-3 扫描入口 `organize.inbox_dir` + 目录 cid（键 `netdisk.p115.dir.inbox`）
  3. **已整理目录**：BR-3 移动产出的媒体库根（键 `netdisk.p115.dir.library`，新增语义；config 不加字段）
- **持久化**：`app_setting` 表，值为 JSON `{"cid":"…","path":"…"}`；读写 helper 在 `internal/server/p115_dirs_settings.go`
- **兜底顺序**：`app_setting` > config 兜底（`netdisk.p115_organize_cid` / `organize.inbox_dir`，后者保留为目录名语义）；已整理目录取不到则回退「从 115 根解析 targetDir」（行为与旧版一致）
- **目录浏览 API**：`GET /api/v1/netdisk/p115/dirs?parent_cid=<cid>` → `{state, cid, items:[{cid,name,has_children}]}`；复用 `internal/netdisk` 的 `ListDir`，只返回目录条目、按 name 升序；`has_children` 懒加载恒为 true（空目录点进去自然收敛，真实口径待真机校准）；无凭据 / 冷却 / 风控均 HTTP 200 + `state:false`
- **选定目录持久化 API**：`POST /netdisk/p115/dir`（form：`slot=download|inbox|library` + `cid` + `path`）→ 存 `app_setting` → 303 回 `/netdisk?msg=…`
- **节流共享（关键）**：读节流从 `p115_mover.go` 抽为 `internal/organize/p115_pace.go` 的 `Pacer`（读/写最小间隔 + 抖动，语义与原来完全一致）；`P115Mover` 与目录浏览 API **共用同一实例**（server 侧 `internal/server/p115_throttle.go` 的 `p115Pacer()`），否则两个入口各自节流会击穿
- **冷却接线**：`internal/server/p115_throttle.go` 的 `p115InCooldown` / `p115OnRateLimit`（升级 `account_cooldown` 档位 + 凭据标 `rate_limited`），`organize.go` 构造 mover 与目录浏览 API 共用
- **已整理目录接线**：`P115MoverConfig` 新增 `LibraryCID` / `LibraryDir`——非空且 ≠ "0" 时 `Move` 的 targetDir 相对媒体库根逐级 ensureDir（先解析库根）；未配置时行为不变。server 构造 mover 时读 `app_setting: netdisk.p115.dir.library`，`InboxCID` 同样改为 app_setting 优先、config 兜底
- **实现位置**：API/页面 `internal/server/netdisk_dirs.go`；mover `internal/organize/p115_mover.go`（`libraryRootCID` / `ensureDirFrom`）；测试 `internal/organize/p115_mover_library_test.go`、`internal/organize/p115_pace_test.go`、`internal/server/netdisk_dirs_test.go`
