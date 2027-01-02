# PandaNexus 影音中枢 · 技术方案（整合版）

| 项 | 内容 |
|---|---|
| 版本 | v1.0（整合重排版） |
| 日期 | 2026-12-31 |
| 状态 | 现行，反映 xibei16g 真实部署（commit 以 `git log` 为准） |
| 读者 | 后端、前端（对接 API/页面数据）、运维 |
| 上游 | 需求见 [../requirements/prd.md](../requirements/prd.md)（原型依据）、[../requirements/v2.md](../requirements/v2.md)（业务基线） |
| 细化文档（按模块） | [architecture.md](architecture.md)（系统全景）、[cross-cutting.md](cross-cutting.md)（横切约定）、[br-01-resource-discovery.md](br-01-resource-discovery.md) ~ [br-12-migration.md](br-12-migration.md)、[br-03-classify-rules.md](br-03-classify-rules.md)、[br-05-trusted-proxies.md](br-05-trusted-proxies.md)、[br-05-workplan.md](br-05-workplan.md)、[br-05-playback-drill.md](br-05-playback-drill.md)、[br-07-agent-relay.md](br-07-agent-relay.md)、[br-08-emby-api-probe.md](br-08-emby-api-probe.md)、[emby-libraries.md](emby-libraries.md)、[strm-local-validation.md](strm-local-validation.md)、[strm-verify-runbook.md](strm-verify-runbook.md)、[verify-offline.md](verify-offline.md) |

---

## 1. 技术目标与约束

| 目标/约束 | 说明 | 现状 |
|---|---|---|
| 单用户、低内存（8G 盒子目标） | 中枢内存预算 ≤300MB；当前 xibei16g RSS ~38MB | ✅ |
| 零构建链 | Go 后端 `html/template` SSR + 原生少量 JS（`T-2.6`）；无 Node/前端框架 | ✅ 现行；原型阶段可改，但需另立实现方案 |
| 部署简单 | 两个进程（中枢 + 入口网关），systemd 托管，SQLite 单文件 | ✅ |
| 凭据不泄露 | AES-GCM 加密落盘，日志/报告/快照/页面不回显 | ✅ |
| 播放与中枢解耦 | gateway 独立进程承接 `/emby`、`/play`；`.strm` 不受中枢故障影响 | ✅ |
| 数据可迁移 | SQLite + 媒体目录 + Emby 配置目录 + config 可整体搬运；frp 入口可平移 | ✅ 工具就绪（BR-12 挂起） |
| 故障可见 | 巡检 + 告警落库 + 页面可见；外发（AstrBot）通道已编码但 `enabled:false` | 🟡 外发未启用 |
| 无实时推送 | 全部刷新式（表单 POST→303 重定向 / 手动刷新）；无 WebSocket/SSE | ✅ 约定 |
| Windows 交叉构建 | `GOOS=windows GOARCH=amd64 go build`（路径处理用 `filepath`） | ✅（`cross-cutting.md` T-1.4） |

---

## 2. 总体架构

### 2.1 进程与网络拓扑（当前=xibei16g；迁盒子后 frpc 平移）

```
                                 ┌──────────────────────── ☁ 115 CDN（直链，302 目标）──────────────────────┐
                                 │                                                                    ↑
 客户端(Emby/第三方)/浏览器       │        播放流（直链，不经中枢）                                     │
        │                        │                                                                    │
        ▼                        │                                                                    │
   公网入口                      │                                                                    │
   · 现网: 103.39.66.167:60725 (云商 NAT → xibei16g:8080，旧入口，配置中)                               │
   · 新入口: 134.175.163.213:60725 (frps 134.175.163.213:7000 ↔ frpc on xibei16g → 8080，已验证)        │
        │                                                                                            │
        ▼                                                                                            │
  ┌──────────────── 入口网关 gateway 0.0.0.0:8080 (X-Edge: gateway) ─────────────────┐               │
  │  /play/{pickcode} ──302──▶ 115 直链（X-Play-Mode: redirect / direct，UA 学习）    │               │
  │  /emby, /emby/*    ──反向代理（httputil.ReverseProxy，Rewrite 去前缀）──▶ 127.0.0.1:8096 (Emby) │
  │  /healthz, /api/v1/health, 其它路径 ──▶ 127.0.0.1:8081 (中枢 pandanexus)          │               │
  └──────────────────────────────────────────────────────────────────────────────────┘               │
        │                                                                                            │
        ▼                                                                                            │
  ┌──────────── 中枢 pandanexus (127.0.0.1:8081, systemd: pandanexus) ────────────┐                  │
  │ HTTP: SSR 页面 + /api/v1/* (REST) + /login /setup /logout                      │                  │
  │ Worker: 转存(单写全局串行) / 整理扫描 / 刮削(串行) / 入库(strm) / 直链检测 / 索引  │                  │
  │ Patrol: 巡检 alive 60s · function 5min · deep 10min                            │                  │
  │ Guard: 不变量 60s 周期校验                                                       │                  │
  │ SQLite (WAL) + credential(AES-GCM) + 报告/快照留存                               │                  │
  └─────────────────────────────────────────────────────────────────────────────────┘                  │
        │                                                                                            │
        ├──▶ mihomo 127.0.0.1:7890（混合代理口，控制 127.0.0.1:9090）──▶ 代理节点 ──▶ TMDB / 来源站 / 115 ─┘
        ├──▶ Emby 127.0.0.1:8096（API：系统配置/虚拟文件夹/会话/虚拟文件夹刷新）
        ├──▶ 115 网盘 API（取直链/转存/离线/配额/目录） + 夸克 Cookie API（跨盘中转）
        ├──▶ 搜盘来源（外部站点/频道，经代理）
        └──▶ Docker 容器（同机）：astrbot（127.0.0.1:6185，通知通道，当前未启用）、webquery（127.0.0.1:5280）
```

**机器实测事实（2026-12-31）**
- xibei16g：`172.16.0.13/12`（ens17，出口 NAT IP `103.39.66.167`），docker0 `192.168.0.1/20`；监听：`0.0.0.0:8080`(gateway)、`127.0.0.1:8081`(app)、`127.0.0.1:8096`(Emby)、`127.0.0.1:7890/9090`(mihomo)、`0.0.0.0:48871`→22(ssh，已声明暴露)、`127.0.0.1:6185/5280`(容器)。无 frps/frpc 以外的 frp（frpc 在 xibei16g）。
- frps：`134.175.163.213:7000`（frps 0.69.1，`/opt/frps/frps`，token `/opt/frps/frps.toml`，ufw 放行 60725/tcp）；frpc：`/etc/frp/frpc.toml`（`local_port=8080`，`remote_port=60725`，token 文件）。
- 来源范围：`docs/tech/br-01-resource-discovery.md:106` 共 16 个启用来源（tg-channel / site 等），`README.md:23` 说 8 个（口径冲突以 `GET /api/v1/sources` 与 config 为准——实际 config 是 16 个）。
- 媒体库：`/opt/pandanexus/media`（视频 6 目录 + 入口 `pandanexus-media`），Emby 库根路径 `/opt/pandanexus/media`（与宿主一致）；`.strm` 写 `<入口>/play/<pickcode>`（redirect）。
- 入口当前状态：旧 NAT `http://103.39.66.167:60725` 仍在服务且 `config.yaml` 指向它；新 frp 入口 `http://134.175.163.213:60725` 已验证 `/healthz` 200、`/api/v1/health` 200、`/emby/System/Info/Public` 200、`/play/…` 302 → 115 直链、经入口起播 204；切换动作（改 `server.base_url` + 重启 app/gateway）尚未执行，需在迁盒子前做。
- 115 云下载（磁力/种子的离线）已切到「保留目录结构」模式（`remove_way=2`，任务 ID `572121929637280913`，状态 Success）；aid/cid 在运行日志中。

### 2.2 代码结构与职责

```
cmd/
  pandanexus/        # 主二进制：serve（页面+API+worker+patrol）、migrate（迁移）、verify（端到端验证脚本）等
internal/
  server/            # HTTP 路由注册与业务 handler（SSR 页面 + /api/v1 JSON + 登录/会话/网关/播放 302/emby 刷新/健康/元数据/整理/转存/代理/容量/暴露面/报告/快照）
  gateway            # 入口网关（独立进程，同包内 Gateway API；go build 产出 pandanexus gateway 或独立 cmd）
  store/             # SQLite：schema.sql + 迁移 + 数据访问（media_item/strm_link/transfer_*/organize_*/metadata_*/source/search_*/probe/alert/notifier/invariant/proxy/capacity/exposure/report/snapshot/session/account 等）
  auth/              # 账号、口令哈希、会话、登录限速（login_log/session/account）
  config/            # config.yaml 解析与校验
  search/            # 搜盘来源（source 适配：tg-channel/site）、检索、粘贴解析、上游变更
  transfer/          # 转存/跨盘/离线任务引擎（幂等、重试、子任务、限速冷却）
  organize/          # 整理：识别/匹配/分类规则/移动重命名/剧集归并/未识别重匹配
  metadata/          # 刮削：TMDB（主源）/nfo 与图片落盘/缺失记录/锁定字段/重刮
  library/           # 库索引：media_item、strm_link、.strm 原子写、条目状态机
  playback/          # 播放：/play/{pickcode} 换链、UA 学习、direct/redirect 判定、起播预热
  embyclient/        # Emby API 客户端（System/Configuration、VirtualFolders、Sessions、VirtualFolders refresh、authdb 检测）
  netdisk/           # 网盘：netdisk/p115（扫码、目录、取链、转存、离线、配额、删除）、netdisk/quark（Cookie、转存、直链、删除）
  proxy/             # mihomo 客户端（控制 9090）：节点组/节点健康/切换/探活/自愈/订阅刷新
  probe/             # 探针（alive/function/deep）+ probe_record
  patrol/            # 巡检调度（60s/5min/10min）与告警评估
  health/            # 健康聚合、应用单元、通知通道、暴露面
  guard/             # 不变量守护（INV-1..4，60s；运行期转码证据）
  capacity/          # 容量与配额（115/夸克/宿主盘/库索引）
  report/            # 报告生成/回看/导出 + 留存策略
  snapshot/          # 配置快照与 diff
  onboard/           # 客户端接入页数据（地址/二维码/片段）
  strm/              # .strm 解析、路径映射、URL 编解码
  httpclient/        # 出网 HTTP Client（经代理口；超时/重试约定）
  linkprovider/      # 直链提供者（115 取链）
  ratelimit/         # 速率/冷却门控（风控优先）
  fakecdn/           # 离线验证用假 CDN
  playbackdrill/     # 播放降级演练（BR-5 / V-4）
web/                  # SSR 模板与静态资源（html/template + 原生 JS）
deploy/               # systemd unit、config.example.yaml、mihomo 配置、rules、迁移/回滚脚本
docs/                 # 需求/技术/设计/交付
```

> 入口网关有两种观察方式：`cmd/gateway`（独立二进制）或 `pandanexus gateway` 子命令；线上以 `pandanexus-gateway.service` 运行为准（详见 §11.1）。路由注册见 `internal/server/gateway.go` 与 `internal/server/routes*.go`。

### 2.3 调用链与失败语义（关键不变量落点）

| 链路 | 编码点 | 失败语义 |
|---|---|---|
| INV-1 Emby 不刮削 | `embyclient` 只读配置/会话/库，不写 LibraryOptions；刮削由 `metadata` 落 nfo 并写 Emby 媒体目录 | 破坏 → critical 告警 |
| INV-2 禁止转码 | 入库/直链提供 115 原文件；Emby 转码只靠会话观察记录证据，不主动触发 | 破坏 → critical |
| INV-3 元数据经代理出网 | `metadata` 出网 → mihomo `127.0.0.1:7890`；出网不可达 ≠ 空元数据：先 `proxy/recover`，失败则整队 `suspended_network` 并告警；连续 2 次失败判破坏（`invariant_check`） | 告警；不写空元数据 |
| INV-4 统一入口 | 客户端 `.strm` 写入口地址；Emby 原生 8096 只绑定回环；暴露面含 `emby native 127.0.0.1:8096` | 破坏 → critical |
| 播放不连带 | `/play/{pickcode}` 由 gateway 独立处理，直链来自本地库（或按 pickcode 现取），不经中枢页面/worker | 中枢故障时仍可播（降级） |
| 元数据缺失不阻塞 | 刮削失败写 `metadata_missing(kind)`，条目仍可入库 | `kind=not_found|fetch_error|write_error|unknown` |

---

## 3. 数据模型（SQLite · `internal/store/schema.sql`）

- 数据库：SQLite 单文件（WAL），默认 `/opt/pandanexus/data/pandanexus.db`；schema 由 `internal/store/schema.sql` + DDL 增量（`ext_*.go`）迁移；`migrate` 子命令处理数据迁移（含 Emby 进度/路径）。
- 加密：`credential` 表存密文（AES-GCM，密钥来自配置/环境）；`account_cooldown` 限速状态。
- 约定：时间统一 UTC（或本地带时区；页面上本地化展示）；JSON 列存扩展属性。

### 3.1 表清单与用途

| 域 | 表 | 用途/关键字段（UI 相关） |
|---|---|---|
| **媒体与库** | `media_item` | 条目主表：标题、年份、类型（movie/tv/动漫等）、分类、`state`（待识别/已识别/已整理/已刮削/已入库/降级/失效）、TMDB、路径、入库时间 |
| | `strm_link` | `.strm` 索引：pickcode、路径、条目、`kind`（mode）、校验结果（ok/link_invalid/resource_deleted/unknown）、最近检测 |
| | `library_index_task` | 库索引构建任务（产出库索引） |
| | `organize_task` | 整理任务：源路径/目标路径/状态（pending/parsing/matching/moving/done/unmatched/failed）/原因 |
| | `organize_rule` | 分类规则（10 条 + 排序/关键词/kind/目标目录名） |
| | `unmatched_item` | 未识别条目（路径/文件名/原因/状态），支持人工重匹配 |
| **刮削** | `metadata_task` | 刮削任务（条目/TMDB/语言/状态 done/missing/failed/suspended_network/耗时/原因/时间） |
| | `metadata_locked_field` | 字段级锁定（人工修正）：条目、字段、值、来源 manual、锁定时间 |
| | `metadata_missing` | 缺失记录：条目、条目类型、`kind`（not_found/fetch_error/write_error/unknown）、原因、时间 |
| | `scrape_stat` | 刮削统计（命中率等） |
| **发现** | `source` | 搜盘来源配置：name/type/支持渠道/启停/健康状态/连续失败/最近成功/最近失败原因/最近检查 |
| | `search_request` | 检索历史：关键词/筛选/耗时/结果数/各源状态 |
| | `search_result` | 每次检索命中的条目（标题/来源/类型/清晰度/大小/时间/提取码/落地方式/已在库标记） |
| | `upstream_notice` | 上游变更提示：时间/仓库/类型（新增源/移除源/修复源）/插件/标题/commit/采纳状态 |
| | `landing_record`（`internal/store/landing.go` 建表） | 入库/落地历史（手动粘贴来源等） |
| **网盘与凭据** | `credential` | 加密凭据（115/夸克 Cookie、AstrBot Key 等）：提供方、密文、状态（ok/auth_invalid/rate_limited）、最近检查 |
| | `account_cooldown` | 账号级冷却/限速状态 |
| **转存** | `transfer_task` | 转存任务：类型（share/crosspan/offline）、state（pending/running/done/failed/rate_limited/auth_invalid）、链接、目标目录、尝试次数、耗时、失败原因 |
| | `transfer_subtask` | 子任务：文件、大小、进度（uploaded_parts/total_parts）、状态（pending/done/failed/skipped）、原因 |
| | `transfer_record` | 转存历史/记录（落地记录） |
| **运维** | `probe_record` | 探测样本：时间、目标、类型（alive/function/deep）、结果（ok/fail/no_signal）、耗时、详情、raw |
| | `alert_state` | 告警：级别 critical/warning/info、状态 open/resolved、标题、详情、去重键、对象、首次/恢复时间 |
| | `br7_state` | BR-7 巡检状态聚合（最近探测/无信号/首次失败等） |
| | `notifier` / `notify_log` | 通知通道配置（AstrBot：enabled、url、umo、key 绑定状态等）/ 推送留痕（成功失败） |
| | `invariant_check` / `invariant_state` | 不变量校验记录（INV-1..4、判定、API/字段/取值/时间）/ 当前状态 |
| | `invariant_audit`（`ext_*`） | 不变量初始化/审计留痕 |
| | `emby_sync_audit` | Emby 同步审计（库刷新/变更） |
| | `proxy_node_state` | 代理节点健康（节点/组/可用/耗时/检查时间/详情） |
| | `proxy_switch_log` | 代理切换记录（组/从/到/原因/时间） |
| | `capacity_snapshot` | 容量快照（目标/总量/已用/剩余/百分比/来源/信号/详情/采集时间） |
| | `exposure_item` | 暴露面清单（服务/地址/是否对外/认证状态/风险等级） |
| | `report` / `report_artifact` | 巡检报告（轮次/开始时间/耗时/结果/摘要）与导出产物（raw/摘要/大小/留存） |
| | `config_snapshot` | 配置快照（时间/SHA/内容/摘要） |
| | `retention_policy` | 留存策略（raw 7 天 / 摘要 90 天 / 总量 200MB 等） |
| | `app_setting` | 运行时设置（如 p115 目录选择的槽位值、开关等） |
| **认证** | `account` | 唯一账号：用户名、口令哈希（Argon2/bcrypt 之类，见 auth 包）、创建时间 |
| | `session` | 登录会话（token 哈希、过期 7 天、UA/IP） |
| | `login_log` | 登录尝试日志（用户名、IP、成功/失败、`locked` 是否锁定期拒绝记录、时间） |
| **迁移** | `migration_run` / `migration_check` | 迁移执行记录 / 校验（如 emby-progress 保留率、path-check 失配数） |

### 3.2 关键状态机（对应需求 §8）

- `media_item.state`: 待识别 → 已识别 → 已整理 → 已刮削 → 已入库；已入库 →（直链失效 → 降级；续签成功 → 已入库）/（资源被删 → 失效终态）。
- 整理、刮削、转存任务状态与需求 §8.2 一致；`probe_record.result=no_signal` 时不得展示 0。

---

## 4. HTTP 表面（页面 + REST API）

### 4.1 路由分层与中间件

| 层 | 路径 | 行为 |
|---|---|---|
| 网关（8080，独立进程） | `/play/{pickcode}` | 302 换链（直连 115；redirect/direct；UA 学习；`X-Play-Mode` 响应头） |
| | `/emby`、`/emby/*` | 反向代理至 Emby `127.0.0.1:8096`，Rewrite 去 `/emby` 前缀；透传 302；不动 Emby 认证 |
| | `/healthz`、`/api/v1/health` | 网关自身 + 透传中枢健康 |
| | 其余 | 反向代理至 `127.0.0.1:8081`（中枢） |
| 中枢（8081） | 页面 SSR | `GET /` `/search` `/sources` `/history` `/transfers` `/organize` `/proxy` `/metadata` `/library` `/health` `/capacity` `/onboard` `/reports` `/reports/export` `/snapshots` `/netdisk` `/login` `/setup`；页面表单 POST（303 重定向） |
| | 认证 | `POST /login`、`POST /setup`、`POST /logout`；会话 Cookie `pn_session`（HttpOnly, SameSite=Lax, 7 天）；未登录页面 → 303 `/login`，API → 401 |
| | REST API | `/api/v1/*`（JSON，需会话；`/api/v1/health` 公开） |

### 4.2 登录、会话与限速

- 首次：无账号时 `/login` 渲染「首次设置」（也可直接访问 `/setup`），`POST /setup` 创建唯一账号（用户名 + 口令 ≥8）。
- 登录：`POST /login` 校验口令；失败写 `login_log`；同账号/同 IP 15 分钟窗口真实密码错误（`locked=0`）≥5 次 → 锁定，按 `窗口 × 2^(fails-5)` 指数退避（封顶 24h）；锁定期内拒绝的尝试写 `locked=1` 且不计数、不刷新锁定起点；成功签发 `session`。
- `/emby/*` 直链 302 拦截（`internal/server/emby_play.go`）：先取调用方用户 token（`X-Emby-Token` / `Authorization: MediaBrowser Token="..."` / `api_key`），再以 `X-Emby-Token` 头携带该用户 token 查 Emby `/Items?Ids=…&Fields=Path` 验证 item 可见性并反查本库 `media_item`，命中才 302 到 `/play/<pickcode>`；无 token/无效 token/不可见返回 false 交由上游 Emby 处理（401/403）。缓存按 token 指纹隔离，正 5 分钟 / 负 30 秒，全字段读写均在互斥锁内。
- 退出：`POST /logout` 清会话。

### 4.3 REST API 清单（`/api/v1`，JSON）

> 约定：请求/响应字段 `snake_case`；错误统一 `{"error":"..."}`（或 health 的错误结构）；写操作 POST/PUT/DELETE；分页/筛选参数按各路由实现。页面表单 POST 与 API 并存（SSR 页面走表单 POST，原型走 API 即可）。

| 分组 | 方法与路径 | 说明 |
|---|---|---|
| 健康/元信息 | `GET /api/v1/health`（公开） | 中枢健康状态（status/uptime/version） |
| | `GET /api/v1/version` | 版本 |
| | `GET /api/v1/config` | 脱敏运行配置 |
| 搜索/来源 | `POST /api/v1/search` | 检索（q/type/year） |
| | `POST /api/v1/paste` | 粘贴链接解析提交 |
| | `POST /api/v1/search/rerun`、`POST /api/v1/search/history/{id}/rerun` | 重跑历史检索 |
| | `GET /api/v1/search/history` | 检索历史 |
| | `GET /api/v1/landing-history` | 落地/入库历史 |
| | `GET /api/v1/sources`、`POST /api/v1/sources/{name}/enable|disable|check` | 来源列表/启停/检查 |
| | `GET /api/v1/upstream/notices`、`POST /api/v1/upstream/{…}`（sync、adopt、notices/{id}/adopt） | 上游变更提示/同步/采纳 |
| 转存 | （页面表单 `POST /transfers`、`POST /transfers/retry`，字段 id、share_url 等） | 转存任务表 SSR 渲染 |
| 整理 | `GET /api/v1/organize/overview|tasks|unmatched|candidates|categories|rules` | 概览/任务/未识别/候选/分类对照/规则 |
| | `POST /api/v1/organize/scan`、`POST /api/v1/organize/rematch` | 立即扫描 / 提交重匹配（unmatched_id,title,original_title,tmdb_id,kind,year,language,country,genres,score） |
| | `PUT /api/v1/organize/rules` | 保存分类规则（JSON） |
| 元数据 | `GET /api/v1/metadata/overview|items|tasks|missing|locks` | 概览/条目/任务/缺失/锁定 |
| | `POST /api/v1/metadata/scrape`（media_item_id）、`POST /api/v1/metadata/scrape-all` | 重刮 / 全部重刮 |
| | `PUT/DELETE /api/v1/metadata/locks`（页面表单 POST `/metadata/lock|unlock|scrape|scrape-all`，字段 media_item_id, field, value） | 字段锁定/解锁/重刮 |
| 媒体库 | `GET /api/v1/library/overview|search|health` | 库概览/按名搜索（q）/链路健康 |
| 链路批量任务 | `GET /api/v1/library/jobs/{id}` | 校验/重生成任务进度快照（前端 3s 轮询） |
| 出网/代理 | `GET /api/v1/proxy/status` | 当前节点/组/可达性/内核版本/provider 数/健康/切换记录 |
| | `POST /api/v1/proxy/probe|recover|switch|refresh` | 探活 / 自愈 / 切换（group,node）/ 刷新订阅 |
| 健康/告警 | `GET /api/v1/health/units` | 应用单元/最近探测/告警集合（含内部 `units`、`probes`、`alerts`） |
| | `GET /api/v1/invariants`、`POST /api/v1/invariants/check` | 不变量状态 / 立即校验 |
| | `GET /api/v1/notify/channels`、`POST /api/v1/notify/astrbot/key`、`POST /api/v1/notify/test` | 通道、绑定 Key、测试发送（页面 `POST /notify/astrbot/key`、`/notify/test`） |
| | `GET /api/v1/exposures`、`POST /api/v1/exposures` | 暴露面清单/维护（service, addr, public_visible, auth_state, risk_level） |
| 容量 | `GET /api/v1/capacity` | 四目标容量快照（items 数组） |
| 网盘 | `GET /api/v1/netdisk/p115/dirs` | 115 目录列表 |
| | 页面表单 `POST /netdisk/p115/qr`、`GET /netdisk/p115/qr/status`、`POST /netdisk/p115/check|unbind`、`POST /netdisk/p115/dir`、`POST /netdisk/quark/cookie|unbind` | 扫码登录/轮询/检查/解绑/目录选择/夸克 Cookie |
| 报告 | `GET /api/v1/reports/day`（day, service）、`GET /api/v1/reports/export`（from,to,format=json|md,service） | 按日回看 / 导出 |
| 快照 | `GET/POST /api/v1/snapshots`、`GET /api/v1/snapshots/{id}`、`GET /api/v1/snapshots/diff`（a,b） | 列出/创建/读取/对比 |
| 浏览器/实验室 | （页面/内部动作按需：`/api/v1/studio/*` 不在主路由；以实际路由为准） | — |

> 说明：现行路由注册中存在页面表单 POST 与 `/api/v1/*` 两套入口（历史原因）；**原型以 `/api/v1/*` 为主**，没有对应 API 的（转存任务列表/重试、115 扫码轮询、页面级搜索结果、`GET /search` 渲染、`/organize`、`/transfers`）可先按 SSR 页面渲染数据建模，后续可按 §4.3 约定补 JSON 路由。

### 4.4 页面与数据的对应（SSR 模板 → 数据源）

> 前端实现位置（2026-12-31 暗夜机箱改版）：页面模板已从 Go 字符串常量迁移到 `internal/server/webui/pages/<页面名>.html`（`//go:embed` 嵌入二进制），由 `internal/server/webui.go` 的 `s.render` 加载并套入 `webui/layout.html`（左侧机架分组导航 + 状态/版本/巡检时间顶栏）；共享样式与原生脚本位于 `webui/static/app.css`、`app.js`，通过公开只读路由 `/static/app.css`、`/static/app.js`、`/static/favicon.svg` 提供。仍为 `html/template` SSR + 原生 JS（T-2.6），无 Node/构建链、无框架、无 WebSocket/SSE；视觉规范见 `docs/design/style-proposal/DESIGN.md`（暗夜机箱主题）。

| 路由 | 模板/处理 | 主要数据 |
|---|---|---|
| `/` | `internal/server`（页面）+ 模板 | 版本/运行时长/计数（`health`/库/任务概览） |
| `/search` | `GET /search?q&type&year&scope` | 搜盘紧凑高密度视图：有货组优先、0 条与异常源 `<details>` 折叠；每组默认前 10 条预览可展开；本地即时筛选（标题/网盘/清晰度/入库/落地 + `exact` 严格含完整关键词）；`scope=all/pan/anime` 筛来源范围；手动粘贴走 `<dialog>` 浮窗（`POST /search/paste`） |
| `/sources` | `GET /sources` | `source` 表 + `upstream_notice` + 上游同步状态 |
| `/history` | `GET /history` | `search_request`/`search_result` + `landing_record` |
| `/transfers` | `GET /transfers` | `transfer_task` + `transfer_subtask` |
| `/organize`、`?rematch=` | `GET /organize` | `organize_task`/`unmatched_item`/`organize_rule`/`media_item` 分类对照；候选来自 TMDB/整理匹配 |
| `/proxy` | `GET /proxy` | mihomo `GET /proxies`（经 9090）+ `proxy_node_state`/`proxy_switch_log` |
| `/metadata` | `GET /metadata` | `scrape_stat`/`metadata_task`/`metadata_missing`/`metadata_locked_field` |
| `/library`、`?q=` | `GET /library` | `media_item` 聚合 + `strm_link` 链路健康 |
| `/library`（302 校验/重生成） | `POST /library/links/verify`、`POST /library/links/regen`（`withAuth`） | 后台单任务串行限速，`VerifyLink`（115 换链+拉流）/ `RegenerateItemRedirect` |
| `/health` | `GET /health` | `probe_record`/`alert_state`/`invariant_state`/`notifier`/`exposure_item`/`capacity_snapshot` |
| `/capacity` | `GET /capacity` | `capacity_snapshot`（4 目标） |
| `/onboard` | `GET /onboard` | config 的 `server.base_url/lan_base_url/wan_base_url` + 二维码（由服务端绘制）+ 固定文案清单（BR-6） |
| `/reports`、`/reports/export` | `GET /reports` | `report`/`report_artifact`；导出格式 json/md |
| `/snapshots` | `GET /snapshots` | `config_snapshot`（创建时采集 config/emby 关键开关/暴露面/规则/代理订阅脱敏摘要） |
| `/netdisk` | `GET /netdisk` | `credential`（115/夸克）、`app_setting`（p115 目录槽位）、`GET /api/v1/netdisk/p115/dirs` |
| `/login`、`/setup` | `GET/POST` | `account`/`session`/`login_log` |

---

## 5. 关键流程（实现要点）

### 5.1 搜盘与落地解析（BR-1）
- 来源插件：`internal/search` 按 `source` 表/`config.search.sources` 加载；每来源返回统一 `Result`（标题/类型/清晰度/大小/时间/提取码/落地方式/链接）。失败/停用以来源组展示，不跨源排序（需求明确）。
- `POST /api/v1/paste`：解析分享链接/磁力/种子 → 识别落地方式（115 转存 / 夸克转存 / 115 云离线）→ 写 `landing_record`（手动粘贴）。
- 已在库标记：按 TMDB/片名归一化查 `media_item`；命中给「已在库（级别）」。
- 上游变更：低频订阅上游 commit → `upstream_notice`（新增/移除/修复）；`POST /api/v1/upstream/sync` 手动同步。

### 5.2 转存与跨盘（BR-2）
- 任务表 + 子任务表；全局单写 worker 串行（`internal/transfer`）；幂等键（链接+目标目录+类型）→ 重复提交复用既有任务（或提示「已有任务」）。
- 失败分类：`rate_limited`（活限流/冷却）/ `auth_invalid`（凭据失效）/ `failed`（其它）；重试走 `retry`；夜间窗口（可在 config 配，现网 `Asia/Shanghai 02:00–08:00`，默认不限制；FR-2.3 默认关）；风控优先：`internal/ratelimit` + `account_cooldown`。
- 115 云离线（磁力/种子）：`netdisk/p115` `add_task_url`，`remove_way=2`（保留目录结构）；状态轮询落 `transfer_subtask`/`transfer_record`。
- 跨盘（夸克→115）：先夸克转存到夸克目录，再取直链/下载上传至 115 目标目录（具体见 `br-02-transfer-copy.md`）。

### 5.3 整理与分类（BR-3）
- 常驻扫描 + 手动 `POST /api/v1/organize/scan`；流程：解析（片名/年份/季集/quality）→ TMDB 匹配（阈值 config；多候选留人工）→ 分类规则（`organize_rule`，按序匹配，未命中「未分类」）→ 移动到规范路径（`分类/标题 (年) {tmdbid=xxx}/…`）→ 写 `media_item`。
- 未识别 → `unmatched_item`（不阻塞后续任务）；人工重匹配：搜索候选（TMDB）→ 选用 → 建 media_item/任务。
- 分类规则 10 条默认：电视剧：综艺、国漫、日番、欧美漫、国产剧、日韩剧、欧美剧；电影：动画电影、华语电影、外语电影；未命中 → 未分类。规则可经 API/页面 JSON 编辑（`PUT /api/v1/organize/rules`）。
- 剧集/多集归并：SxxExx 归入季目录；多文件同名归并（详见 `br-03-organize-classify.md`）。

### 5.4 元数据刮削（BR-4）
- 触发：整理完成自动入队（仅台账内条目）+ 手动重刮（单条/全部）。
- 流程：TMDB 查询（经 7890 代理；语言 zh-CN）→ 下载图片（poster/backdrop/logo/剧照/演员头像，取图失败不阻塞）→ 写 nfo/图片到 Emby 媒体目录（与 `.strm` 同目录）→ 显式触发 Emby 库刷新（`GET /Library/VirtualFolders` 或按目录刷新）→ 成功记 `metadata_task done` + `scrape_stat`。
- 缺失：`metadata_missing(kind)`：not_found（TMDB 真无）/fetch_error（取数/网络）/write_error（落盘失败）/unknown（旧库兜底）。
- 字段锁定：`metadata_locked_field`（manual），重刮不覆盖锁定字段；解锁后恢复自动。
- 出网不可达：先调 proxy 自愈（`/api/v1/proxy/recover`），仍不可达 → 整队 `suspended_network` 挂起并告警，**绝不写空元数据**；恢复后自动续跑。
- 落盘后校验：文件存在/大小（`strm-local-validation.md`）；Emby 媒体库根 `/opt/pandanexus/media`（库名 `pandanexus-media`）。

### 5.5 媒体库与播放（BR-5）
- 入库：取 115 直链 → 写 `.strm`（原子写：临时文件+rename；内容 `<入口>/play/<pickcode>`，redirect 模式）→ 触发 Emby 刷新 → 起播预热（入库后主动探测一次可播）→ `media_item.state=已入库`。
- 播放：客户端请求入口 `/emby/…` 交给 Emby（认证由 Emby 自管）→ Emby 按 `.strm` 内容请求 `/play/{pickcode}`（入口 8080）→ gateway 取直链并 302（或 direct 模式直接返回地址）。
- UA 学习：同 UA 命中 ≥2 且无多 UA 才回写 direct；`X-Play-Mode` 头可观察模式；`multi_ua` 配置接入；UA 白名单/黑名单见 `br-05-trusted-proxies.md`。
- 直链检测：巡检周期批量检测 `strm_link`（直链是否仍有效）→ `link_invalid` 置「降级」；`resource_deleted` 置「失效」；失效比例超阈值告警（BR-7 deep）。
- 路径安全：`strm` 解析/路径映射在 `internal/strm`；Emby 库内路径与宿主机 `/opt/pandanexus/media` 一致。
- 降级演练：`internal/playbackdrill`（中枢停，gateway/Emby 仍在，起播成功 3/3）。

### 5.6 巡检与告警（BR-7）
- 周期：`alive` 60s（存活）/ `function` 5min（功能）/ `deep` 10min（深探测）；不变量 60s 独立。
- 应用单元（真机示例）：中枢 DB、Emby TCP、代理口、mihomo 控制口、TMDB 出网、115 Cookie、夸克、Emby API、直链失效比例、失败转存任务数、待整理滞留、TMDB×刮削交叉验证、暴露面等。
- 告警：三级（critical/warning/info）；去重键避免重复；恢复自动写 resolved；首次失败/持续时长/历史值；无信号源显示「无信号」不显示 0；推送失败留痕（`notify_log`）。
- 通知通道：AstrBot（`internal/notifier`；HTTP 调用 URL + API Key（存 `credential`）+ umo `<平台>:<会话ID>`；`notifier.astrbot.enabled=false` 当前未启用）；另有 `NOTIFY_CHANNEL=none` 的 watchdog 降级。推送外发未启用 = 只落库 + 页面可见。
- Watchdog：独立 systemd timer（`deploy/systemd`），检查中枢卡死/沉默超时后按 `NOTIFY_CHANNEL`（none/astrbot）外发；静默故障指「中枢活着但不干活」（复查：B 路自检已停用）。

### 5.7 不变量守护（BR-8）
- 60s 周期校验 `invariant_check`（INV-1..4）；每条带读取 API/字段/值/时间（`invariant_state` 当前值）；初始化与状态变化写审计（`emby_sync_audit`/`invariant_audit`）；破坏 → critical 告警（`alert_state`）；**只告警不自动改**；INV-3 连续 2 次失败才判破坏；INV-2 额外观察运行期 `Sessions` 的 `TranscodingInfo` 作为证据。

### 5.8 容量（BR-9）
- 四目标：115 配额（`p115` quota）、夸克配额（`quark` quota）、宿主磁盘（`statfs /opt/pandanexus/media`）、媒体库索引（`media_walk` 遍历统计 .strm/文件字节数，如 2.9 MiB/182 个）。
- TTL：配额 30 分钟（`quota_probe` 按供应商开关）；宿主盘/索引周期采样；`no_signal` 显式（不显示 0）；阈值：使用率 ≥80% warning、≥90% critical；同一份冷却/限速门控（风控优先，115 429 时暂停）。
- 接口：`GET /api/v1/capacity`。

### 5.9 入口与暴露面（BR-10）
- gateway `0.0.0.0:8080` 单入口；`/emby` 与 `/emby/` 反代 Emby（认证 Emby 自管），`/play/{pickcode}` 302 换链，其余转中枢 8081；`X-Edge: gateway` 标记。
- 暴露面清单 `exposure_item`（真机：`pandanexus entry=0.0.0.0:8080` 对外、`emby (via entry /emby)`、`emby native 127.0.0.1:8096` 仅本机、`ssh 103.39.66.167:48871` 对外 high）。API：`GET/POST /api/v1/exposures`。
- 认证边界：中枢页面/API 走会话（`/login`、`/setup`、`/logout`）；`/emby` 走 Emby 自身用户体系（用户名/密码，公网匿名 `Users/Public` 返回 `[]`）；`/play/{pickcode}` 公网可访问（pickcode 不可枚举）。

### 5.10 报告与留存（BR-11）
- 每轮巡检产 `report`（轮次/开始/耗时/结果/摘要）+ `report_artifact`（明细与 raw）。
- `GET /api/v1/reports/day?day=YYYYMMDD&service=…` 按日+服务回看；`GET /api/v1/reports/export?from&to&format=json|md&service=` 导出健康摘要（摘要不含凭据）。
- 留存：`retention_policy`：raw 7 天 / 摘要 90 天 / 总量 200MB（可配）；清理定时任务。

### 5.11 快照（BR-11）
- 采集内容：中枢配置（脱敏）、Emby 关键开关（不变量相关：`LibraryOptions` 等）、暴露面清单、分类规则、代理订阅脱敏摘要（节点/策略组/规则计数）；**凭据不进快照**。
- 接口：`GET/POST /api/v1/snapshots`、`GET /api/v1/snapshots/{id}`、`GET /api/v1/snapshots/diff?a=&b=`。

### 5.12 迁移与 frp（BR-12、已落地部分）
- 工具链（子命令）已就绪：`verify`、`migrate`（含 `--action emby-progress` 保留率校验、path-check）；V-3 同实例 182/182 保留。
- frp：frps `134.175.163.213:7000`（token 在 `/opt/frps/frps.toml`，remotePort 60725）；xibei16g 上 frpc 已连上，新入口 `http://134.175.163.213:60725` 验证通过；可配置化已合入（`server.base_url`/`lan_base_url`/`wan_base_url` 3 项，坐标可选、缺省不校验，原值保留）。
- 迁移待办（挂起）：同构搬运 + Emby 配置目录整体搬 + frpc 平移（改 `local_port`/地址）+ 验收（V-3 跨实例）+ 回滚预案；xibei16g 上旧 NAT `103.39.66.167:60725` 在盒子迁移前替换。

---

## 6. 配置

- 文件：`deploy/config.example.yaml` → 线上 `/opt/pandanexus/config.yaml`（**不得被 example 覆盖**）；敏感项（115/夸克 Cookie、TMDB Key、AstrBot Key 等）不入仓库；真机配置由启动时加载。
- 主要配置分区（按 example；键名以其为准）：
  - `server`: 监听、导出/口令、`base_url`/`lan_base_url`/`wan_base_url`（入口地址，可含 `{scheme}://{host}:{port}` 或纯主机+分项；缺省不校验；`base_url` 为旧 `nat_base_url` 别名）。
  - `database`: sqlite 路径/连接。
  - `emby`: `base_url`（`http://127.0.0.1:8096`）、API Key、媒体库根路径、库名、刷新方式。
  - `netdisk`（`p115`、`quark`）：接口地址、凭据引用（`credential` 表）、配额探测开关、冷却/限速参数、云下载目标目录。
  - `proxy`（mihomo）：控制口 `127.0.0.1:9090`、混合口 `127.0.0.1:7890`、provider/订阅来源（`proxy-providers.*.url`）。
  - `search`: 来源定义（16 个启用：tg-channel/site…）、上游订阅（低频 commit 同步）。
  - `transfer`: 夜间窗口、重试/限速、幂等键。
  - `organize`: 分类规则（与 `organize_rule`/`deploy/rules.json` 同步，10 条定稿）、匹配阈值、扫描间隔。
  - `metadata`: TMDB Key/语言、图片类型开关、超时/重试、出网不可达挂起策略。
  - `playback`: `.strm` 模板（`<入口>/play/{pickcode}`）、mode（redirect/direct）、UA 学习参数。
  - `health`: 巡检周期（alive 60s/function 5m/deep 10m）、告警阈值（直链失效比例、失败任务数、待整理滞留）、不变量周期。
  - `notifier`: `astrbot`（enabled/url/umo/key 引用/超时）；watchdog 用 `NOTIFY_CHANNEL`。
  - `capacity`: TTL（配额 30 分钟）、阈值（80%/90%）、`quota_probe` 开关。
  - `retention`: raw 7 天 / 摘要 90 天 / 总量 200MB。
  - `auth`: 会话 7 天、登录限速窗口/失败阈值/退避。
- 运行时设置：`app_setting`（如 115 目录槽位选定值优先于 config）；`POST /api/v1/config` 无（只读脱敏 `GET /api/v1/config`）。

### 6.1 `config.yaml` 真机值（脱敏摘要，2026-12-31）
- `server.base_url = http://103.39.66.167:60725`（旧入口，frp 新入口 `http://134.175.163.213:60725` 已通，待切换）
- Emby `http://127.0.0.1:8096`；媒体根 `/opt/pandanexus/media`（库 `pandanexus-media`）；Emby 版本 4.10.3.0
- 代理：mihomo 控制 9090 / 混合 7890；订阅到期 2027-02-02（用户自管）
- 通知：AstrBot 未启用（`enabled: false`）；告警只落库/页面可见
- 来源：16 个启用；115 云下载离线方式 `remove_way=2`（保留目录结构）

---

## 7. 非功能 / 安全 / 留存

| 项 | 实现 |
|---|---|
| 凭据 | AES-GCM 加密（`credential` 表），字段错误/失效状态可见（`auth_invalid`/`rate_limited`）；日志/报告/快照/页面脱敏，不回显 Cookie/Key/直链原文；`credential` 状态有专门显示 |
| 会话 | 服务端 session（token 哈希），Cookie HttpOnly/SameSite=Lax/7 天；防爆破限速+锁定+日志 |
| 限速/风控优先 | `internal/ratelimit` + `account_cooldown`（115 429/风控信号时暂停配额探测与批量任务；同一份冷却/限速门控） |
| 内存/性能 | RSS ~38MB；单写 worker 串行；扫描/刮削/入库各自串行队列；HTTP 出网经代理超时重试（`httpclient`） |
| 可观测 | 探测/告警/报告/快照/日志（`internal/logx`）；`X-Edge`/`X-Play-Mode` 响应头可定位入口路径 |
| 留存 | raw 7 天 / 摘要 90 天 / 总量 200MB；清理任务按 `retention_policy` |
| 安全 | 暴露面清单可见；SSH 公网入口 48871（已声明为当前服务器暴露，迁盒子后收窄）；Emby 认证由 Emby 自管，公网匿名 `Users/Public` 返回 `[]`；未登录 303/401 |

---

## 8. 部署与运维

### 8.1 当前部署（xibei16g）

| 项 | 值 |
|---|---|
| 主机 | `root@103.39.66.167`（SSH 48871）→ `xibei16g`，公网 NAT IP `103.39.66.167`，内网 `172.16.0.13` |
| 目录 | `/opt/pandanexus`（二进制、`config.yaml`、`data/`、`media/`、`deploy/`、scripts） |
| 服务 | `pandanexus.service`（`ExecStart=/opt/pandanexus/pandanexus serve --config /opt/pandanexus/config.yaml`）、`pandanexus-gateway.service`；`User=pandanexus` |
| 数据库 | `/opt/pandanexus/data/pandanexus.db`（SQLite） |
| 媒体 | `/opt/pandanexus/media`（`pandanexus-media` 库根） |
| 入口 | gateway `0.0.0.0:8080`；现网 NAT 映射 `60725→8080`（配置仍指向 `http://103.39.66.167:60725`）；新 frp `134.175.163.213:60725 → frps:7000 ↔ frpc → 127.0.0.1:8080`（已验证，配置切换待做） |
| 依赖 | Emby `127.0.0.1:8096`（系统服务）；mihomo `127.0.0.1:7890/9090`；Docker 容器 astrbot（6185）/webquery（5280）；frpc（`/etc/frp/frpc.toml`） |
| 其他 | 时间 `Asia/Shanghai`；`/etc/hosts` 加 `xibei16g`；`~/.ssh/config` 配 `Host xibei16g`；ufw 仅放行 48871/22（frps 侧放行 60725）；未单独放开 8080/8096/7890/9090 公网 |

### 8.2 发布流程（每次改动）

1. 开发机跑全量测试通过；主干已提交、工作区干净。
2. 交叉编译 `linux/amd64`（如 `GOOS=linux GOARCH=amd64 go build -o pandanexus ./cmd/pandanexus`；gateway 同理）。
3. `scp` 到 `xibei16g` 为 `.new` → `systemctl stop pandanexus`（按需）→ 原子 `mv` 替换 → `systemctl restart pandanexus`（+ `pandanexus-gateway`）。
4. 验证：`/opt/pandanexus/pandanexus verify`（端到端）、`curl /healthz`、`/api/v1/health`、`/emby/System/Info/Public`、相关页面/API 实测。
5. 记录：`docs/todo.md` 记部署版本（commit/日期/验证结果）；文档变更同步 commit 并 `git push`。
6. 注意：`config.yaml` 不被 example 覆盖；只有「已提交、全量测试通过的主干」可部署；不把工作区 WIP 打包上线。
7. 迁移前（frp 切换）：改 `server.base_url` 为 `http://134.175.163.213:60725` 并重启 app/gateway，验证入口与 `/play` 302。

### 8.3 运维命令备忘

```bash
# 状态
ssh xibei16g 'systemctl status pandanexus pandanexus-gateway --no-pager'
ssh xibei16g 'ss -lntp | grep -E ":(8080|8081|8096|7890|9090|7000)"'
# 端到端验证
ssh xibei16g '/opt/pandanexus/pandanexus verify'
# 日志
ssh xibei16g 'journalctl -u pandanexus -n 100 --no-pager'
# frp
ssh xibei16g 'cat /etc/frp/frpc.toml'          # 含 token_file
ssh root@134.175.163.213 'cat /opt/frps/frps.toml; ufw status'
# 迁移/校验工具
ssh xibei16g '/opt/pandanexus/pandanexus migrate --help'
# vitals / capacity
curl -s -H "Cookie: pn_session=…" http://127.0.0.1:8081/api/v1/capacity | jq
```

### 8.4 迁移/回滚预案（BR-12，挂起待迁盒子执行）

| 步骤 | 要点 |
|---|---|
| 触发条件 | 用户明确说「迁移回盒子」；先确认盒子可连、目标目录、Emby 版本一致（4.10.3.0） |
| 准备 | xibei16g 快照；同构环境（二进制、`pandanexus-gateway`、`config.yaml`（保持 base_url）、`data/pandanexus.db`、`media/`、Emby 配置目录整体搬）；frpc 配置（`serverAddr=134.175.163.213`, `serverPort=7000`, `localPort=8080`, `remotePort=60725`, token） |
| 端口检查 | 盒子端口冲突检查（旧 Emby/OpenClash/1Panel 占用 8080/8096/7890/9090/6185/5280） |
| 切流 | 停 xibei16g frpc（或先不动，靠 remote_port 冲突判断）→ 起盒子 frpc → 公网 `134.175.163.213:60725` 验证 |
| 验收 | healthz、`/api/v1/health`、页面、`/emby/System/Info/Public`、`/play` 302、起播 204；V-3 跨实例 `migrate --action emby-progress` 保留率 100%；path-check 失配 0；`verify` 通过 |
| 回滚 | 停盒子 frpc → 起 xibei16g frpc；公网入口立即恢复；数据不双写（不双跑） |

---

## 9. 关键决策记录（D 系列，来自 `architecture.md` / `cross-cutting.md` / BR 文档）

| ID | 决策 | 理由 |
|---|---|---|
| D-2 | 入口 gateway 独立进程，而非把 `/emby`、`/play` 做进中枢 | 中枢故障不影响播放；`/emby` 透传 Emby 认证 |
| D-3 | `.strm` 用 `<入口>/play/<pickcode>`（redirect）而非 115 直链 | 直链会过期；302 换链可续签且不落直链原文（BR-R5）；direct 模式仅作为 UA 学习后的优化 |
| D-4 | 刮削写 nfo/图片到 Emby 媒体目录，Emby 关闭自身刮削 | 守 INV-1；元数据可离线验证 |
| D-5 | 出网经 mihomo（7890），代理自愈换节点 | 守 INV-3；TMDB/来源站稳定可达 |
| D-6 | 单写 worker 串行（转存/整理/刮削/入库分别队列） | 幂等简单、风控友好；内存小 |
| D-7 | 状态全部落库并在页面可见，不做实时推送 | 低复杂度；对「静默故障」用巡检补偿 |
| D-8 | 凭据 AES-GCM 加密落 `credential` 表；报告/快照/日志脱敏 | BR-R5；迁移可带走 DB 不丢凭据 |
| D-9 | 刮削缺失四分类（not_found/fetch_error/write_error/unknown） | 区分「真断供」与「可恢复故障」（BR-4.4） |
| D-10 | 曝光标 `no_signal` 而非 0 | 无信号源 ≠ 0 用量（BR-9 / 巡检口径） |
| D-11 | 分类规则 10 条定稿，旧 100 条降为参考 | 规则可解释、可核对实际产出 |
| D-12 | frp 作为迁盒子入口方案（frps 公网、frpc 随中枢平移） | 盒子在 NAT 后无需公网 IP；公网入口稳定；改动仅是 frpc 运行位置 |
| D-13 | 先公网服务器可用、后迁盒子 + 开启 frp | 用户 2026-12-31 策略（m00191）；盒子侧待办随之大幅取消（U-2/U-3/U-4/U-5/M-5/BR-10.6 等） |

---

## 10. 测试与验证

| 类别 | 位置/命令 | 覆盖 |
|---|---|---|
| 单元/集成测试 | `go test ./...`（`internal/**`） | 整理/分类、刮削缺失 kind、转存幂等/限速、播放 302/UA、网关路由、健康/告警、不变量、容量、快照/报告、认证限速、strm 解析等 |
| 端到端验证 | `pandanexus verify`（xibei16g 实机） | 中心链路（登录→搜盘→转存→整理→刮削→入库→页面/API）；`verify-offline.md` 离线清单 |
| 播放降级演练 | `internal/playbackdrill` | 中枢停 → gateway/Emby 仍起播（3/3） |
| 迁移校验 | `pandanexus migrate --action emby-progress`、path-check | V-3 保留率（182/182 同实例）、路径失配 0 |
| 真机健康验证 | `/api/v1/health`、`/health`、`verify` | 4 不变量 ok、告警与通道状态、容量 4 卡 |

---

## 11. 已知限制与待办（技术侧）

| 项 | 说明 | 处置 |
|---|---|---|
| 告警外发未启用 | AstrBot 通道已实现，`enabled:false`；watchdog `NOTIFY_CHANNEL=none` | 用户决定：先搁置（待提供 im key/umo 或另定通道）；I-7/I-8 合并为一条待办 |
| 转存任务页面无独立 JSON API | `/transfers` SSR 渲染 `transfer_task`/`transfer_subtask`；原型用假数据或按 §4.3 补 `GET /api/v1/transfers` | 待前端需要时补（低风险） |
| 旧入口 vs frp 新入口 | `config.yaml` 仍指旧 NAT `http://103.39.66.167:60725`；新 frp 入口已通待切换 | 迁盒子前切换（改 `server.base_url` 并重启 app/gateway） |
| 115 云离线边界 | `remove_way=2` 已实测成功（任务 Success）；多文件/目录任务、容量边界未系统验证；大文件与中转超时未压测 | 真机使用持续观察（M-2/M-3 已闭合主要项） |
| 24h 稳定观察 | BR-7 采样于 12-31 13:56Z 结束；报告待生成 | 观察期内收口；V-5 ✅ 无需调整 |
| 真实转码会话证据 | 不主动触发转码（守 INV-2） | 自然出现后记录一次（BR-8） |
| 迁移 BR-12 挂起 | 同构搬运 + Emby 配置目录 + frpc 平移 + 验收回滚 | 用户明确迁移时机后执行（§8.4） |
| 来源数量口径 | `README.md:23` 说 8 个，`br-01-resource-discovery.md:106` 说 16 个；真机 config 启用 16 个 | 以 `GET /api/v1/sources` 为准；文档后续统一为 16 |
| 迁移后盒子端口冲突 | 盒子旧 Emby/OpenClash/1Panel 可能占用 8080/8096/7890/9090 | 迁移前逐项核对（§8.4） |
| 旧 NAT 入口 | `103.39.66.167:60725` 作为旧入口保留，迁移时替换 | 迁移切流时处理 |

---

## 12. 附录

### 12.1 术语表（与需求一致）
见 [prd.md §12](../requirements/prd.md#12-术语表)。

### 12.2 配置项速查（`deploy/config.example.yaml` 分区）
`server` / `database` / `emby` / `netdisk` / `proxy` / `search` / `transfer` / `organize` / `metadata` / `playback` / `health` / `notifier` / `capacity` / `retention`。

### 12.3 本次整合说明
- `architecture.md`：保留为架构详解（含更细的组件/数据流/时序图）。
- `cross-cutting.md`：保留为横切约定（T 系列编号：目录/错误/日志/测试/凭据/前端零构建等）。
- `br-01..br-12`：保留为逐条 ren 细化（FR/BE/验收/实验/数据），本文档与 `prd.md` 引用其结论。
- 新增：`docs/requirements/prd.md`（需求整合版，前端原型依据）与本文档（技术整合版，单入口）。
