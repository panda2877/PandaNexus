# BR-7 告警 · agent 转发通道（远期，仅接口留位）

| 项 | 内容 |
|---|---|
| 状态 | ⏸ 挂起（2026-12-31 用户定：告警相关统一挂起，等真机部署时研究怎么对接 AstrBot）；仅接口留位，不做实现 |
| 上游需求 | [BR-7 健康与告警](../requirements/v2.md#br-7-健康与告警)（BR-7.9 / BR-7.10） |
| 主方案 | [BR-7 健康与告警技术方案](br-07-health-alerting.md) §1「通知通道」、§5「告警分级与去重」、§7「历史值」 |
| 对应待办 | `docs/todo.md` I-8（agent 转发形态：远期，仅接口留位） |
| 代码现状 | **尚未实现**；本文件只定接口留位口径，不改任何 Go 代码 |
| 日期 | 2026-12-31 |

## 1. 定位与边界

### 1.1 是什么

agent 转发通道 = 在现有「直投型」通知通道之外，预留一个**把告警交给外部/同机 agent 进程处理**的 `Notifier` 适配器（`kind = agent`，`Name() = "agent"`）。

| 通道形态 | 谁做决策 | 行为 |
|---|---|---|
| `astrbot`（已落地，当前搁置） | 中枢 | 把 `FormatAlertText(msg)` 直投 AstrBot 的 `POST /api/im/message`，不经过 LLM、不耗 token |
| `webhook`（接口已存在 `WebhookNotifier`，未接线到配置） | 中枢 | 把固定 JSON 发到通用 webhook（飞书/企微等） |
| **`agent`（本文件，仅留位）** | **agent** | 中枢只负责「把告警事实投递给 agent 并拿到受理回执」；**怎么归因、发给谁、是否升级由 agent 决定**，中枢不解释 agent 的决策 |

一句话：**直投通道是「格式化 + 投递」，agent 通道是「投递事实 + 交由 agent 决策」**。中枢与 agent 之间是单向通知（中枢 → agent），不是双向控制通道。

### 1.2 什么场景才需要它

只有出现下面这些诉求时才值得启动实现（见 §4）：

- **LLM 告警归因**：告警 `detail` 只够描述现象（如「出网不可达」「待整理滞留」），需要联合 `probe_record` 历史、`alert_state`、任务状态判断根因，再由 agent 生成可读结论。
- **多通道分发 / 值班升级**：同一个告警需要按级别路由到不同会话/人（critical 值班群 + 电话、warning 群、info 归档），且未认领的 critical 要升级。
- **聚合与降噪**：一次故障会连带多个 dedupe key，需要 agent 侧合并成一条人读得懂的消息。
- **用户明确指定接某个 agent 平台/服务**（本机小服务、LLM agent 框架、或另一台机器上的网关）。

### 1.3 明确不做（边界）

- **本轮不做任何实现**：不新增配置结构体、不新增适配器、不改 `prepareNotifiers`、不改 `verify` 断言。本文件只把接口位置、键名、契约写死，避免将来实现时反复改设计。
- **不做双向控制**：agent 不能通过这个通道反向操作中枢（切代理节点、挂起队列、改配置、ack 告警）。若将来需要，另立需求（BR 编号 + 自己的鉴权与审计）。
- **不替代现有通道，也不作为唯一通道**：BR-G2 要求「告警通道自身失效也要可见」，agent 通道本身也可能挂；直投通道（astrbot / webhook）作为兜底必须保留。
- **中枢不等待 agent 的推理结果**：中枢只等 HTTP「已受理」响应（2xx），不等 agent 的 LLM 输出或最终送达结果。
- **不引入新的推送编排**：去重（BR-7.8）、恢复通知（BR-7.7）、重试（3 次带退避）、留痕（`notify_log`）全部复用 `internal/health` 现有逻辑，不另起一套。

## 2. 接口留位

### 2.1 现有结构如何容纳 `agent` 通道（留位依据）

现状（`internal/health/health.go`，只读引用，不修改）：

```go
// Notifier 通知通道适配器（BR-7 §1）。kind: webhook | agent（预留）| fake
type Notifier interface {
    Name() string
    Send(ctx context.Context, msg Message) error
}

type Message struct {
    Level     string // critical | warning | info
    DedupeKey string
    Title     string
    Detail    string
}

func (m *Manager) Raise(ctx context.Context, a Alert) (bool, error)   // alert_state open 去重 + notify
func (m *Manager) Resolve(ctx context.Context, dedupeKey, title, detail string) (bool, error) // critical/warning 也通知（Title 加 "[恢复] " 前缀）
func (m *Manager) notify(ctx context.Context, msg Message) (bool, error) // 逐通道 maxRetry=3 次 + retryBackoff + 写 notify_log；逐通道独立，互不阻塞
func (m *Manager) Broadcast(ctx context.Context, msg Message) (int, error) // 测试消息，发给所有已构造通道
func (m *Manager) Notifiers() []string
func (m *Manager) NotifierAvailable(ctx context.Context) bool // 最近一条 notify_log 的 ok（BR-7.10 健康页可见）
```

容纳方式（留位结论）：

- **不新增接口**：`agent` 通道就是 `Notifier` 的一个新实现（建议 `internal/health/agent.go`，`AgentNotifier`，`Name() = "agent"`），构造签名 `NewAgentNotifier(cfg AgentConfig) *AgentNotifier`，与 `AstrBotNotifier` 同形。
- **不改 `Manager` / `Alerter`**：`Manager.Raise` / `Resolve` / `notify` / `Broadcast` / `notifiers []Notifier` 切片天然支持新增通道（切片遍历即扇出），无需改状态机。
- **不改 `alert_state` / `notifier` / `notify_log` 表结构**：`notifier` 表 `kind` 注释已含 `agent`；`notify_log.notifier` 写 `"agent"`；不新增列（见 2.3 合约）。
- **`Message` 预留可选扩展字段**（实现时再加，零值向后兼容，现有通道渲染不变）：`Event string`（`alert` / `resolved` / `test`）、`FirstSeenAt time.Time`、`OccurredAt time.Time`。`Resolve` 目前只能靠 `Title` 的 `"[恢复] "` 前缀区分，实现期应给 `Event = "resolved"` 显式赋值，而不是靠解析前缀。
- **可重试判定预留钩子**：`notify` 目前对所有 error 一视同仁重试 3 次。实现期如需「4xx 永久失败不重试」，用可选错误接口 `type Retryable interface { Retryable() bool }`（或 `Permanent`）在 `notify` 里判定；**不改变现有通道的默认重试行为**（无该接口的 error 一律视为可重试）。

### 2.2 配置字段留位（`notifier.agent.*`）

建议键名与默认值（`deploy/config.example.yaml` 的 `notifier:` 段下新增 `agent:` 子段；默认关闭 → 对现有行为零影响）：

| 键 | 类型 | 默认值 | 含义 |
|---|---|---|---|
| `notifier.agent.enabled` | bool | `false` | 通道开关。默认关闭；缺配置时 **不构造通道、不报错** |
| `notifier.agent.endpoint` | string | `""` | agent 受理告警的 HTTP 入口（建议 `POST`，如 `http://127.0.0.1:xxxx/alerts`）。留空则视为未就绪，跳过并记日志 |
| `notifier.agent.api_key` | string | `""` | 鉴权 Key（`Authorization: Bearer <key>`）。留空则从凭据库读（credential 名建议 `agent_relay_api_key`，与 `astrbot_api_key` 同模式）；两者都没有 → 跳过并记日志 |
| `notifier.agent.timeout_sec` | int | `10` | 单次投递超时（秒）。建议上限 30s（agent 侧应先 2xx 受理、异步处理） |
| `notifier.agent.min_level` | string | `"warning"` | 只把 ≥ 该级别的告警投给 agent（`critical/warning/info` 从高到低）；默认 `info` 不投 |
| `notifier.agent.route_hint` | string | `""` | 可选原样透传的路由提示（如 `prod-oncall`），**中枢不解释其语义**，agent 自行决定 |

对应 Go 配置留位（实现时写入 `internal/config/config.go`，此处仅为口径声明，**现在不写代码**）：

```go
// Notifier 是外部通知通道配置（BR-7 §1）。
type Notifier struct {
    AstrBot AstrBot `yaml:"astrbot" json:"astrbot"`
    Agent   Agent   `yaml:"agent" json:"agent"` // 预留：远期 agent 转发通道（默认关闭）
}

type Agent struct {
    Enabled    bool   `yaml:"enabled" json:"enabled"`         // 默认 false
    Endpoint   string `yaml:"endpoint" json:"endpoint"`       // 留空 = 未就绪（跳过）
    APIKey     string `yaml:"api_key" json:"api_key"`         // 留空读凭据库 agent_relay_api_key
    TimeoutSec int    `yaml:"timeout_sec" json:"timeout_sec"` // 默认 10
    MinLevel   string `yaml:"min_level" json:"min_level"`     // 默认 "warning"
    RouteHint  string `yaml:"route_hint" json:"route_hint"`   // 可选，原样透传
}
```

默认值与脱敏（实现期同 `AstrBot` 的处理方式）：`Default()` 里 `Agent{Enabled:false, TimeoutSec:10, MinLevel:"warning"}`；`ApplyDefaults` 对 `TimeoutSec<=0`、`MinLevel==""` 补默认；`ForDump`/脱敏视图把 `Agent.APIKey` 置 `"***"`。

配置接线口径与 AstrBot 一致（`internal/server/notify.go` 的 `prepareNotifiers`）：`enabled=true` 才尝试构造；缺 `endpoint` 或取不到 Key 时 `log.Printf("notify: agent 通道…跳过")` 后跳过，**不报错、不写 `notify_log` 失败记录、不进入 `notifiers` 列表**（因此 `Broadcast`/测试消息也不会碰它）。

### 2.3 接口契约（留位）

**投递请求**（`AgentNotifier.Send(ctx, msg)`）：

- 方法与地址：`POST {notifier.agent.endpoint}`，`Content-Type: application/json`，`Authorization: Bearer <api_key>`。
- 请求头：
  - `Idempotency-Key: <dedupe_key>:<event>:<first_seen_at|resolved_at>` —— agent 侧据此做幂等，重复投递只处理一次。
  - `X-PandaNexus-Route: <route_hint>`（`route_hint` 非空时）。
- 请求体（`version: 1`，字段只增不改）：

```json
{
  "version": 1,
  "id": "probe:emby:alert:2026-12-31T01:02:03Z",
  "event": "alert",                  // alert | resolved | test
  "level": "critical",               // critical | warning | info
  "dedupe_key": "probe:emby",         // 沿用现有去重键命名空间（probe:<target> / cross_validate:* / netdisk:115_rate_limited / transfer:crosspan_failed / organize:inbox_stuck）
  "title": "Emby 不可用",
  "detail": "…",                     // 同现有 Message.Detail（含取值来源/时间等）
  "first_seen_at": "2026-12-31T01:02:03Z",
  "occurred_at": "2026-12-31T01:02:03Z",
  "attempt": 1,
  "source": "pandanexus"
}
```

**响应语义**：

| 响应 | 中枢判定 |
|---|---|
| `2xx`（建议 `202 Accepted`） | 已受理 = 成功（**不代表已送达最终用户**） |
| `408` / `429` / `5xx` / 网络错误 / 超时 | 可重试（走 `Manager.notify` 的 3 次退避） |
| 其他 `4xx`（`400/401/403/404/422`） | 永久失败，不重试（需 §2.1 的可重试判定钩子；实现前一律按现有 3 次重试，不改变现状） |

**超时 / 重试 / 去重**：

- 超时：`notifier.agent.timeout_sec`（默认 10s）作为 `http.Client.Timeout` 与单次 `ctx` 预算；重试的总预算受 `Send` 的 `ctx` 约束。
- 重试：复用 `Manager.notify` 的 `maxRetry = 3` + `retryBackoff(try)`（测试可用 `SetRetryBackoff` 覆盖）；**不新增「agent 专用重试次数」配置**。
- 去重（两层）：
  1. 告警层：`alert_state` 状态机 `open → resolved`，同一 `dedupe_key` 在 open 期间不重复推（BR-7.8，已落地，agent 通道自动继承）。
  2. 投递层：`Idempotency-Key` 头（`<dedupe_key>:<event>:<first_seen_at|resolved_at>`）；alert 与 resolved 的键不同，重试同一条消息的键相同。
- 留痕：`Manager.notify` 为每个通道各写一条 `notify_log`，agent 通道的 `notifier = "agent"`、`dedupe_key/level/title/attempts/ok/error` 沿用现有列（不增列）；失败时 `error` 写 HTTP 状态码或网络错误文本（如 `health: agent 返回 HTTP 503: …`）。
- 可见性：`NotifierAvailable` 目前只看全表最近一条 `notify_log`（多通道并存时会互相影响，留有已知边界）；实现期建议补 `NotifierAvailableFor(ctx, name)` 并在健康页按通道展示「通知通道不可用」（BR-7.10），**不破坏现有 `NotifierAvailable` 签名**。
- 降级：agent 通道失败**不阻塞**其他通道 —— `notify` 已逐通道独立重试并 `continue`，`anyOK` 语义不变。

### 2.4 不破坏当前行为的约束（硬性）

1. `notifier.agent.enabled` 默认 `false`；`config.yaml` 不改时，`prepareNotifiers` 构造出的 `notifiers` 列表与现在完全一致（只有已启用的 astrbot，或空）。
2. 缺 `endpoint` / 缺 Key → **跳过并记日志**，不报错、不重试、不写失败 `notify_log`（对齐 AstrBot「缺 Key 或缺 umo 时跳过并记日志」口径）。
3. 未启用/未就绪的 agent 通道不参与 `Broadcast`（测试消息），`/api/v1/notify/channels` 的 `active` 不出现 `agent`。
4. `Notifier` 接口签名、`Manager.Raise/Resolve/Broadcast/Notifiers` 签名、`alert_state`/`notifier`/`notify_log` 表结构**均不因留位而改动**。
5. `config.example.yaml` 里 agent 段必须写全默认值并带注释说明「默认关闭」；现有 `notifier.astrbot` 段不改语义。
6. 不新增对外 HTTP 接口；不新增后台常驻协程（agent 通道只是 `Send` 时的出站 HTTP）。

## 3. 与现有通道的关系与选择矩阵

`Manager.notifiers` 是切片（`[]Notifier`），**机制上天然支持扇出**：`notify` 遍历所有已构造通道，逐个重试、逐个写 `notify_log`，任一成功即 `anyOK`。是否真的同时开多个通道是**配置与策略问题**。

| 诉求 | `astrbot` 直投 | `webhook`（飞书/企微等） | `agent` 转发 |
|---|---|---|---|
| 最低成本把告警推到微信/QQ | ✅ 主力（当前搁置，代码就绪） | ✅ 需接线配置 | ❌ 多一跳、多依赖 |
| 无需 LLM、确定性格式 | ✅ 不经 LLM、不耗 token | ✅ | ❌ agent 可能慢/不确定 |
| LLM 归因、聚合降噪 | ❌ | ❌ | ✅ 唯一适合 |
| 按级别/值班多通道路由、升级 | ❌ | 部分（按 kind 固定） | ✅ |
| 通道自身故障可见 | ✅ `notify_log` | ✅ `notify_log` | ✅ `notify_log` |
| 兜底（agent 挂了仍要出告警） | ✅ | ✅ | ❌ 自身就是通道 |

选型矩阵（建议口径，最终由用户定，见 §5）：

| 场景 | 建议组合 |
|---|---|
| 只用直投，不做决策 | 只开 `astrbot`（当前状态）或只开 `webhook` |
| 需要 agent 决策/分发，且能接受 agent 单点 | **只开 `agent`**，agent 自己负责最终投递 |
| 需要 agent 决策 + 保留兜底 | `agent` 为主 + `astrbot`/`webhook` 作为**降级兜底**（同一条告警双投，需接受重复消息或由 agent 侧去重） |

**同一告警是否扇出到多个通道**：

- 机制：支持（`notifiers` 切片）。
- 策略建议：**默认不双投**。agent 与直投通道同时开会造成同一告警重复送达最终用户（除非 agent 侧按 `Idempotency-Key`/`dedupe_key` 去重）；若以 agent 为主通道，应把直投通道定位为「agent 不可用时的兜底」，并在实现期考虑「主通道成功则兜底跳过」或仅 critical 双投这类策略。**这个策略拍板留给用户（§5 未决）**；本文件只保证接口上两种形态都能配出来。

## 4. 何时可以启动实现

### 4.1 触发条件（全部满足才开工）

1. **用户明确要求**实现 agent 转发，并已选定 agent 承载方（见 §5 未决第 1 条）与鉴权授权方式（未决第 2 条）。
2. **告警通道已解冻**：当前 `notifier.astrbot.enabled=false`（2026-12-30 用户决定搁置）；agent 通道作为替代/并列，须先有用户明确「通道启用」的决定，而不是在通道搁置期单独实现又不发。
3. **agent 侧有稳定 HTTP 入口**且能对协议给出口头/书面确认（`version: 1` 请求体 + 幂等键 + 2xx 受理语义）。
4. **降级兜底已定**：至少有一个直投通道（astrbot 或 webhook）可在 agent 故障时接管，或用户明确接受「agent 挂了只落库不外发」。
5. 已确认「是否把 `probe_record` 历史等上下文随告警带给 agent」的口径（未决第 9 条）——不外带就不用改投递体。

### 4.2 实现时需要动的文件清单

| 文件 | 改动 |
|---|---|
| `internal/config/config.go` | `Notifier` 加 `Agent Agent`；新增 `type Agent struct`；`Default()`/`ApplyDefaults` 补默认（`TimeoutSec=10, MinLevel="warning"`）；脱敏把 `Agent.APIKey` 置 `***`（`ForDump`） |
| `deploy/config.example.yaml` | `notifier:` 下新增 `agent:` 段（全字段 + 默认值 + 注释）。⚠️ 实现前需先清理该文件第 105 行现存的 `<<<<<<< HEAD` 冲突残留标记（与本次留位无关，属现存问题） |
| `internal/health/agent.go`（新建） | `AgentConfig`、`AgentNotifier`、`NewAgentNotifier(cfg)`、`Name()`（返回 `"agent"`）、`Ready()`（endpoint + key 齐）、`Send(ctx, msg)`（POST + Bearer + `Idempotency-Key` + `X-PandaNexus-Route` + JSON body；错误按状态码区分） |
| `internal/health/health.go` | （可选）`Message` 增 `Event`/`FirstSeenAt`/`OccurredAt` 可选字段；`Resolve` 填 `Event="resolved"`；可重试判定钩子；`NotifierAvailableFor(ctx, name)` |
| `internal/server/notify.go` | `prepareNotifiers` 加 agent 分支（缺配置跳过日志）；`notifyChannels`/`handleAPINotifyChannels` 增加 agent 条目（不回显 Key，`key_source` 同 astrbot 口径） |
| `cmd/pandanexus/notify.go` | （可选）`notify set-key` 支持写入 `agent_relay_api_key`；`notify test` 复用 `Broadcast` 无需改 |
| `internal/health/agent_test.go`（新建） | 离线单测（见 4.3） |
| `cmd/pandanexus/verify.go` | `verifyBR7` 追加离线断言（见 4.3） |
| `docs/tech/br-07-health-alerting.md` | §1 增加 agent 通道「已落地」小节；未决问题勾掉「agent 转发的具体形态」 |
| `docs/tech/verify-offline.md` | 更新断言计数与 BR-7 断言清单 |
| `docs/todo.md` | I-8 标完成/挂起说明与部署记录 |
| 健康页模板（如 `internal/server/*.html`） | 若展示 agent 通道状态（可选，按实现期决定） |

### 4.3 要补的离线断言（verify 口径 + 单测）

`pandanexus verify` 用假适配器，不联网、不写生产库；agent 通道断言用 `httptest.NewServer` 或注入 `Client`/`PostFunc` 的假通道完成：

1. **默认关闭不改变现状**：`config.Default()` 中 `Notifier.Agent.Enabled == false`、`TimeoutSec == 10`、`MinLevel == "warning"`；agent 默认关闭时 `prepareNotifiers` 不构造 agent，`Notifiers()` 与现有一致。
2. **缺配置跳过**：`enabled=true` 但 `endpoint` 为空（或 Key 取不到）→ 不构造通道、不报错、`notify_log` 无 agent 失败记录。
3. **投递契约**：假 agent 收 1 次 `POST`，校验 `Authorization: Bearer …`、`Idempotency-Key`、`X-PandaNexus-Route`（配置时）与 body 的 `version=1/event=alert/level/dedupe_key/title/detail/first_seen_at/occurred_at/source`。
4. **去重继承**：同一 `dedupe_key` open 期间再次 `Raise` 不再投递（假 agent 只收到 1 次，BR-7.8）。
5. **恢复通知**：`Resolve` 后假 agent 收到 `event=resolved`（critical/warning），其 `Idempotency-Key` 与 alert 不同（BR-7.7）。
6. **重试与留痕**：假 agent 连续 500 / 超时 → `attempts=3`、`notify_log` 一条 `notifier="agent" ok=0`、`error` 含 HTTP 状态/超时文本；`NotifierAvailable()` 为 false（BR-7.10）。
7. **永久失败不重试**：假 agent 返回 400（配可重试钩子后）→ `attempts=1`。
8. **通道互不阻塞**：agent 失败时并行 fake/astrbot 通道仍成功收到消息；agent 成功时不受其他通道失败影响。
9. **级别过滤**：`info` 低于 `min_level=warning` 不投 agent；`critical`/`warning` 投递。
10. **测试消息不碰未就绪通道**：`Broadcast` 只在 agent 已启用且就绪时投递；未就绪时 `active` 不含 `agent`。
11. **脱敏**：配置快照（`ForDump`）/`/api/v1/notify/channels` 不回显 `agent.api_key` 明文（显示 `***` 或仅 `key_source`）。

## 5. 仍然未决的问题（留给用户决策，本文件不拍板）

- [ ] **选哪家 / 哪种 agent 承载**：自建同机小服务、LLM agent 框架、挂在 AstrBot 上的 LLM 插件、还是另一台机器/网关？本文件只定义 HTTP 契约，不绑定实现方。
- [ ] **谁授权、凭据怎么管**：agent 的 Key 由谁签发/授权、是否复用凭据库 `agent_relay_api_key`（与 `astrbot_api_key` 同模式）、轮换与撤销流程、agent 侧权限边界。
- [ ] **扇出策略**：同一告警是否同时投 agent + astrbot/webhook（会重复送达）？谁是主通道、谁是兜底？是否只对 critical 双投？主通道成功时是否跳过兜底？
- [ ] **`min_level` 默认值**：`info` 级是否也要发给 agent（默认为 `warning`，即 info 不投）？
- [ ] **是否需要 agent 回执（ack）/认领状态**回写中枢（健康页显示「已认领」）？是否要值班升级/静默（silence/snooze）能力？
- [ ] **投递内容与上下文**：是否把 `probe_record` 历史、`alert_state` 首次发现时间、任务状态等随告警带给 agent（数据量与内网边界）；agent 决策后的最终消息模板由谁定（中枢给模板还是 agent 自拟）。
- [ ] **是否复用 `notifier` 表**：现在 astrbot 走 `config.yaml` + 凭据库，`notifier` 表（`kind` 注释已含 `agent`）实际未接线；agent 通道是继续只走 config.yaml，还是把 `notifier` 表接起来（二选一，实现前定）。
- [ ] **agent 自身故障的可见性**：agent 是否纳入健康页「应用单元」、是否要单独探测 agent 存活（心跳）？还是只靠 `notify_log` 的失败留痕。
- [ ] **协议长期演进**：`version: 1` 的 JSON 契约是否需要落成独立 schema/OpenAPI 文件供 agent 侧引用？是否接受 4xx 不重试语义（需改 `notify` 的重试判定）。
- [ ] **双向能力**：agent 是否需要反向操作中枢（切节点/挂起队列/改配置）——本文件明确**排除在 agent 转发通道之外**；若要做需另立需求单与独立鉴权审计。
