# BR-11 报告、留存与配置快照 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 + 已落地并部署验证（xibei16g，2026-12-31，主干 `ff1cc86`；原始层 gzip 分档与按日/按服务回看、健康摘要导出增强、配置快照真实采集脱敏 + SHA + 差异对比、留存配置化 + 每日清理；功能全闭环、**无剩余代码待办**） |
| 业务需求 | [BR-11 报告、留存与配置快照](../requirements/v2.md#br-11-报告留存与配置快照) |
| 相关议题 | T-5.4 原始与派生分离、T-5.5 日志与可观测、T-4.1 业务数据存储 |
| 前置验证 | 无 |
| 阻塞于 | 依赖 BR-7 与 BR-8 的探测数据结构（已定） |

## 业务约束（不可违反）

- BR-11.1 每次巡检输出报告，保留探测值、耗时、错误详情（原始返回）
- BR-11.2 报告按时间存档，支持按日、按服务回看
- BR-11.3（P1）导出指定时间段健康摘要，用于判断劣化趋势
- BR-11.4（P1）导出中枢与 Emby 关键配置快照，便于比对改动前后
- BR-R6 业务数据与配置格式不绑定实现，迁移时不丢语义
- BR-7.11 历史值可回放（与 BR-7 共享存储模型）

## 技术方案

### 1. 报告结构（BR-11.1）

- 每次巡检轮次 = 一份报告：`report_id`、开始时间、总耗时、包含的检查项（探测 / 告警 / 不变量校验）。
- 每项保留：**探测值、耗时、错误详情、原始返回**（raw 片段，完整可核对）。
- 原始返回与派生结论分两层存（T-5.4、BR-R6）：
  - **raw 层**：原始响应片段（压缩存，按天分片）
  - **derived 层**：摘要/趋势（可由 raw 重算）

### 2. 留存与上限（决策）

- **原始探测值保留 7 天；摘要保留 90 天**；总量设上限（默认 200MB，可配），超限删最旧。
- 存储形式：按天分档（jsonl + gzip），便于按日回看与导出。
- 保留期与上限全部可配置。

### 3. 回看与导出（BR-11.2 / BR-11.3）

- 回看：按日期 + 按服务筛选读取对应天档。
- 导出：指定时间段的健康摘要，**JSON + Markdown** 两种（不绑定实现，BR-R6）。

### 4. 配置快照（BR-11.4，决策）

- 包含：中枢配置、Emby 关键开关（不变量相关）、暴露面清单、分类规则。
- **凭据一律不进快照**（BR-R5）：Cookie、密码、webhook 密钥、会话。
- 代理订阅：只存**脱敏摘要**（节点数、策略组数、规则数），不存完整订阅内容与节点凭据。
- 支持两份快照的差异对比（改动前后）。

### 5. 存储对象

| 对象 | 用途 |
|---|---|
| `report` | 巡检报告主记录 |
| `report_artifact` | 报告原始片段/摘要文件（按天分档） |
| `config_snapshot` | 配置快照（脱敏） |
| `retention_policy` | 保留期与上限配置 |

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 保留期 | 长期保留 / 分档 | **raw 7 天 + 摘要 90 天，总量上限可配** | 用户同意；盒子磁盘有限 |
| 配置快照范围 | 全量含凭据 / 脱敏 | **含配置与规则，凭据一律不进快照；代理订阅只存脱敏摘要** | 用户同意；BR-R5 |
| 导出格式 | 私有格式 / JSON+Markdown | **JSON + Markdown** | BR-R6 不绑定实现 |

## 实现落地（2026-12-31，主干 `ff1cc86`）

- **报告写入（BR-11.1）**：`internal/report`（`AppendRound` 原始层 `raw/<day>.jsonl.gz` + 派生层 `derived/<day>.json` + `report`/`report_artifact` 表）；调用方 = `internal/patrol`（BR-5 巡检）与 `internal/health.ProbeLoop`（BR-7 周期巡检，经 `RoundReporter` 接口注入 `*report.Service`，不反向依赖 server；每轮探测凑齐后落一份轮次，轮次 ID `health-<时间>-<序号>`）。
- **回看与导出（BR-11.2 / 11.3）**：`report.ReadDay(day, service)`（日期校验，缺档 `os.ErrNotExist`）、`report.Export(from, to, format, service)`（json/md，补 rounds / no_signal / 耗时统计，未按服务过滤时附当天 `probe_record` 计数）。入口：`GET /api/v1/reports/day`、`GET /api/v1/reports/export`（withAuth，匿名 401）、`/reports` 页回看表单 + 导出入口、`GET /reports/export`、CLI `pandanexus report --action day|list|export`。
- **配置快照（BR-11.4）**：`internal/report.CollectSnapshot` 真实采集中枢配置、Emby 不变量开关（guard 配置 + 最近 `invariant_check` 观测）、暴露面（`exposure_item`）、分类规则（`organize_rule`）、代理订阅脱敏摘要（`internal/proxy.Summary()`，只存计数）；凭据先在 `Config.Redacted()` 屏蔽再统一 `report.Redact`，`SaveSnapshot` 落库前再做一次兜底。入口：`GET/POST /api/v1/snapshots`、`GET /api/v1/snapshots/{id}`、`GET /api/v1/snapshots/diff?a=&b=`、`/snapshots` 页（列表/创建/对比）、CLI `pandanexus snapshot --action save|list|show|diff|export`。
- **留存与上限**：`report.*` 配置段（`raw_retention_days`=7 / `summary_retention_days`=90 / `max_total_bytes`=200MB，`<=0` 关闭该项，两层都开时 raw 不得大于摘要）；`serve` 启动清一次 + 每 24h 定时清理；`EnforceRetention` 删过期文件并同步删 `report` / `report_artifact` 行，超总量按最旧一天优先删档（同日 raw 先于 derived，删 derived 时删当天 report 主记录），当前策略 upsert 到 `retention_policy`（`name="report"`）。仅 `kind` 口径为 `raw` / `derived`（schema 注释里的 `summary` 为历史写法，以代码为准）。
- **断言**：`verify` BR-11 共 28 条（上报、回看、导出、快照采集脱敏、API 401/登录可用、diff、留存清理与上限）；BR-11 落地时全量 PASS=210 FAIL=0，当前 HEAD 全量 PASS=221 FAIL=0。

## 未决问题

- [x] ~~盒子磁盘实际容量~~ **已关闭（2026-12-31，用户确认）**：盒子磁盘 **128G**（M-10；可用空间留待迁盒子时一测，不影响结论——报告数据合计 <3MB/周，200MB 上限占 128G 的 0.16%）
- [x] ~~200MB 上限是否合适~~ **已实测关闭（2026-12-31，xibei16g）**：`data/raw` 12-28 24KB/96 条、12-29 32KB/136 条、12-30 35.9KB/656 条（含 health 轮次）；实时增速 150s +498B/+8 条 ≈ 0.29MB/天（7 天 raw ≈ 2–2.5MB）；`derived` 按天 <1KB（90 天 <1MB）；`report` 表 ≈1440+ 轮/天、90 天 ≈13–15 万行（全库 DB 6.6MB）。默认 200MB（`report.max_total_bytes`）余量 >5×，**保持 200MB 不改**（上限仅作安全阀）

## 风险

- 原始样本量增长会吃满盒子磁盘（**已缓解**：上限 + 自动清理已落地，raw 7d / 摘要 90d / 200MB 可配）
- 快照脱敏不彻底会泄漏凭据（**已缓解**：脱敏在写入前统一做——`Config.Redacted()` → `report.Redact` → `SaveSnapshot` 兜底，不靠调用方自律）
