# BR-5 播放证据产出（BR-A5 / BR-A9 比例统计与归因）

> 对应 BR-5 待办 #3（`docs/tech/br-05-library-playback.md` §12 验收口径、§16 未闭合项 3）。
> 代码：`internal/playbackdrill/`、`internal/store/playback_drill.go`、`internal/report/report.go`（`Round.Summary` 可选字段）、`cmd/pandanexus/playback_drill.go`。

## 1. 目标

把「单条演练证据」升级为可复用的比例证据产出能力：

- **基线扫描**（`baseline-scan`）：对已入库集合逐条探测 `.strm` 链路有效性，记录每条结果、归因分类（`ok` / `link_invalid` / `resource_deleted` / `unknown`）与元数据文件齐全性（`.strm` / `.nfo`）。
- **降级演练统计**（`degrade-drill`）：操作者先手工停中枢业务进程（保留入口网关 + Emby），工具只经统一入口 `/emby` 路径发起播放探测，统计成功数与**可播比例（成功数 / 已入库总数，门槛 ≥99%）**，并对失败条目归因（`link_invalid` / `resource_deleted` / `entry` / `emby` / `transcode` / `unknown`）。
- **报告落库**：复用 `internal/report`（BR-11 口径）把比例统计与归因写成 `report` 表一条记录，raw（逐条明细）/ derived（结构化摘要）归档。

## 2. 不变量与约束

- **限速（BR-R1）**：所有外部请求（基线探测、入口请求、Emby 条目列表、CDN 探测）都经 `internal/ratelimit`：单并发 + 最小间隔 + 抖动 + 指数退避；参数取 `config.Patrol`（`NewLimiter` 同口径映射），缺省退回 `ratelimit.DefaultConfig()`（0.8s~1.2s/次，失败 20s 起步、上限 10min）。禁止全库高频。
- **凭据不进报告（BR-R5）**：115 直链视同凭据。探测结果只保留状态码 / 内容类型 / Range 结果 / 脱敏 Location；入口 `Location` 只在进程内用于下一步探测，不写入 `report`、`summary_json`、`raw`、`detail` 或日志；网络错误原文（可能含 URL/api_key 查询串）也不落报告。
- **只读、不停服务**：基线扫描不改写 `strm_link.check_result` / `media_item.state`；本工具不停止、不重启任何服务（停中枢由操作者手工执行，命令启动时会提示）；不碰 Emby 刮削/转码开关。
- **报告幂等**：报告 id 固定（`baseline-<UTC 20060102T150405>` / `drill-<...>`，可用 `Options.RunID` 固定）。同 id 已存在时跳过 `AppendRound`，不产生重复 report 行或重复 raw 行（`store.ReportExists`）。
- **分母口径（§12）**：可播比例 = 成功数 / 已入库总数；抽样时仍用已入库总数作分母（保守口径），同时在 `ratio.sample_ratio` 给出样本内比例并标 `sampled_only=true`。

## 3. 归因分类

| 分类 | 含义 | 判定 |
|---|---|---|
| `ok` | 可拉流 | 探测 `Playable()`（200/206 且非 html/json）；或入口 `/emby` 直出媒体 |
| `link_invalid` | 直链过期/签名失效 | 401 / 403（复用 `strm.ClassifyFailure`） |
| `resource_deleted` | 资源被删除 | 404 / 410 |
| `entry` | 入口/网关/换链端点问题 | 入口网络错误、`/play` 换链失败、网关回退已停中枢的 502（body 含「中枢不可用」）、重定向到 Emby 内部路径 |
| `emby` | Emby 侧问题 | Emby 未收录条目、Emby 返回 401/403/404/5xx、返回 HTML/JSON 错误页 |
| `transcode` | 转码设置导致 | Emby 返回 HLS 播放列表（`mpegurl`）等非原始媒体内容 |
| `unknown` | 未归类 | 基线：网络/超时/其他状态；演练：缺 `strm_rel_path`、其他未归类响应 |

降级演练的路径判定（`DegradeDrill`）：

1. 经入口 `GET {entry}/emby/Items?api_key=…&Fields=Path&Recursive=true&IncludeItemTypes=Movie,Episode` 拉一次 Emby 清单，按 `emby.media_mount`（默认 `/media`）把 `Path` 映射为 `strm_rel_path` → Emby item id；清单请求失败直接报错（演练前提不成立），条目未收录归因 `emby`。
2. 逐条经入口请求 `GET {entry}/emby/Videos/{id}/stream?static=true&MediaSourceId={id}`（Range `bytes=0-1023`，UA 用 `strm_link.player_ua` 或 `playback.default_ua`，**不跟随重定向**）。
3. 入口 302 → `/play/<pickcode>`：再请求 `/play/<pickcode>`（不跟随）；其 302 → CDN 时对 CDN 地址做只读 Range 探测（跟随重定向，复用 `probe.ProbeURL`）分类；`/play` 非 302 失败归因 `entry`。
4. 入口 302 直接指向 CDN：直接探测 CDN 分类；指向 `/emby` 内部路径归因 `emby`。
5. 入口直接返回：200/206 媒体 → `ok`；`mpegurl` → `transcode`；HTML/JSON → `emby`；401/403/404 → `emby`；502 且 body 含「中枢不可用」→ `entry`；其他 5xx → `emby`；其他 → `unknown`。

## 4. 报告落库（BR-11 口径）

- `report` 表一条记录：`id` = 证据报告 id，`ok` = 门槛是否达标，`summary_json` 含：
  - `mode`（`baseline` / `degrade_drill`）、`ratio`（`indexed_total` / `sampled` / `success` / `failed` / `success_ratio` / `sample_ratio` / `threshold` / `passed` / `sampled_only` / `counts`）、`attribution`（固定分类计数，零值也出现）、`threshold`、`failed_samples`（最多 10 条：target / attribution / detail，无直链）、`entry`（演练时入口 `/emby` 地址）。
  - 核心字段 `round_id` / `started_at` / `elapsed_ms` / `ok` / `items` / `failed` 由 `report.Service` 生成，调用方不可覆盖（`report.Round.Summary` 合并时显式跳过）。
- raw 层（`reports/raw/<day>.jsonl.gz`）：每条条目一行，`kind` = `baseline_probe` / `drill_play`，`raw` 为脱敏摘要（status / content_type / content_range / accept_ranges / range_ok / masked location）。
- derived 层（`reports/derived/<day>.json`）：摘要 + 前 8 条明细 + 上述结构化字段。
- `report_artifact` 表自动记录 raw / derived 两个归档路径与大小；保留期沿用 BR-11（raw 7 天 / 摘要 90 天）。

## 5. CLI

挂在现有 `pandanexus library` 子命令下（批量动作：无需 `--pickcode`，可 Ctrl-C 中断）：

```bash
# 基线扫描（默认全量；--limit N 抽样按上次检测时间最旧优先）
pandanexus library --config /opt/pandanexus/config.yaml --action baseline-scan [--limit N] [--threshold 0.99] [--run-id ID] [--json]

# 降级演练统计（先手工停中枢，保留 gateway + Emby）
pandanexus library --config /opt/pandanexus/config.yaml --action degrade-drill [--entry http://127.0.0.1:8080] [--limit N] [--threshold 0.99] [--run-id ID] [--json]
```

- `--entry` 缺省用 `server.base_url`（否则 `http://<server.addr>`）；工具自动拼接 `/emby`。
- `--limit`：`0` / `-1` = 已入库全量；`>0` = 按上次检测最旧抽样前 N。
- `--run-id`：固定报告 id，重复执行时幂等跳过落库（输出 `skipped_existing=true`）。
- 未达标时命令返回非 0 退出码（报告仍已落库，输出会打印 report id）；`--json` 时 stdout 只输出 JSON（提示写 stderr）。

## 6. xibei16g 验收步骤（父线程合并部署后）

1. 基线扫描（服务运行中即可，只读）：
   ```bash
   cd /opt/pandanexus && ./pandanexus library --config config.yaml --action baseline-scan --json
   ```
   预期：输出 `ratio.indexed_total` = 已入库总数、`ratio.success_ratio`、`attribution` 计数；`reports/raw/<day>.jsonl.gz` 与 `reports/derived/<day>.json` 生成；`report` 表新增 `baseline-*` 一条；报告中不含 `sign=` / 直链原文。
2. 降级演练（操作者手工停中枢，保留 gateway + Emby）：
   ```bash
   sudo systemctl stop pandanexus
   # 确认入口网关仍在（curl http://127.0.0.1:8080/healthz 或 gateway 进程存活、Emby 可达）
   cd /opt/pandanexus && ./pandanexus library --config config.yaml --action degrade-drill --entry http://127.0.0.1:8080 --json
   sudo systemctl start pandanexus
   ```
   预期：可播比例 `success_ratio ≥ 0.99` 且 `passed=true`（否则 `failed_samples` 给出归因：`entry` / `emby` / `transcode` / `link_invalid` / `resource_deleted`）；`report` 表新增 `drill-*` 一条；`report_artifact` 有 raw/derived 记录；Emby 转码/刮削设置未被改动。
3. 幂等验证：带同一个 `--run-id verify-drill-1 --limit 1` 连续跑两次，第二次输出 `skipped_existing=true`，`report` 表仍只有一条 `verify-drill-1`。

## 7. 测试

`internal/playbackdrill/drill_test.go` 覆盖：

- 比例计算（99/100 达标、98/100 不达标、抽样分母仍为已入库总数、空库、门槛默认值）；
- 归因分类（基线 ok/link_invalid/resource_deleted/unknown；演练 ok/link_invalid/resource_deleted/entry/emby/transcode 全部分支，含 502 网关回退与 Emby 404）；
- 报告落库（report 行 summary_json 含 ratio/attribution/failed_samples/entry；raw/derived 文件生成；直链凭据不出现）；
- 幂等（同报告 id 重跑只落一条 report、raw 不重复；基线不改写 strm_link.check_result）；
- 限速/退避（单并发、最小间隔 100ms、失败退避 200ms→400ms 封顶、失败计数清零路径；`NewLimiter` 与巡检同口径映射）。
