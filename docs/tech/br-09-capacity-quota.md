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

### 展示层与 API

- **`GET /api/v1/capacity`**（`internal/server/server.go` 注册，走 `withAuth`；匿名 401）：数据源 `s.st.LatestCapacity(ctx)`，返回 `{ "items": [...], "generated_at": "<RFC3339>" }`。每项字段：`target`、`label`、`total`、`used`、`free`、`used_percent`、`total_human`、`used_human`、`free_human`、`source`、`signal`、`no_signal`、`detail`、`captured_at`、`captured_at_local`；无快照时 `items: []`。
- **`GET /capacity`** SSR 页（`internal/server/capacity.go`，模板 `capacity`；匿名 303 → `/login`）：按固定顺序展示四类目标卡片（`p115` 115 配额 / `quark` 夸克配额 / `host_disk` 宿主磁盘 / `library_index` 媒体库索引），每项显示总容量、已用、剩余、已用百分比（字节人类可读）、来源、采集时间（本地可读 + 原始 RFC3339）。`signal == "no_signal"` 时**不显示 0**，显式标「无信号源」并展示 `detail`；库里无任何快照时显示「暂无容量快照」。导航新增「容量」入口（BR-10.1 单一入口）。
- **`/health` 页「容量（BR-9）」卡片**：字节改为人类可读（GiB/MiB）、补「来源」「采集时间」、`no_signal` 显式标「无信号源」并展示 `detail`，附 `/capacity` 与 `/api/v1/capacity` 链接。

### 边界（本批范围）

- 本批**未改** `internal/capacity/capacity.go`、`internal/config/config.go`、`cmd/pandanexus/serve.go`、`internal/transfer/*`、`internal/netdisk/*` 与存储层（`capacity_snapshot` 表与 `InsertCapacitySnapshot` / `LatestCapacity` 复用现有实现）；周期采集调度接线由后端接线批次负责。
- 媒体库索引（`library_index`）的 `total` 即索引体积本身，页面不展示「已用百分比」（显示 `—`），避免恒为 100% 的误导。

### 验证方式

- `go build ./... && go test ./...`：新增 `internal/server/capacity_test.go`（API 200/401、JSON 结构与人类可读字段、`/capacity` 匿名 303 → `/login`、登录后四目标与「无信号源」且无信号块不出现 `0 B`/`0.0%`、无快照提示、`/health` 卡片）、`internal/capacity/capacity_threshold_test.go`（宿主盘 80% warning / 90% critical / 恢复关闭）。
- `pandanexus verify` BR-9 共 8 条断言：采集成功、覆盖四目标、配额 TTL 缓存、**宿主磁盘超阈值触发告警**（按实际占用百分比期望告警 open/closed；80/90 分级由单测覆盖）、`/api/v1/capacity` 匿名 401、`/capacity` 匿名 303 → `/login`、API 登录后返回四目标与人类可读字段、`/capacity` 登录后 200 且渲染四目标与「无信号源」。

### 仍未决

- [ ] M-10 盒子磁盘容量与可用空间（⏸ 挂起，待迁盒子实测）
- [ ] M-11 配额查询接口实际能力与字段（⏸ 挂起，待连内网实测）
- [ ] I-6 磁盘阈值 80% / 90% 是否调整（待实测后调参）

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
