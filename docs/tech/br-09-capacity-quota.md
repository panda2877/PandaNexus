# BR-9 容量与配额 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 + 已落地（容量快照覆盖 115/夸克/宿主盘/索引体积、配额查询 TTL 缓存、超阈值告警；盒子磁盘容量与配额接口能力待实测） |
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

### 6. 实现落地（采集接线 + 配置段）

- **配置段 `capacity.*`**（`internal/config/config.go`，默认值在 `Default()`，示例见 `deploy/config.example.yaml`）：
  - `capacity.enabled`（bool，默认 `true`）：是否启用周期采集。
  - `capacity.interval`（duration 文本，默认 `10m`）：采集节奏，与 BR-7 深探测（10 分钟）同节奏。
  - `capacity.quota_ttl`（duration 文本，默认 `30m`）：115/夸克配额缓存 TTL（BR-R1 风控优先）。
  - `capacity.disk_warn_percent`（默认 `80`）/ `capacity.disk_critical_percent`（默认 `90`）：宿主盘告警阈值。
  - 缺省或显式写 0/负数时由 `ApplyDefaults` 回填默认值（`quota_ttl <= 0` 在 `capacity.NewService` 内也兜底 30m）。
- **接线**（`cmd/pandanexus/serve.go`）：`capacity.enabled=true` 时构造 `capacity.Service`
  （注入 store、`srv.Alerts()` 共享告警管理器、`media.root`、115/夸克配额适配器），
  启动后 `go capSvc.Loop(ctx, cfg.Capacity.Interval)`：启动即采一次，之后每 `interval` 一次，`ctx` 取消优雅退出；
  单次失败只记日志不 panic、不阻塞主流程。
- **配额 TTL 跨重启生效**（`internal/capacity/capacity.go`）：TTL 判定从内存 map 改为读取快照表
  `capacity_snapshot` 中该 target 最近一条的 `captured_at`（`LatestCapacity`），进程重启不打断 30 分钟缓存节奏；
  内存 `lastQuota` 仅作 store 不可用/写库失败时的兜底。`Snapshot` 串行化，避免并发重复调网盘。
- **宿主盘告警**：`checkDiskThreshold` 走 `health.Manager.Raise/Resolve`，去重键 `capacity:host_disk`；
  同一告警 open 时级别变化（warning↔critical）会先关闭再按新级别重报，避免被去重吞掉升级；回落到阈值下自动 resolve。
- **配额适配器现状**（`internal/capacity/providers.go`，仍挂 M-11）：仓库现有 `internal/netdisk` / 健康探测
  只覆盖登录、列目录、分享与 `/1/clouddrive/member` 可用性判断，没有 115/夸克配额接口的端点与字段依据，
  因此当前 `NewP115QuotaProvider` / `NewQuarkQuotaProvider` 为「明确的无信号源适配器」：不发任何 HTTP 请求、
  恒返回错误，由服务落 `no_signal`（不伪造 0/假数据，启动时也不发写请求）。
  M-11 实测后接入时必须：走 `internal/httpclient` 直连（115/夸克不走代理）、
  计入 BR-2 只读节流（`transfer.min_read_gap_ms`）与 `account_cooldown` 风控冷却预算、仅在 TTL 到期后调用。
- **测试**：`internal/capacity/capacity_test.go` 覆盖 TTL 命中不重复调 provider、TTL 到期再调、
  重启后按快照表 `captured_at` 继续缓存、provider 报错 → `no_signal`、磁盘 80/90 阈值 warning/critical/恢复 resolve、
  `indexSnapshot` 统计 strm 数、并发 `Snapshot` 不重复调用（`go test -race ./internal/capacity/...`）；
  `internal/config/config_test.go` 覆盖 `capacity.*` 默认值与 YAML 覆盖。

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 配额查询频率 | 实时查 / 缓存 | **默认 30 分钟缓存抓取** | BR-R1 风控优先，配额查询也计入限速预算 |
| 磁盘告警阈值 | — | **80% warning / 90% critical**（可配） | 写满前告警（BR-9.3） |
| 读不到配额 | 显示 0 / 标无信号源 | **标无信号源** | BR-7.12 |

## 未决问题

- [ ] 盒子磁盘容量与可用空间（缺技术信息 6，装机前实测）
- [ ] 配额查询接口的实际能力与字段（待连内网实测）
- [ ] 阈值 80% / 90% 是否要调整

## 风险

- 配额查询属额外网盘调用，需计入限速预算
- 频繁扫库统计体积会增加磁盘 IO（限频）
