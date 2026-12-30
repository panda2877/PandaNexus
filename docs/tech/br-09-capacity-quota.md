# BR-9 容量与配额 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 + 已落地（容量快照采集覆盖 115/夸克/宿主盘/索引体积、配额查询 TTL 缓存、宿主盘超阈值告警；展示层 `/capacity` 页面 + `GET /api/v1/capacity` + `/health` 容量卡片人类可读/来源/采集时间/无信号源；盒子磁盘容量与配额接口能力待实测） |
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
- **配额适配器现状**（`internal/capacity/providers.go`，仍挂 M-11）：当前 `NewP115QuotaProvider` / `NewQuarkQuotaProvider` 为「明确的无信号源适配器」——不发任何 HTTP 请求、恒返回错误，由服务落 `no_signal`（不伪造 0/假数据）。M-11 实测接入后必须：走 `internal/httpclient` 直连（115/夸克不走代理）、计入 BR-2 只读节流（115 需经 `p115InCooldown` → `p115Pacer().Wait` → `p115OnRateLimit`，模板 `internal/server/netdisk_dirs.go:39-60`）、仅在 TTL 到期后调用。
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

- [ ] M-10 盒子磁盘容量与可用空间（⏸ 挂起，待迁盒子实测）
- [ ] M-11 配额查询接口实际能力与字段（⏸ 挂起，待连内网实测；当前两配额目标恒为 `no_signal`）
- [ ] I-6 磁盘阈值 80% / 90% 是否调整（待实测后调参）
- [ ] 配额超阈值告警（BR-9.3 分级告警目前仅宿主盘有；115/夸克配额告警待 M-11 接入后补）


## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 配额查询频率 | 实时查 / 缓存 | **默认 30 分钟缓存抓取** | BR-R1 风控优先，配额查询也计入限速预算 |
| 磁盘告警阈值 | — | **80% warning / 90% critical**（可配） | 写满前告警（BR-9.3） |
| 读不到配额 | 显示 0 / 标无信号源 | **标无信号源** | BR-7.12 |

## 未决问题

- [ ] M-10 盒子磁盘容量与可用空间（缺技术信息 6，装机前实测；⏸ 挂起）
- [ ] M-11 配额查询接口的实际能力与字段（待连内网实测；⏸ 挂起）
- [ ] I-6 阈值 80% / 90% 是否要调整（待实测后调参）

## 风险

- 配额查询属额外网盘调用，需计入限速预算
- 频繁扫库统计体积会增加磁盘 IO（限频）
