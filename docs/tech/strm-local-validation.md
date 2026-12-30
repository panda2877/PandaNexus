# STRM 方案本地验证计划（v0.1）

| 项 | 内容 |
|---|---|
| 日期 | 2026-12-25 |
| 状态 | **进行中**：阶段 0–2 已完成，阶段 3 待开始 |
| 相关 | [BR-05 媒体库与播放](br-05-library-playback.md)、[整体架构](architecture.md)、[待办总表](../todo.md) |
| 边界 | 本阶段只在本机（Mac）跑，**不登盒子、不接 115/夸克真账号**；部署前不碰现网 |

## 0. 为什么要先本地验证

BR-5 定下「直链写入 `.strm` + 双地址单库」的方案，但其中有几条假设只能在有真实 115 直链、真实 Emby 实例时才能成立（V-1 / M-6 / M-7）。本地先把**不依赖外部账号**的部分做扎实，把可替换的边界（取链、渲染、写盘、入库）用接口切开，等真凭据到位只换适配器，不重写主干。

## 1. 阶段划分

| 阶段 | 内容 | 完成判据 | 状态 |
|---|---|---|---|
| P0 | 工程骨架：Go 模块、CLI 入口、SQLite schema（`media_item` / `strm_link` / `library_index_task`） | `go test ./...` 通过；`pandanexus store migrate` 建表成功且幂等 | ✅ 完成 |
| P1 | `.strm` 渲染与原子写入：路径规范、内容规范、幂等判定、失败分类 | 单测覆盖路径/内容/覆盖/越界/哈希/失败分类；CLI `strm path` + `strm write` 冒烟通过 | ✅ 完成 |
| P2 | 取链与续期主干（假适配器）：`linkprovider.Provider` 接口 + 假 115 取链器（桩）、失效判定、续期两分支、状态机、`library_index_task` 幂等键 | 用假 URL 走完「待识别 → 已识别 → 已整理 → 已刮削 → 已入库」，覆盖 url 不变 / 变 / 失效三种情形；`pandanexus demo run` 本地跑通 | ✅ 完成（真 115 取链仍为假适配器桩，接真实现留 P4） |
| P3 | 整理与刮削的桩：命名规范化、分类落目录、NFO 模板（TMDB 数据用本地假数据） | 给定假条目能产出规范路径 + 最小 NFO；未识别进 `未识别/`。P2 里 `已识别 → 已整理 → 已刮削` 由演示代码显式推进，P3 补自动产出 | ✅ 完成（本地桩：`demo p3` 跑通整理 + NFO/图片落地 + 出网挂起恢复） |
| P4 | 真链路小样本（需凭据后才做）：真 115 取链适配器（替换 P2 的假适配器桩）+ 真 115 直链 + 真实 Emby 起播 | V-1 判据：内外网起播、Range 拖动、302 Location 为原始直链、不经中枢；M-6 实测后确定 `--renew-policy` 默认分支 | ✅ **已实测（2026-12-27 ~ 12-30，xibei16g）**：真 115 取链（`internal/linkprovider/p115.go`）、真实 Emby 起播（SenPlayer 公网端 B-3.3）、Range 206、302 原样、M-6 结论与 `--renew-policy` 分支均落地；**仅剩局域网端真实客户端起播待验** |
| P4a | 探测工具链（`pandanexus probe url|strm|emby` + `internal/fakecdn` 假 CDN）：脱敏 URL 形态、Range 拉流、过期 403、UA/Cookie 对照、Emby 302 链路判定 | `go test ./...` 全过；假 CDN 自检跑通；待服务器恢复后按 [strm-verify-runbook.md](strm-verify-runbook.md) 做真链路实测 | ✅ 工具就绪；**真环境实测已完成**（2026-12-27 M-6 结论见 [br-05-library-playback.md](br-05-library-playback.md) §2.3，演练记录见 §13；`pandanexus probe` 与 `library --action check` 仍作为日常巡检工具） |

## 2. 阶段 0–1 已落地的代码

| 路径 | 作用 |
|---|---|
| `go.mod` | 模块名 `pandanexus`，Go 1.27.5，唯一第三方依赖 `modernc.org/sqlite`（纯 Go，无 CGO） |
| `cmd/pandanexus/main.go` | CLI：`version` / `strm path` / `strm write` / `store migrate` |
| `internal/strm/strm.go` | 命名规则 `MovieRelPath` / `SeriesEpisodeRelPath`、内容渲染 `Render`、原子写 `WriteAtomic`、哈希 `URLHash`、失败分类 `ClassifyFailure` |
| `internal/strm/strm_test.go` | 路径/内容/幂等/越界/哈希/失败分类测试 |
| `internal/store/schema.sql` | 三张表 + 唯一索引（`strm_rel_path`、`p115_file_id`、`strm_link.media_item_id`、`library_index_task.idem_key`） |
| `internal/store/store.go` | `Open` / `Migrate` / `InsertMediaItem` / `GetMediaItem` / `UpsertStrmLink` / `GetStrmLink` |
| `internal/store/store_test.go` | 迁移幂等、条目读回、直链同 hash 幂等 / 新 hash 更新、唯一约束 |

### 阶段 P3 已落地的代码（本地桩）

| 路径 | 作用 |
|---|---|
| `internal/organize/parse.go` | 文件名解析 `ParseName`：片名/年份/季号/集号/质量/类型（movie/series）；非媒体后缀拒识 |
| `internal/organize/rules.go` | 分类规则 `RuleSet` / `Condition` / `Classify` / `LoadRules`（JSON 文件可配置）/ `CompareCategories` 规则声明 vs 实际产出对照；缺省 `DefaultRules()` 为示例口径待校准 |
| `internal/organize/service.go` | `Service.Organize`：`pending→parsing→matching→moving→done/unmatched/failed`；`Mover` 接口 + `LocalMover`；幂等（同源 done 任务 / 目标已存在 → skipped 不覆盖）；未识别进 `未识别/` + `unmatched_item` |
| `internal/metadata/nfo.go` | `MovieNFO` / `TVShowNFO` / `EpisodeNFO`（合法 XML）；`ApplyLocks` 字段级锁定（title/original_title/overview/year/genres） |
| `internal/metadata/writer.go` | `WriteDir` 本地原子落地（临时文件+rename，同内容不重写）；电影 movie.nfo/poster.jpg/fanart.jpg；剧集 tvshow.nfo/poster.jpg/fanart.jpg/seasonNN-poster.jpg/SxxEyy.nfo；空标题返回 `ErrEmptyCard` 绝不写空元数据 |
| `internal/metadata/scraper.go` | `Scraper` 接口 + `FakeScraper`（假 TMDB，可注入 `ErrNetwork`）；`fetchCard` zh-CN 优先、缺字段回退 en-US（`mergeCard` 不覆盖中文已有字段/图片） |
| `internal/metadata/service.go` | `Service.Scrape` / `Resume`：出网不可达 → 挂起整个队列 + 只告警一次 + 入队，恢复自动续跑；未命中/失败写 `metadata_missing` 且也推进 `已刮削`；`scrape_stat` 记命中与耗时 |
| `internal/store/p3.go` + schema 追加 | `organize_task` / `unmatched_item` / `metadata_task` / `metadata_locked_field` / `metadata_missing` / `scrape_stat` 及读写方法；`UpdateMediaItemMeta` |
| `cmd/pandanexus/demo_p3.go` | `pandanexus demo p3 [--db] [--root]`：离线假数据跑通整理（电影/剧集/未识别/幂等/规则对照）+ 刮削落地 + 挂起恢复 |

P3 阶段简化说明：分类规则走 JSON 配置文件（`organize.LoadRules`）或 `DefaultRules()`，未落 `organize_rule` 表（后续需要界面编辑规则时再入库）；真实 TMDB 搜索/图片下载与真 115 同盘 move 仍留 P4。

已固定的行为（后续不许悄悄改）：

- `.strm` 内容 = 单行原始 URL + `\n`，**不写 CRLF、不加 `#EXTINF`、不加 BOM、不做 URL 改写**。
- `Render` 拒绝：空、多行、含空白、带 `#EXTINF` 头、`file://`、含 `cookie`/`UID=` 等凭据参数的 URL。
- `WriteAtomic` 拒绝越界与非法后缀（只接受 `.strm`），先写同目录临时文件再 `rename`；内容未变返回 `changed=false`（幂等）。
- 失败分类：401/403 → `link_invalid`；404/410 → `resource_deleted`；其余（含 5xx/超时）→ `unknown`，**不自动改条目状态**。

### 2.1 阶段 2 新增（取链与续期主干，假适配器）

| 路径 | 作用 |
|---|---|
| `internal/linkprovider/linkprovider.go` | 取链适配器接口 `Provider`：`Fetch(ctx context.Context, fileID string) (url string, expireAt time.Time, err error)`；`FetchError{Status int, Body string, Timeout bool}`；`ClassifyError(err error) string` 复用 `strm.ClassifyFailure`；假实现 `FakeProvider`（`NewFake(FakeScript)` / `SetFile(fileID, FakeScript)` / `Calls(fileID)`），`FakeScript{URL, ExpireAt, Status, Body, Timeout}` 可配固定 URL、带 expire、401/403/404/410/5xx/超时 |
| `internal/linkprovider/linkprovider_test.go` | 假适配器各剧本与失败分类表驱动测试 |
| `internal/library/state.go` | 状态常量（`待识别`/`已识别`/`已整理`/`已刮削`/`已入库`/`降级`/`失效`）、`CanTransition(from, to)` 单向状态机、`StateForFailure(kind)`、续期策略 `RenewPolicy`（`expire` / `on_invalid`，`ParseRenewPolicy`，配置项 `--renew-policy`，默认 `expire`）、`RenewDue(policy, expiresAt, now, skew)`、`DefaultRenewSkew = 10m` |
| `internal/library/service.go` | `Service`：`NewService(st, provider, Config{Root, RenewPolicy, RenewSkew, Now})`；`Index(ctx, itemID, organizeTaskID)`（取链→`strm.WriteAtomic`→`UpsertStrmLink`→已入库→任务 done）；`Renew(ctx, itemID)` 定时续期分支；`Refresh(ctx, itemID)` 失效时重取分支；`RecordFailure` 只记录失败种类不改状态；`Degrade` 显式迁移（link_invalid→降级、resource_deleted→失效、unknown 不迁移）；`Advance(ctx, itemID, to)` 单向推进 |
| `internal/library/library_test.go` | 续期两分支、URL 不变幂等、URL 变化覆盖并记 `renewed_at`、状态机非法回退被拒、失效分类不改条目状态、幂等键重复写入不新增行 |
| `cmd/pandanexus/demo.go` | `pandanexus demo run [--db FILE] [--root DIR] [--renew-policy expire|on_invalid]`：假取链器把假条目从「待识别」推到「已入库」，覆盖 URL 不变 / URL 变化 / 403 失效转降级且不删 `.strm` 三种情形，`.strm` 写临时目录 |
| `internal/store/store.go` 增补 | `UpdateMediaItemState`、`UpsertStrmLink`（同 hash 幂等、换链记 `renewed_at`）、`UpdateStrmLinkCheck`、`IndexTaskIdemKey(mediaItemID, organizeTaskID)` 返回 `<media_item_id>:<组织任务id>`、`UpsertLibraryIndexTask` / `GetLibraryIndexTaskByIdem` / `CountLibraryIndexTasks` |
| `cmd/pandanexus/main.go` | 挂入 `demo` 子命令与 usage |

P2 续期策略取舍（配置项 `--renew-policy` / `library.Config.RenewPolicy`）：

| 策略值 | 适用直链 | 行为 |
|---|---|---|
| `expire`（默认） | 有 `expire` 的直链 | `Renew` 在 `now >= expires_at - 10m` 时重取并改写 `.strm`（`strm.WriteAtomic` 幂等）；无 expire 时 `Renew` 跳过，只在失效时由 `Refresh` 重取 |
| `on_invalid` | 无 `expire`（空）的直链 | `Renew` 永不按时间续期；只有 `Refresh`（检测到失效）才重取并改写 `.strm` |

两个分支都保留，等 M-6 实测后只调默认值，不删代码。真实 115 取链（Cookie 接口）因缺 M-2 凭据目前仅为假适配器**桩**（`linkprovider.FakeProvider`），真实现留 P4 替换 `Provider`。

## 3. 阶段 2 的设计约束（已落地，见 §2.1）

- 取链器走接口（`LinkProvider.Fetch(ctx, fileID) (url string, expireAt time.Time, err error)`），本地用假实现，真实现等 M-2（115 Cookie 接口清单）。
- 续期分支用 M-6 的实测结论驱动：直链有 `expire` → 中枢定时续期 + 改写 `.strm`；无 expire → 只在失效时重取。**在 M-6 有结论前，代码里保留两个分支，靠配置切换，不删任一分支。**
- `library_index_task.idem_key` 幂等键：`<media_item_id>:<组织任务id>`，重复触发只更新同一行。
- 状态机只允许单向推进（`待识别 → 已识别 → 已整理 → 已刮削 → 已入库`），`已入库` 之后只允许转 `降级` / `失效`，不允许回退到中间态。

## 4. 本地环境事实（记录一次）

- Go 不在 `/usr/local` 也不在 Homebrew（brew 安装超时），装在 `~/.local/go`（go1.27.5 darwin/arm64）。
- 模块代理必须用 `GOPROXY=https://goproxy.cn,direct`（`proxy.golang.org` 直连超时）。
- 运行测试：`export PATH="$HOME/.local/go/bin:$PATH" && export GOPROXY=https://goproxy.cn,direct && go test ./...`。
