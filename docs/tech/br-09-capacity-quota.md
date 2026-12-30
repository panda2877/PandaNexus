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

### 配额适配器现状与待 M-11 真机验证

| 目标 | 调用 | 凭据 | 节流 | 端点 / 字段 |
|---|---|---|---|---|
| `p115` | `netdisk.P115.Space(ctx, cookie)` → `GET {WebBase}/user/space?t=<unix秒>`，复用 `setWebHeaders` 与统一 UA | `NetdiskCookie("p115")` | **受共享节流保护**：`server.P115QuotaThrottle()` 注入既有 `p115InCooldown` / 共享 `pacer`（读间隔 1s 默认）/ `p115OnRateLimit`（命中风控升级 `account_cooldown` 档位）；冷却中直接跳过不请求 | **端点与字段为推断，待 M-11 真机验证**（候选：`/user/space`、`/files/space`、`/user/info`；字段见 `internal/netdisk/quota_parse.go` 候选键表） |
| `quark` | `netdisk.Quark.Quota(ctx, cookie)` → 复用 `do(..., "/member", ...)`（与既有 5 分钟探活同一端点） | `NetdiskCookie("quark")` | 夸克目前无共享冷却器：**不新建冷却表**，仅靠 `quota_ttl` 兜底；首次失败记 `no_signal` + 日志 | **字段为推断，待 M-11 真机验证**（`total_capacity` / `total` / `capacity`、`use_capacity` / `used_capacity` / `used` 等候选，含一层嵌套） |

- 解析：数字 / 数字字符串 / `{size:...}` 对象宽容解析（`flexInt64`）；必须解析到 total 与 used（或 total 与 free 推导），
  **解析不到一律返回 error → 服务记 `no_signal`，绝不伪造 0**。
- 风控判定（115，与 `internal/organize` 同口径）：HTTP 429/405/418，或响应体含 `590075|770004|911|频繁|稍后再试|风控`；
  认证类错误码（99 等）通过 `ErrP115API` 返回。夸克认证失效沿用 `netdisk.QuarkAuthExpired`（code 31001/14001）。
- 两端点均可用 `WebBase` / `Base` 覆盖做 httptest，测试不发真实网络请求。

### 阈值告警（缺陷 B 补齐）

- 复用 `health.Manager.Raise/Resolve`，与宿主盘同口径：`≥warn` → `warning`，`≥critical` → `critical`，回落到 `warn` 以下 → `Resolve`。
- key：宿主盘 `capacity:host_disk`；网盘配额 `capacity:p115` / `capacity:quark`；`total<=0` 或 `signal!="ok"` 不告警也不判恢复。
