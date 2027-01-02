# BR-7 健康与告警 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 |
| 业务需求 | [BR-7 健康与告警](../requirements/v2.md#br-7-健康与告警) |
| 相关议题 | T-3.8 告警推送、T-5.2 巡检频率、T-5.4 原始与派生分离、T-5.5 日志与可观测、T-2.3 调度 |
| 前置验证 | 无 |
| 阻塞于 | — |

## 业务约束（不可违反）

- BR-7.1 单页展示每个应用单元的存活状态、端口、最近探测时间、最近异常原因
- BR-7.2 区分「服务存活」与「功能可用」
- BR-7.3 中枢内部各环节以任务状态呈现，不靠外部探测推断
- BR-7.4 外部探测与内部任务状态交叉验证，不一致判为异常
- BR-7.5 覆盖静默故障：刮削出口不可达、115 限流信号、直链失效比例、跨盘复制失败、资源卡在待整理
- BR-7.6 三级告警：critical（不变量破坏/播放链路中断）、warning（功能降级）、info（状态变化）
- BR-7.7 critical 恢复正常也通知
- BR-7.8 同一故障恢复前不重复推送
- BR-7.9 推送渠道企业微信或微信机器人，webhook 集中配置
- BR-7.10 推送失败可重试并留痕，推送自身失败可见
- BR-7.11 每条探测留历史值，给出首次失败时间与持续时长
- BR-7.12 采集不到的信号明确标为「无信号源」
- 验收：BR-A6 critical 告警时延 ≤5 分钟；BR-A12 连续 7 天无 critical 告警
- 现状硬约束：巡检必须低频 + 指数退避，不得触发宿主限流（绿联 agent 30 分钟冷却）

## 技术方案

### 1. 通知通道（决策：短期微信/飞书 webhook，预留 agent 转发）

- 通知层做成**适配器**，webhook 集中配置（BR-7.9）：`notifier` 表存 `${kind, endpoint, secret, enabled}`。
- 短期启用：**飞书自定义机器人 webhook** 或 **微信服务号模板消息**（二选一，配置里切）。
- **预留扩展**：`kind = agent` 也走同一接口——错误推给本机或同网段的 agent，由 agent 决策后转发给用户（用户想法；不阻塞当前实现，只要求接口上留位）。
- 推送失败：重试 3 次带退避，失败记 `notify_log`；**推送自身失败要可见**（BR-7.10，在健康页显示「通知通道不可用」）。

#### 已落地：AstrBot 通道（2026-12-30，U-7 的第一个实现）

用户决定：**先不接飞书/微信服务号，改用同服务器上已有的 AstrBot**（4.30.5，容器 `astrbot`，
面板 `127.0.0.1:16185`，已连微信个人号 `weixin_personal_avab` 与 QQ 官方机器人 `default_1906836264`）。

AstrBot 4.30 的 Open API 提供了现成的机器对机器通道：

| 接口 | 用途 |
|---|---|
| `POST /api/im/message` | 投递消息到目标会话（`{"umo","message","type"}`）——**直接走平台发送，不经过 LLM、不耗 token** |
| `GET /api/im/bots` | 列出已连接的 IM 平台 id |
| `POST /api-keys` | 建带 scope 的 Open API Key（本通道只需 `im`） |

中枢侧实现（`internal/health/astrbot.go`）：

- 适配器实现既有 `Notifier` 接口（`Name()` / `Send()`），与 BR-7 的去重、恢复通知、重试留痕完全复用。
- Key 存放两选一：`config.yaml` 的 `notifier.astrbot.api_key`，或**凭据库**（`credential` 表，AES-GCM，
  健康页「绑定 Key」按钮 / `pandanexus notify set-key`）。优先读凭据库。
- `umo` = `<平台名>:<会话ID>`（AstrBot 内部 `MessageSesion.from_str` 的格式），需先在微信里给 bot
  发过一条消息才有该会话。
- 缺 Key 或缺 umo 时**跳过并记日志**，不报错、不静默直投。

配置项：`notifier.astrbot.{enabled, base_url, api_key, umo, timeout_sec}`（见 `deploy/config.example.yaml`）。
CLI：`pandanexus notify test`（发测试消息）/ `pandanexus notify bots`（列平台）/ `pandanexus notify set-key`（写凭据库）。

### 2. 出网管理（2026-12-30 落地，对应需求 BR-7.13，BR-4 配套）

中枢自己管代理节点，不再只当「被动用代理」的一方：

| 能力 | 说明 |
|---|---|
| 控制口 | `internal/proxy` 封装 mihomo external-controller：列组、切节点、订阅 provider、刷新订阅、版本与运行配置 |
| 目标站探活 | **按目标站真实请求判定**（不是测延迟）：延迟好 ≠ 目标站可达（限流、封锁、节点只通部分站点很常见）。502/503/504 视为不通（那是代理到上游失败的网关错误），401/403 视为可达（链路通、只是凭据问题） |
| 换节点自愈 | 出网不可达 → 依次切候选节点再探，直到目标站可达或候选用尽（默认 3 次）。切不动的（订阅自带的说明项不是真节点）自动跳过 |
| 与刮削联动 | BR-4 刮削遇到出网不可达时**先自愈再重试一次**，仍失败才整队挂起（`metadata.Service.SetRecover`） |
| 可观测 | 节点健康与切换记录落 `proxy_node_state` / `proxy_switch_log`；页面 `/proxy`（出网与节点），接口 `/api/v1/proxy/{status,probe,recover,switch,refresh}` |

实测要点（mihomo v1.19.36，xibei16g）：provider 里的订阅节点**不在顶层 `/proxies`**，节点级 delay 接口（`/proxies/{node}/delay`、`/providers/proxies/{p}/proxies/{node}/delay`）都 404 ⇒ 「按节点测延迟」不可行；可用的是 `PUT /proxies/{group}` 把组切到指定节点（URLTest/Fallback 组也能切，204 立即生效）。

真机演练（2026-12-30）：手动切节点 → 探活 200；停掉 mihomo → 刮削第一次传输失败即判出网不可达 → 自愈钩子被调用 → 换节点也失败 → 整队挂起 + 告警一次；恢复 mihomo → 探活 200 → 手动刮削当场自愈续跑（不再等周期）。

### 3. 中枢外部的 watchdog（决策：B）

- 中枢内置巡检 + **frp 公网服务器上的轻量探活**（systemd timer / cron，周期 1–2 分钟）。
- 探活连续 N 次失败（默认 3 次）→ 直接推告警（同一通道），解决「中枢挂了告警一起停」的单点。
- 探活只做健康检查（`/health`）与推送，不做业务操作。

#### 已落地（2026-12-30，落地物 `deploy/watchdog/`）

决策不变（内置巡检 + 外部轻量探活），以下是落地形态：

| 落地物 | 说明 |
|---|---|
| `deploy/watchdog/pandanexus-watchdog.sh` | 探活脚本（POSIX sh + `curl`）：`GET $PROBE_URL`（默认 `http://127.0.0.1:8080/healthz`，校验状态码 200 与响应体含 `ok`）→ 连续失败计数 → 达阈值告警 → 恢复通知 → 留痕；**不做任何业务操作** |
| `deploy/watchdog/pandanexus-watchdog.service` | systemd `Type=oneshot` unit，`EnvironmentFile=-/etc/pandanexus-watchdog.env`，`StateDirectory=pandanexus-watchdog` |
| `deploy/watchdog/pandanexus-watchdog.timer` | timer：`OnBootSec=30s`、`OnUnitActiveSec=60s`（周期 60s，落在 1–2 分钟区间内） |
| `deploy/watchdog/watchdog.env.example` | 配置模板（安装到 `/etc/pandanexus-watchdog.env`，600） |
| `deploy/watchdog/install.sh` | 安装脚本（装脚本/配置/unit，`enable --now` timer；已存在的配置不覆盖） |
| `deploy/watchdog/README.md` | 环境变量全表、状态机行为、演练与排障；`deploy/README.md`「中枢外部 watchdog」节有安装/验证步骤 |

口径与行为：

- **判定**：`FAIL_THRESHOLD`（默认 3）连续失败判定不可用；60s 周期下最坏告警时延 ≈ 3 分钟（满足 BR-A6 ≤5 分钟）。成功一次即清零计数。
- **去重**：状态文件 `state` 记 `STATE=ok|firing`；`firing` 期间不重复推（BR-7.8），只每 10 次失败记一条留痕（含首次失败时间与持续时长，对应 BR-7.11 的本地留痕形态）。
- **恢复**：`firing → ok` 时推恢复通知（BR-7.7，`RECOVER_NOTIFY=1`）。
- **推送通道**：`NOTIFY_CHANNEL=none|astrbot|webhook`。`astrbot` 复用中枢同一格式 `POST {ASTRBOT_BASE_URL}/api/im/message`（`Authorization: Bearer <key>`，体 `{"umo","message","type":"text"}`，直投平台会话、不经 LLM）；`webhook` 发通用 JSON。失败按 `NOTIFY_ATTEMPTS`（默认 3）带间隔重试并记 `ERROR` 日志（BR-7.10）。
- **通道搁置期**：用户 2026-12-30 决定告警通道先搁置（中枢侧 `notifier.astrbot.enabled=false`），因此 watchdog 默认 `NOTIFY_CHANNEL=none`——探活、状态机、告警/恢复均照常，但消息**只记日志不推送**；**缺 `ASTRBOT_API_KEY`/`ASTRBOT_UMO` 或 `WEBHOOK_URL` 时跳过推送只记日志，不报错**。启用推送只改配置、不改脚本。
- **留痕**：`/var/lib/pandanexus-watchdog/watchdog.log`（状态变化一行，ISO UTC 时间戳）+ `journalctl -u pandanexus-watchdog.service`。
- **部署位置**：当前 xibei16g 上中枢只绑 `127.0.0.1:8080`，watchdog 同机安装即可（默认 `PROBE_URL` 直接可用）；脚本本身与主机无关，后续可挪到 frp 公网服务器只改 `PROBE_URL`。同机部署仍共享电源/网络故障域（见「风险」）。
- **与内置巡检的分工**：内置巡检（`internal/health`）管功能可用与静默故障、落库并在健康页可见；外部 watchdog 只管「中枢是否还活着」，独立于中枢进程——中枢整个挂掉时它仍能告警。
- 本落地物**不改 Go 代码**，不依赖中枢的任何接口扩展（只用已存在的 `GET /healthz`）。
- **已上机（2026-12-30，xibei16g 同机）**：`bash deploy/watchdog/install.sh` → 脚本 `/opt/pandanexus/watchdog/pandanexus-watchdog.sh`、配置 `/etc/pandanexus-watchdog.env`（600，`PROBE_URL=http://127.0.0.1:8080/healthz`、`NOTIFY_CHANNEL=none`）、`pandanexus-watchdog.timer` 60s；`list-timers` 正常、`status` = `state=ok fail_count=0`。**故障演练**（临时配置指向死端口，4 轮）：1/3 WARN → 2/3 WARN → 3/3 `ERROR 告警触发` + `notify 跳过：NOTIFY_CHANNEL=none` → 第 4 轮不重复告警，退出码恒 0。

### 4. 探测项与节奏

| 类型 | 内容 | 周期 |
|---|---|---|
| 存活 | 中枢自身、Emby、代理（SOCKS/HTTP 端口） | 60s |
| 功能可用 | TMDB 请求成功、115 Cookie 接口可用、夸克可用、Emby API 可用 | 5 min |
| 深探测 | 直链失效比例统计、失败任务统计、待整理滞留统计 | 10 min |

#### 已落地（2026-12-31）

- **巡检器**：`internal/health/probe_loop.go` 的 `ProbeLoop`（独立于 `Manager`；构造时把 `ProbeSpec` 注册进共享 `health.Manager`，告警复用 `srv.Alerts()`）。每轮只跑到期项，失败按 kind 单独计算指数退避（`backoff_base_sec`=30 起 ×2，封顶 `backoff_max_sec`=600）；`no_signal` 不告警、也不清零退避计数。启动在 `cmd/pandanexus/serve.go`（`cfg.Health.Enabled` 时起 `srv.HealthLoop().Loop(ctx)`）。
- **探测项（14 个，`internal/server/health_units.go` + `internal/server/health_cross.go`）**：alive — `central`（DB ping）、`emby`（TCP）、`proxy`（`cfg.Proxy.URL` host:port TCP）、`mihomo`（`cfg.Proxy.Controller` TCP）；function — `tmdb`（经 `httpclient.Routing` 出网，支持 env `TMDB_API_KEY`）、`p115`（Cookie + `p115.CheckCookie`）、`quark`（凭据存在才探测）、`emby_api`（有 API Key 走 `/System/Info` + `X-Emby-Token`，否则 `/System/Info/Public`）；deep — `invalid_ratio`（`SummarizeStrmLinkHealth` vs `invalid_ratio_threshold`）、`transfer_failed`（失败任务数 vs `failed_task_threshold`）、`organize_backlog`（待整理滞留 vs `organize_stuck_minutes`）、`cross_validate_tmdb`（TMDB 最新探测快照 vs `metadata.Suspended()`，用 `health.CrossValidate` 判矛盾）、`cross_validate_netdisk_115`（`p115` 探测快照 vs 115 内部权威口径）、`cross_validate_quark`（`quark` 探测快照 vs 夸克内部权威口径）。
- **周期与阈值全部可配**：`health.enabled` / `alive_interval_sec` / `function_interval_sec` / `deep_interval_sec` / `backoff_base_sec` / `backoff_max_sec` / `probe_timeout_sec` / `fail_alert_threshold` / `record_retention_days` / `invalid_ratio_threshold` / `failed_task_threshold` / `organize_stuck_minutes`（默认 60 / 300 / 600 / 30 / 600 / 8 / 2 / 30 / 0.01 / 5 / 60；`fail_alert_threshold` = 连续失败达 N 次才 Raise，1=首次失败即告；`record_retention_days <= 0` 表示不清理 `probe_record`）；另 `organize.stuck_threshold_sec`（默认 3600）与 `transfer.crosspan_fail_threshold`（默认 3）供 BR-7.5 静默故障用。示例见 `deploy/config.example.yaml:165-176`。
- **告警去重键**：默认 `probe:<target>`，交叉验证固定 `cross_validate:tmdb_metadata` / `cross_validate:netdisk_115` / `cross_validate:quark`，静默故障固定 `netdisk:115_rate_limited` / `transfer:crosspan_failed` / `organize:inbox_stuck`。
- **应用单元视图（BR-7.1/7.2）**：`/health` 页「应用单元」卡片 + `GET /api/v1/health/units`，每单元给名称、存活、功能、深探测、端口、最近探测时间、最近异常原因、`first_failure_at`/`failure_duration`、无信号标记。
- **BR-7.5 静默故障状态持久化（2026-12-31）**：`internal/store/ext_br7_state.go` 新增 SQLite 表 `br7_state(kind, key, value, updated_at)`（惰性幂等建表，旧库免迁移），落两类状态：① 跨盘复制连续失败计数（`kind=crosspan_fails`，`transfer.NewService` 启动时 `LoadCrossPanFailures` 读回延续，每次失败 `SaveCrossPanFailures`，成功一次 `ResetCrossPanFailures` 清零）；② 待整理条目首次被扫描看到的时间（`kind=inbox_first_seen`，`organize.NewService` 启动时 `ListInboxFirstSeen` 读回延续，新条目 `SetInboxFirstSeen`，条目消失或整理完成 `DeleteInboxFirstSeen` 清理）。重启后计数与首见时间延续不重计；告警语义不变（`health.Alerter` Raise/Resolve、去重键 `transfer:crosspan_failed` / `organize:inbox_stuck`、通道未启用仍落 `alert_state`、`no_signal` 不动）。
- **已知边界**：115 探测依赖真实 Cookie（无凭据时只走 `no_signal` 分支）；BR-7.5 两类状态已持久化（见上条），但若启动加载 DB 失败会记日志并退化为按 0/本轮重新计时。
- **已知边界**：115 探测依赖真实 Cookie（无凭据时只走 `no_signal` 分支）；跨盘失败计数与待整理首次出现时间目前是进程内存态，重启后重计（告警落库恢复语义不受影响）。
- **115 探测行为矩阵（离线证据，2026-12-31，BR-07 剩余待办 #4）**：`internal/server/health_units.go` 的 `p115Probe` 真实语义如下；与「缺配置/凭据标 `no_signal`」口径一致，**未改代码行为**（只有缺凭据才 `no_signal`，有凭据但失效按 `failed` 告警）：

  | 情形 | 结果 | 告警 / 退避 | 备注 |
  |---|---|---|---|
  | Cookie 缺失（凭据库无记录且 `netdisk.p115_cookie` 为空） | `no_signal` | 不告警、不清零退避 | 缺配置/凭据 = 无信号源（BR-7.12） |
  | 有 Cookie 但 115 客户端未初始化 | `no_signal` | 同上 | 无法探测 |
  | Cookie 有效（`check/sso` state=0、code=0、data.user_id 非空） | `ok` | 解除 `probe:p115`、清零退避 | 真机当前唯一跑通的分支 |
  | Cookie 失效（state=1 / code=40101032 等） | `failed` | `probe:p115` warning 告警 | 凭据存在但验活判定失效，属真实信号 |
  | 验活请求失败 / 超时 | `failed` | `probe:p115` warning 告警 | 细节 `115 验活失败：…`（不映射成 `timeout` 枚举） |
  | 响应非 JSON（网关坏页 / 风控拦截页） | `failed` | `probe:p115` warning 告警 | `netdisk.P115.CheckCookie` 现有语义「无法判定，按无效处理但不算错误」，细节 `115 Cookie 无效` |

  - `netdisk:115_rate_limited` 与 `p115` 探测**相互独立**：由 `p115OnRateLimit`（Lister/Mover/目录浏览命中风控特征，`internal/server/p115_throttle.go`）Raise，由 `organize.Service.Scan` 能正常列举待整理目录时 Resolve（`internal/organize/service_ext.go`）；离线 Raise→Resolve→重开闭环见 `internal/server/silent_alerts_test.go` `TestP115RateLimitAlertRaiseResolveClosure`、`internal/organize/silent_alerts_test.go` `TestScanResolves115RateLimitAlert`，`transfer.Service` 侧同键 Raise→Resolve 见 `internal/transfer/silent_alerts_test.go`。
  - 离线回归入口：`internal/server/health_units_test.go` 的 `TestP115ProbeOfflineBehaviorMatrix`（httptest 假 115 `check/sso` 覆盖上表全部分支）与 `TestP115ProbeAlertRaiseResolveClosure`（no_signal 不告警 → failed Raise → ok Resolve），注入点 `p115CheckCookieFn` / `server.SetP115CheckCookieFn`（默认仍走真实 `*netdisk.P115.CheckCookie`）；`internal/health/probe_loop_test.go` 的 `TestFirstFailureAndDurationSkipsNoSignal`；`pandanexus verify` BR-7 末尾 3 条离线断言（PASS=161）。
- **115 异常分支为何无法在不影响线上前提下真机演练 + 真机只读验证步骤**：线上 Cookie 有效，制造失效/限流必须改线上 Cookie 或触发风控（会写 `account_cooldown` / 凭据 `rate_limited` 状态，影响转存与整理扫描，且真机一跑就改线上状态），因此异常分支只能用本地 httptest 假 `check/sso` + 真实 `CheckCookie`/`p115Probe`/`ProbeLoop` 做离线回归；真机只做只读核对（不改 `config.yaml`、不碰 Cookie、不手动触发探测）：
  1. 定位库路径（按线上 `config.yaml` 的 `data.dir`，常见 `/opt/pandanexus/data/pandanexus.db`）：`sqlite3 <db> "SELECT result, detail, created_at FROM probe_record WHERE target='p115' ORDER BY id DESC LIMIT 5;"` → 应见 `ok` / `115 Cookie 有效`；
  2. `sqlite3 <db> "SELECT dedupe_key, level, state, first_seen_at, updated_at FROM alert_state WHERE dedupe_key IN ('probe:p115','netdisk:115_rate_limited');"` → 不应有常驻 `open` 误报；
  3. `curl -s http://127.0.0.1:8080/healthz` 返回 ok；登录 `/health` 或带会话 `GET /api/v1/health/units` → `p115` 单元 function=ok、无「无信号」标记；
  4. `journalctl -u pandanexus --since -1h | grep -E 'p115|115 探测|巡检'` → 无「115 验活失败 / 未绑定 115 凭据」；如需离线复跑 `pandanexus verify`（不联网、不写生产库，PASS=163 FAIL=0，含持久化 2 条与 115 异常分支 3 条）。
- **已部署并真机验收（commit `ef5e64a`，2026-12-30，xibei16g）**：重启后日志出现「健康周期巡检已启用（alive=60s function=300s deep=600s backoff=30s..600s）」；`probe_record` 12 个目标全部落库且均 ok——`central`/`proxy`(127.0.0.1:7890)/`emby`(8096)/`mihomo`(9090) 每 60s 一条、`tmdb`(669ms)/`p115`/`quark`/`emby_api` 走 function 周期、`invalid_ratio`（失效 0.00%，已检测 182 条）/`transfer_failed`（0 条）/`organize_backlog`（无滞留）/`cross_validate_tmdb` 走 deep 周期；`alert_state` 仍只有三条已 resolved 的 INV-1/2/3，**无新增误报**；`/healthz`=ok、`/api/v1/health` db=ok、`/api/v1/health/units` 匿名 401、`/health` 匿名 303→`/login`，公网入口同路径均正常。

- **代理可达性判定不读 Clash API**：直接用 TMDB 实际请求是否成功判断（更贴近业务真实，也不耦合代理面板 API）。
- 失败指数退避：**已落默认值（2026-12-31，V-5e 2027-01-02 回调）**——`backoff_base_sec`=30 起 ×2、`backoff_max_sec`=600、`probe_timeout_sec`=8（V-5c 曾 8→3，V-5e 回调到 8）、`fail_alert_threshold`=2；**实测结论（V-5，2026-12-30 + 24h 观察）：默认 60/300/600 保持不动**（24h：loadavg 1m mean 0.13、进程 CPU mean 0.38%、RSS mean 40MiB，调大 alive 无收益）。
- 覆盖静默故障（BR-7.5）：
  - 刮削出口不可达 → 接 BR-4 的 `suspended_network` 事件
  - 115 限流信号 → 接 BR-2 的 `rate_limited` 状态
  - 直链失效比例 → 接 BR-5 的直链检测统计（**2026-12-30 已落地**：分母＝已检测链路数，阈值 `playback.invalid_alert_ratio`，超阈值落 critical，回落自动 resolve）
  - 跨盘复制失败 → 接 BR-2 失败任务统计
  - 资源卡在待整理 → BR-3 待整理条目停留时长超过阈值（如 1 小时）

### 5. 告警分级与去重

- critical：不变量破坏（BR-8）、播放链路中断（Emby 播不了 / 直链大面积失效）
- warning：功能降级（刮削挂起、跨盘失败率超阈、待整理滞留）
- info：状态变化（服务重启、恢复、配置变更）
- **去重**：故障标识作为 dedupe key，状态机 `open → resolved`；同一故障 open 期间不重复推（BR-7.8）
- **恢复通知**：critical 与 warning 从故障恢复时也通知（BR-7.7）
- **已落地实现**：`internal/health` 的 `Manager.Raise(level,key,detail)/Resolve(key)`，状态落 `alert_state`（含首次发现时间、resolved 时间），通知走 `notifier` 适配器（含重试与 `notify_log`）；服务层不依赖 `*server.Server`，统一经 `health.Alerter` 最小接口注入（`internal/server/silent_alerts.go` 的 `lazyAlerter` 兜 nil）

### 6. 交叉验证（BR-7.4）

- 内部任务状态与外部探测结果都记录；两者矛盾（内部成功但外部探测失败，或反之）→ 判定异常并告警，附带两边各自的取值与时间。
- **已落地（2026-12-31）**：`internal/health` 的 `CrossValidate` + 深探测项 `cross_validate_tmdb`——取最近一次 TMDB 外部探测快照与 `metadata.Suspended()`（刮削挂起状态）比对，矛盾时 `Raise` 到固定去重键 `cross_validate:tmdb_metadata`，一致时 `Resolve`。其他内外矛盾组合（115/夸克）可按同一模式追加探测项。
- **已落地（2026-12-31 追加 115 / 夸克链路）**：`internal/server/health_cross.go` 新增两个深探测项（`KindDeep`，随 `ProbeLoop` deep 周期跑）：
  - `cross_validate_netdisk_115`（固定去重键 `cross_validate:netdisk_115`）：外部取 `p115`（Cookie 验活）最新探测快照；内部权威口径为 `credential.status`（`p115`：`rate_limited`/`auth_invalid` ⇒ 异常，`ok`/无记录 ⇒ 正常）、`account_cooldown`（`p115` 冷却未过期 ⇒ 异常）、静默故障告警 `netdisk:115_rate_limited` 是否 open（整理扫描成功会 Resolve 它，故也代表整理扫描能力）。
  - `cross_validate_quark`（固定去重键 `cross_validate:quark`）：外部取 `quark`（夸克接口）最新探测快照；内部权威口径为 `credential.status`（`quark`）、`account_cooldown`（`quark`）、告警 `netdisk:quark_rate_limited` 是否 open。
  - 判定：用 `health.CrossValidate(internalOK, externalOK, …)` 比对，矛盾（内部正常 × 外部失败，或反之）→ 探测结果 `failed`（`ProbeLoop` 按固定去重键 `Raise`）；一致 → `ok`（`Resolve`）；外部快照缺失或为 `no_signal`（缺凭据）、内部状态不可读 → `no_signal`（既不判矛盾也不告警）。
  - 未纳入的候选：转存任务表里历史 `rate_limited`/`auth_invalid` 任务的状态属陈旧快照（账号恢复后不会自动回写），会制造误报，故只以凭据/冷却/告警状态为权威口径。
  - 测试：`internal/server/health_cross_test.go`（矛盾/一致/无信号 + `ProbeLoop` Raise/Resolve）；离线断言：`cmd/pandanexus/verify_br7_cross.go`（`verifyBR7Cross`，隔离库驱动）。

### 7. 历史值与无信号源

- 每条探测记录 `(时间, 目标, 结果, 耗时, 详情)`，据此给出**首次失败时间与持续时长**（BR-7.11）。
- **已落地**：`probe_record` 每轮落库；`FirstFailureAndDuration` / `FormatFirstFailure` 供应用单元视图输出 `first_failure_at`、`failure_duration`。`internal/store/ext.go` 的 `FirstFailureSince` 只统计 `failed`/`timeout`，`no_signal` 不算失败（BR-7.12 口径）。
- 采集不到的信号（如读不到某开关）显式标 `无信号源`，不当「正常」（BR-7.12）
- **已落地**：探测结果枚举含 `no_signal`；该结果既不判 ok 也不判 failed，不告警、不清零退避计数，页面单独标注。

### 8. 存储对象

| 对象 | 用途 |
|---|---|
| `probe_record` | 探测历史值 |
| `alert_state` | 告警去重状态：dedupe_key、级别、首次发现、resolved 时间 |
| `notifier` | 通知通道配置（webhook 集中配置） |
| `notify_log` | 推送记录与失败留痕 |
| `br7_state` | BR-7.5 静默故障状态持久化（跨盘失败计数、待整理首见时间；`internal/store/ext_br7_state.go`） |

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 告警渠道（未决 7） | 企业微信 / 微信机器人 / 飞书 | **短期：飞书机器人或微信服务号 webhook；预留 agent 转发通道** | 用户决定；通道做适配器可切换 |
| 中枢挂了的告警 | 只内置 / 外部探活 | **中枢内置 + frp 公网服务器轻量探活** | 用户决定（选项 B），消除单点 |
| 代理可达性判定 | 读 Clash API / 实请求 TMDB | **实请求 TMDB** | 贴近业务真实，不耦合面板 |
| 采集不到的信号 | 当正常 / 标无信号源 | **标「无信号源」** | BR-7.12 |

## 未决问题

- [ ] 短期先接飞书还是微信服务号（实现时按配置选）→ **已定：先用同服务器的 AstrBot 通道**（见 §1「已落地」）；飞书/服务号作为后续并列通道。**2026-12-30 用户决定：先搁置、回头再说**——`notifier.astrbot.enabled` 保持 false、通道不发消息，代码与配置原样保留待续
- [x] 巡检周期与请求预算数值（实测后定，T-5.2）→ **已落默认值（2026-12-31）**：60s / 5min / 10min，退避 30s 起、封顶 600s，单次探测超时 3s（V-5c）；**V-5 已实测关闭（2026-12-30）：默认值保持不动**（对应待办 I-3）
- [ ] agent 转发的具体形态（远期，仅接口留位）→ **已出接口留位设计（2026-12-30）：[br-07-agent-relay.md](br-07-agent-relay.md)**——复用现有 `Notifier` 接口（`Name()` / `Send(ctx, Message)`），预留 `Message.Event/FirstSeenAt/OccurredAt/Retryable` 与 `notifier.agent.*`（`enabled`/`endpoint`/`api_key`/`timeout_sec`/`min_level`/`route_hint`，默认关闭 + 缺配置跳过不报错），投递契约 `POST {endpoint}` + `Idempotency-Key: <dedupe_key>:<event>:<first_seen_at|resolved_at>` + `version:1` JSON，重试剖 3 次、失败落 `notify_log`。**未判的 10 条（选哪家 agent / 授权与凭据 / 多通道扇出与主兜底 / `min_level` 默认 / 回写与值班升级 / 携带上下文与模板 / 是否用 `notifier` 表 / agent 自身故障暴露 / 协议演进与 4xx 策略 / 双向能力）已列在该文档「未决问题」，待用户拍板；本期不做实现**

## 风险

- 高频巡检触发宿主限流（低频 + 指数退避）
- 告警通道自身失效则 BR-G2 不成立（推送失败留痕 + 健康页可见 + 外部探活独立推送）
- 中枢与现有栈同机部署，继承同一电源/网络故障域

## 实测数据：巡检对宿主负载（V-5，2026-12-30，xibei16g 只读采集）

**结论：默认 60s / 300s / 600s 保持不动。** 调 alive 60→120 不省什么，只是把停机发现延迟翻倍。

| 项 | 实测 |
|---|---|
| 宿主 | 16 vCPU / 15.6GB（available 13.5G，swap 0）/`/` 28%；loadavg 0.05 / 0.08 / 0.10 |
| `pandanexus serve` | %CPU 0.2、RSS 38.3MB（cgroup peak 22.8M）、638s 累计 1.203s CPU ≈ 0.19% 单核（含巡检 + 转存 + 刮削 + 不变量守护） |
| `/healthz` | 1.3ms |
| DB 写入 | ~5.2 条/分钟（alive 4/60s + function 4/300s + deep 4/600s）≈ 7.5k 行/天；`SetMaxOpenConns(1)` + WAL + synchronous=NORMAL，无竞争 |
| 出网 | tmdb + p115 + quark 3 次/5min = 0.6 次/分钟；低频巡检另 ~2 次/10min |
| 周期实测 | alive 中位 60.0s、function 300.2–301.4s、deep 600.0s；alive 延迟 p50 0.3–0.5ms |
| function 延迟 | emby_api 4ms / p115 217ms / quark 292ms / **tmdb 1187ms p50、3215ms p95、7338ms max（39 次中 4 次 8s 超时）** |
| 内存趋势 | 当日 12 次重启间 cgroup peak 19.1M–27.0M，无泄漏趋势 |
| watchdog | `pandanexus-watchdog.timer` 每 60s 探 `/healthz`，近 7 次均成功，无告警 |

**实测挖出的新问题（4 条，均为既有问题、非巡检周期造成）**：

1. **V-5a tmdb 功能探测走直连 → 10% 超时**。服务器 `config.yaml` 把 `tmdb.base_url` 覆盖为 `https://api.tmdb.org/3`（大陆直连不通原域名），但 `proxy.routes` 只含 `themoviedb.org`，`httpclient.MatchHost` 不匹配 → 探测不走代理；`alert_state` 的 `probe:tmdb` 曾 11:09:19Z 开、13:36:10Z 才关（2.5h）。修法：`proxy.routes` 加 `tmdb.org`（代码默认 + example + 服务器 config）。
2. **V-5b `probe_record` 无保留期 ✅ 已落地**：全仓此前无 prune/retention SQL，~7.5k 行/天 → 约 2.7M 行/年。现已按 30 天清理：新增 `health.record_retention_days`（默认 30，`<= 0` 不清理），`store.DeleteProbeRecordsBefore(ctx, cutoff)`（`internal/store/ext_br7_probe_retention.go`），`serve` 启动清一次 + 每 24h 定时清理，失败只记日志不影响主流程。
3. **V-5c 单次探测超时 8s 偏长 ✅ 已落地（后被 V-5e 回调）**：`health.probe_timeout_sec` 默认 8→3（`proxy.probe_timeout_sec` 仍为 8，不混淆）。
4. **V-5d 快速连续重启的启动瞬间 ✅ 已落地（2026-12-31，主干 `f581dc6`）**：`PRAGMA journal_mode=WAL` 报 `database is locked (5)`（16:34、18:05 各 1 次）。根因：pragma 顺序里 `journal_mode` 在 `busy_timeout` 之前，且 SQLite 切 journal_mode 不走 busy handler（先设 busy_timeout 也仍立刻 SQLITE_BUSY）。修法：`internal/store/store.go` 将 `PRAGMA busy_timeout=5000` 前置 + `execPragmaWith` 仅对 SQLITE_BUSY/SQLITE_LOCKED 短重试（总窗口 5s、间隔 100ms 起 ×2 封顶 500ms，支持 ctx 取消，耗尽后保留 `store: pragma %q` 前缀），`Open` 签名不变；测试 `internal/store/store_open_test.go`（持写锁等释放后成功 / 窗口耗尽报错 / 非锁不重试 / pragma 顺序）；`deploy/README.md` 补重启后 `sleep 2` + `is-active`/`/healthz` 确认提示。

**24h 观察结果（2026-12-30T13:56Z → 2026-12-31T13:55Z，1440/1440 样本，采样器已正常结束）**：
- **宿主/进程**：loadavg 1m mean 0.13 / p95 0.37 / max 1.81；夜间窗口（02:00–08:00 CST）load1 mean 0.06 / max 0.67；中枢 RSS mean 40.1MiB / p95 50.7MiB / max 54MiB；%CPU mean 0.38% / p95 0.70%（单样本峰值 69.2%）；MemAvailable min 12.91GiB。采样间隔中位 60.0s、最大 61s、>90s 缺口 0 次。
- **存储增长**：DB 5.60→14.93MiB（+9.33MiB/24h，其后由 30 天保留期抵扣）；WAL mean 3.97MiB / max 7.2MiB；probe_record 1488→9874 行（+8386/天 ≈ 5.83 行/分），30 天保留期下稳态 ~25 万行。
- **巡检自身**：alive 4×1450 全 ok；emby_api 304/304 ok；organize_backlog / transfer_failed / invalid_ratio 160/160 ok；exposure 148 次中 9 次 failed（均为对 `127.0.0.1:8080/healthz` connect refused，集中在中枢重启/部署窗口）。
- **V-5e ✅ 已修（2027-01-02）**：`tmdb` 功能探测失败率 **11.6%（35/301，采样窗口）~15.6%（最近 24h 60/385）**，失败全为 `elapsed≈3001–3003ms: context deadline exceeded`；ok 延迟 p50 0.82s / p95 2.31s / p99 2.89s，**紧贴 3s 超时**。按 probe_record 推导近 48h `probe:tmdb` 开合 **68 次**（`cross_validate_tmdb` 39 次），均为「单次失败就开 5 分钟」。根因二合一：V-5c 把 `health.probe_timeout_sec` 8→3 偏紧 + 单次失败即 Raise。修复：① `health.probe_timeout_sec` 默认回到 8（`internal/config/config.go`）；② 新增 `health.fail_alert_threshold`（默认 2，连续失败达 N 次才 Raise，1=首次失败即告，`ProbeLoop.runOne` 按 `fails[sp.Name] >= 阈值` 判定；`internal/server/health_units.go` 透传）；恢复 ok 仍立即 Resolve。verify 新增防抖断言（PASS=223）。

**采样器与报告**：`deploy/load-sample.sh`（每 60s 一行，1440 次=24h，只读：load/pid/rss/cpu/mem_available/db_bytes/wal_bytes/probe_rows）在 xibei16g 后台运行，日志 `/tmp/pnx-load-24h.log`；分析用 `deploy/load-sample-report.py`（按小时聚合 probe_record 延迟/失败、alert_state 开合、采样峰值）。
