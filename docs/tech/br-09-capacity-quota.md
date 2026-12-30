# BR-9 容量与配额 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 + 已落地（容量快照采集覆盖 115/夸克/宿主盘/索引体积、配额查询 TTL 缓存（以快照表为准、失败也计窗口）、宿主盘与配额同口径阈值告警；展示层 `/capacity` 页面 + `GET /api/v1/capacity` + `/health` 容量卡片人类可读/来源/采集时间/无信号源；115/夸克真实配额适配器已实现并由 `capacity.quota_probe` 按供应商开关（默认均 false），**夸克与 115 均已于 2026-12-30 真机实测命中、生产两家均开启 30m 采集**） |
| 业务需求 | [BR-9 容量与配额](../requirements/v2.md#br-9-容量与配额) |
| 相关议题 | T-5.1 资源预算、T-5.2 巡检频率、T-3.1/T-3.2 网盘接口 |
| 前置验证 | 无 |
| 阻塞于 | — |

## 业务约束（不可违反）

- BR-9.1（P1）展示 115 配额与剩余量
- BR-9.2（P1）展示夸克配额与剩余量
- BR-9.3（P1）展示宿主磁盘占用与写入余量，写满前告警
- BR-9.4（P2）展示媒体库索引体积与条目数
- BR-R1 查询配额不得触发风控
- 验收关联 BR-A1 稳定性和 BR-G4 单一入口

## 技术方案

### 1. 115 / 夸克配额（BR-9.1 / BR-9.2）

- 用 BR-2 已有的 `p115` / `quark` 客户端查容量接口（Cookie）。
- **低频 + 缓存抓取**：默认 30 分钟一次（配置项），结果落快照表；**计入 BR-2 限速预算**（走只读通道，不占写 worker）。
- 配额读不到 → 标「无信号源」（BR-7.12），不显示 0。

### 2. 宿主磁盘（BR-9.3）

- 直接读文件系统用量（本地系统调用，无外部调用成本）。
- 采集频率跟 BR-7 深探测（10 分钟）；同时可被 BR-7 复用。
- 阈值可配：**≥80% → warning，≥90% → critical**（写满前告警，走 BR-7 通道）。
- 展示：总容量、已用、剩余、写入余量（按当前配置的磁盘路径）。

### 3. 媒体库索引体积与条目数（BR-9.4）

- 周期性统计本地 Emby 媒体库目录：条目数、`strm` 文件数、元数据/图片占用字节（低频，避免频繁扫盘）。
- 数据来源同时可从库 DB（BR-5 `library_item`）取条目数与 `strm` 数；体积从磁盘统计。

### 4. 展示

- 中枢入口内一个「容量与配额」页（BR-10.1 单一入口）。
- 每项显示当前值、采集时间、来源；无信号源显式标注。

### 5. 存储对象

| 对象 | 用途 |
|---|---|
| `capacity_snapshot` | 时间、目标（115/quark/宿主盘/库索引）、总量、已用、剩余、来源 |

## 实现落地（2026-12-31）

### 1. 采集接线 + 配置段

- **配置段 `capacity.*`**（`internal/config/config.go`，默认值在 `Default()`，示例见 `deploy/config.example.yaml`）：
  - `capacity.enabled`（bool，默认 `true`）：是否启用周期采集。
  - `capacity.interval`（duration 文本，默认 `10m`）：采集节奏，与 BR-7 深探测（10 分钟）同节奏。
  - `capacity.quota_ttl`（duration 文本，默认 `30m`）：115/夸克配额缓存 TTL（BR-R1 风控优先）。
  - `capacity.disk_warn_percent`（默认 `80`）/ `capacity.disk_critical_percent`（默认 `90`）：宿主盘告警阈值。
  - 缺省或显式写 0/负数时由 `ApplyDefaults` 回填默认值（`quota_ttl <= 0` 在 `capacity.NewService` 内也兜底 30m）。
- **接线**（`cmd/pandanexus/serve.go`）：`capacity.enabled=true` 时构造 `capacity.Service`（注入 store、`srv.Alerts()` 共享告警管理器、`media.root`、115/夸克配额适配器），启动后 `go capSvc.Loop(ctx, cfg.Capacity.Interval)`：启动即采一次，之后每 `interval` 一次，`ctx` 取消优雅退出；单次失败只记日志不 panic、不阻塞主流程。
- **配额 TTL 跨重启生效**（`internal/capacity/capacity.go`）：TTL 判定从内存 map 改为读取快照表 `capacity_snapshot` 中该 target 最近一条的 `captured_at`（`LatestCapacity`），进程重启不打断 30 分钟缓存节奏；内存 `lastQuota` 仅作 store 不可用/写库失败时的兜底。`Snapshot` 串行化，避免并发重复调网盘。
- **宿主盘告警**：`checkDiskThreshold` 走 `health.Manager.Raise/Resolve`，去重键 `capacity:host_disk`；同一告警 open 时级别变化（warning↔critical）会先关闭再按新级别重报，回落到阈值下自动 resolve。
- **配额适配器**（`internal/capacity/quota_115.go` / `quota_quark.go` + `internal/netdisk/p115_space.go` / `quark_quota.go` / `quota_parse.go`）：
  - 真实适配器已实现，但由 **`capacity.quota_probe` 按供应商开关**控制（默认两家均 `false`）：写法 `quota_probe: {p115: false, quark: true}`（也接受旧的单布尔 `quota_probe: true|false`，同开/同关两家）；某家 `false` 时 `serve.go` 给该家注入 `capacity.DisabledQuota(...)`（恒无信号源桩，不发任何 HTTP 请求），对应目标恒记 `no_signal`；`true` 才组装 `capacity.P115Quota` / `capacity.QuarkQuota`。理由：配额查询计入 BR-R1 风控预算，未验证或不探测时不发任何请求（两家端点与字段已于 2026-12-30 真机确认，生产已开启）。
  - **真机实测（2026-12-30，xibei16g）**：夸克 `GET /member` 与 115 `GET /user/space` 宽容解析**均已命中真实字段**：
    - 夸克：`total=6,597,069,766,656` / `used=1,243,159,128,744` / `free=5,353,910,637,912`（≈6 TiB 总 / 1.13 TiB 已用）；
    - 115：`total=73,010,231,902,208` / `used=3,024,969,253,519` / `free=69,985,262,648,689`（≈66.4 TiB 总 / 2.75 TiB 已用）；115 凭据在加密凭据库（`credential.name='p115'`，状态 `ok`），非 config 明文。
    - 生产配置已两家全开：`quota_probe: {p115: true, quark: true}`，`capacity_snapshot` 最新一轮 `p115`/`quark` 均 `signal=ok`。
  - 115 适配器经 `server.P115QuotaThrottle()` 注入的共享节流/冷却/风控回调（`p115InCooldown` → `pacer.Wait` → `p115OnRateLimit`）；**夸克对称**：`server.QuarkQuotaThrottle()` 注入 `quarkInCooldown` / 共享 `quarkPacer`（`Wait`）/ `quarkOnRateLimit`（`internal/server/quark_throttle.go`）：
    - 冷却复用同一张 `account_cooldown` 表（账号名 `"quark"`，与 transfer 跨盘任务同一份 60s/5m/15m/30m 档位），不新建表；
    - 节流 `quarkPacer` 与 BR-7 夸克健康探测共用同一实例（读间隔取 `transfer.min_read_gap_ms`，缺省 1s），两个入口的 `/member` 请求不重叠；
    - 风控判定复用 `transfer.ClassifyError`（429/405/418、code 590075/770004、风控/频繁/操作过快 等，与转存链路同口径）→ 升级冷却档位 + 标凭据 `rate_limited` + 落 `netdisk:quark_rate_limited` warning 告警（与 `transfer.rateLimitAlertKey("quark")` 同键，避免两套键互不去重）；凭据失效（code 31001/14001）不算风控。
    - BR-7 夸克健康探测（`quarkProbe`）同样先查 `quarkInCooldown`（冷却中返回 `no_signal`、不发请求），经共享 `quarkPacer` 后再发请求。
  - 解析不到 `total` + `used`（或 `total` + `free`）一律返回 error → 服务记 `no_signal`，绝不伪造 0。
  - **M-11 已关闭**：两家端点/字段均已真机确认；新增 `pandanexus probe p115 --space`（`cmd/pandanexus/probe_p115.go`）作为只读配额实测工具，复查时可直接跑（不走 serve、不受 TTL 影响，单次请求）。
- **测试**：`internal/capacity/capacity_test.go` 覆盖 TTL 命中不重复调、TTL 到期再调、重启后按快照表 `captured_at` 继续缓存、provider 报错 → `no_signal`、磁盘 80/90 阈值 warning/critical/恢复、`indexSnapshot` 统计 strm 数、并发 `Snapshot` 不重复调（`go test -race`）；`internal/config/config_test.go` 覆盖 `capacity.*` 默认值与 YAML 覆盖。

### 2. 展示层与 API

- **`GET /api/v1/capacity`**（`internal/server/server.go` 注册，走 `withAuth`；匿名 401）：数据源 `s.st.LatestCapacity(ctx)`，返回 `{ "items": [...], "generated_at": "<RFC3339>" }`。每项字段：`target`、`label`、`total`、`used`、`free`、`used_percent`、`total_human`、`used_human`、`free_human`、`source`、`signal`、`no_signal`、`detail`、`captured_at`、`captured_at_local`；无快照时 `items: []`。
- **`GET /capacity`** SSR 页（`internal/server/capacity.go`，匿名 303 → `/login`）：固定顺序四类目标卡片（`p115` 115 配额 / `quark` 夸克配额 / `host_disk` 宿主磁盘 / `library_index` 媒体库索引），显示总容量、已用、剩余、已用百分比（人类可读）、来源、采集时间；`signal == "no_signal"` **不显示 0**，显式「无信号源」并展示 `detail`；无快照显示「暂无容量快照」。导航新增「容量」入口（BR-10.1 单一入口）。
- **`/health` 页「容量（BR-9）」卡片**：字节人类可读（GiB/MiB）、补「来源」「采集时间」、`no_signal` 显式标注并展示 `detail`，附 `/capacity` 与 `/api/v1/capacity` 链接。
- 媒体库索引（`library_index`）的 `total` 即索引体积本身，页面不展示「已用百分比」（显示 `—`），避免恒为 100% 的误导。

### 3. 验证方式

- `go build ./... && go test ./...` 全绿；`go test -race ./internal/capacity/...` 绿。
- `pandanexus verify` BR-9 共 8 条断言：采集成功、覆盖四目标、配额 TTL 缓存、**宿主磁盘超阈值触发告警**（按实际占用百分比期望告警 open/closed；80/90 分级由单测覆盖）、`/api/v1/capacity` 匿名 401、`/capacity` 匿名 303 → `/login`、API 登录后返回四目标与人类可读字段、`/capacity` 登录后 200 且渲染四目标与「无信号源」。

### 4. 仍未决

- [x] M-10 盒子磁盘容量与可用空间（**2026-12-31 关闭**：容量 **128G**（用户确认）；可用空间留待迁盒子时一测）
- [x] M-11 配额查询接口实际能力与字段（2026-12-30 关闭：夸克 `GET /member`、115 `GET /user/space` 均已真机实测命中并在生产开启）
- [ ] I-6 磁盘阈值 80% / 90% 是否调整（待实测后调参）


## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 配额查询频率 | 实时查 / 缓存 | **默认 30 分钟缓存抓取** | BR-R1 风控优先，配额查询也计入限速预算 |
| 磁盘告警阈值 | — | **80% warning / 90% critical**（可配） | 写满前告警（BR-9.3） |
| 读不到配额 | 显示 0 / 标无信号源 | **标无信号源** | BR-7.12 |

## 未决问题

- [x] M-10 盒子磁盘容量与可用空间（**2026-12-31 关闭**：容量 **128G**（用户确认）；可用空间留待迁盒子时一测）
- [x] M-11 配额查询接口的实际能力与字段（2026-12-30 关闭：两家均命中并开启）
- [ ] I-6 阈值 80% / 90% 是否要调整（待实测后调参）

## 真机验收（2026-12-30，xibei16g，commit `c9b960c`）

1. `quark` 首采经 `serve` 接线真实探测成功（`signal=ok`，值见上表）；`p115` 为 `no_signal`，detail 标明「115 配额探测未启用（capacity.quota_probe.p115=false，端点与字段待 M-11 真机实测）」；`host_disk` 59.9%、`library_index` 2.9 MiB（410 文件 / 183 strm）均 `ok`。
2. 生产配置 `/opt/pandanexus/config.yaml` 追加 `capacity` 段：`quota_probe: {p115: false, quark: true}`（备份 `config.yaml.bak-br9`）；启动日志「配额探测 p115=false quark=true」。
3. 本机 `go build ./...`、`go test ./...` 全绿、`verify` **PASS=182 FAIL=0**（BR-9 断言全部跑独立临时库/临时媒体根，不污染生产库）；`/healthz` ok、`/capacity` 匿名 303→`/login`、`/api/v1/capacity` 匿名 401。
4. **M-11 / 115 配额（2026-12-30 23:17 CST，commit `a0cadea`）**：`probe p115 --space` 实测 `total=73,010,231,902,208` / `used=3,024,969,253,519` / `free=69,985,262,648,689`；生产 config 改 `quota_probe.p115: true`（备份 `config.yaml.bak-br9-p115`）并重启；23:27 CST 周期采集写入 `capacity_snapshot` `p115 signal=ok`（值同上），`quark` 同步 `ok`，`host_disk` 59.9%、`library_index` 2.9 MiB。

## 风险

- 配额查询属额外网盘调用，需计入限速预算
- 频繁扫库统计体积会增加磁盘 IO（限频）

## 实现落地 · 采集与接线

> 代码位置：`internal/capacity/`（`capacity.go` 服务 + 周期采集、`quota_115.go` / `quota_quark.go` 适配器）、
> `internal/netdisk/p115_space.go`、`internal/netdisk/quark_quota.go`、`internal/netdisk/quota_parse.go`、
> `internal/server/capacity_wire.go`（桥接，纯新增）、`cmd/pandanexus/serve.go` 装配。

### 配置键与默认值（`internal/config/config.go` → `Config.Capacity`）

```yaml
capacity:
  enabled: true                  # 是否启用周期容量采集
  interval: 10m                  # 采集周期（duration，yaml 按 time.ParseDuration 解析）
  quota_ttl: 30m                 # 网盘配额缓存周期（BR-R1：窗口内不重复调网盘）
  disk_warn_percent: 80          # 宿主盘 / 配额 warning 阈值（%）
  disk_critical_percent: 90      # 宿主盘 / 配额 critical 阈值（%）
  quota_probe:                   # 按供应商开启真实配额查询（默认均 false）
    p115: true                   # 115：GET /user/space 字段已真机实测命中（2026-12-30）
    quark: true                  # 夸克：GET /member 字段已真机实测命中，可开（受 quota_ttl 30m 限频）
```

缺省值与 `config.Default()` 一致；`enabled` 显式 false 才关闭（缺段时默认 true），其余字段 <=0 回填默认。
`service.Snapshot` 另保留 `QuotaTTL<=0 → 30m`、`WarnPercent<=0 → 80`、`CriticalPercent<=0 → 90` 的兜底语义。

### 采集节奏（`capacity.Service.Loop`）

- `serve.go` 在 `capacity.enabled` 时构造 `capacity.Service` 并 `go svc.Loop(ctx, interval)`：
  启动后**立即首采一次**，之后每 `interval` 采一次，`ctx` 取消即退出（对齐 `health.ProbeLoop`）。
- 单轮 panic 自行 recover，错误只写日志，不阻塞主流程。
- 每轮写入 4 个 target：`p115` / `quark`（配额，受 TTL 缓存）、`host_disk`（statfs，含写入余量）、
  `library_index`（媒体库根扫盘：文件总数、strm 数、总体积，写在 `detail`）。
- 依赖注入：`health.Manager` 复用 serve.go 既有实例（作 `health.Alerter`）；凭据读 `server.NetdiskCookie(ctx, "p115"|"quark")`
  （凭据库优先、config 兜底，复用既有 `p115Cookie` / `quarkCookie`）。

### TTL 口径（BR-R1 修正：以快照表为准，失败也计 TTL）

- 判定：`capacity_snapshot` 里该 target 最近一条（`store.LatestCapacity`）的 `captured_at` + `quota_ttl` 未到期 → 跳过调用、
  回填最近快照。**进程重启不丢节奏**；`Service` 内的 `lastQuota` 仅作进程内短路，不是判定依据。
- **失败也落一条 `signal=no_signal` 快照并计入 TTL**：窗口内不再重试（此前缺陷是失败不写时间戳 → 每轮都打网盘接口，违反风控优先）。
- `no_signal` 快照的 `total/used/free` 恒为 0 且 `signal!="ok"`，展示层必须按 `signal` 判定「无信号源」，
  不得把 0 当成真实容量；`total<=0` 不参与阈值告警与恢复判定。
- `Snapshot` 全程持 `Service.mu` 串行：并发触发不会两次击穿到网盘。

### 配额适配器现状（M-11 已关闭：两家均真机验证）

| 目标 | 调用 | 凭据 | 节流 | 端点 / 字段 |
|---|---|---|---|---|
| `p115` | `netdisk.P115.Space(ctx, cookie)` → `GET {WebBase}/user/space?t=<unix秒>`，复用 `setWebHeaders` 与统一 UA | `NetdiskCookie("p115")` | **受共享节流保护**：`server.P115QuotaThrottle()` 注入既有 `p115InCooldown` / 共享 `pacer`（读间隔 1s 默认）/ `p115OnRateLimit`（命中风控升级 `account_cooldown` 档位）；冷却中直接跳过不请求 | **✅ 2026-12-30 真机实测命中**：`GET {WebBase}/user/space?t=<unix秒>` + 宽容解析候选键命中（`total=73,010,231,902,208` / `used=3,024,969,253,519` / `free=69,985,262,648,689`，≈66.4 TiB 总）；凭据来自加密凭据库 `credential.name='p115'` |
| `quark` | `netdisk.Quark.Quota(ctx, cookie)` → 复用 `do(..., "/member", ...)`（与既有 5 分钟探活同一端点） | `NetdiskCookie("quark")` | **受共享节流/冷却保护（与 115 对称，` server.QuarkQuotaThrottle()`）**：`quarkInCooldown`（读 `account_cooldown("quark")`，与 transfer 同表）→ 共享 `quarkPacer` 读间隔（与 BR-7 夸克探测同实例）→ `quarkOnRateLimit`（升级档位 + 标凭据 `rate_limited` + `netdisk:quark_rate_limited` 告警；风控判定复用 `transfer.ClassifyError`）；冷却中直接跳过不请求 | **✅ 2026-12-30 真机实测命中**：`total=6,597,069,766,656` / `used=1,243,159,128,744` / `free=5,353,910,637,912`（≈6 TiB）；宽容解析候选键（`total_capacity` / `total` / `capacity`、`use_capacity` / `used_capacity` / `used` 等，含一层嵌套）已命中 |

- 解析：数字 / 数字字符串 / `{size:...}` 对象宽容解析（`flexInt64`）；必须解析到 total 与 used（或 total 与 free 推导），
  **解析不到一律返回 error → 服务记 `no_signal`，绝不伪造 0**。
- 风控判定（115，与 `internal/organize` 同口径）：HTTP 429/405/418，或响应体含 `590075|770004|911|频繁|稍后再试|风控`；
  认证类错误码（99 等）通过 `ErrP115API` 返回。夸克认证失效沿用 `netdisk.QuarkAuthExpired`（code 31001/14001）；夸克风控判定复用 `transfer.ClassifyError`（同上口径 + `操作过快` / `too many` / `rate limit` / `访问受限`），命中即调 `OnRateLimit`。
- 两端点均可用 `WebBase` / `Base` 覆盖做 httptest，测试不发真实网络请求。

### 阈值告警（缺陷 B 补齐）

- 复用 `health.Manager.Raise/Resolve`，与宿主盘同口径：`≥warn` → `warning`，`≥critical` → `critical`，回落到 `warn` 以下 → `Resolve`。
- key：宿主盘 `capacity:host_disk`；网盘配额 `capacity:p115` / `capacity:quark`；`total<=0` 或 `signal!="ok"` 不告警也不判恢复。
