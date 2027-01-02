# BR-10 统一入口与认证 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 + 已落地并部署验证（xibei16g；内置 `pandanexus gateway` 入口、单账号 + `/setup` 首次建号、会话 cookie、连续失败指数退避锁定、暴露面清单启动 seed + 自动探活并入 BR-7 + `GET/POST /api/v1/exposures` 人工维护、可信代理感知的登录 IP 解析、登录成败留日志、SSH 地址/可见性可配；公网入口端口 60725 已上线；账号初始凭据由 `/setup` 自设，无需交付，M-13 已关闭） |
| 业务需求 | [BR-10 统一入口与认证](../requirements/v2.md#br-10-统一入口与认证) |
| 相关议题 | T-2.7 统一入口实现、T-1.4 服务地址规划、T-5.3 凭据保管 |
| 前置验证 | 依赖 V-1/V-2 对 Emby 协议路径的结论 |

## 业务约束（不可违反）

- BR-10.1 提供单一入口，中枢全部能力无需再拼地址
- BR-10.2 入口需要认证，且对中枢自身能力统一生效
- BR-10.3 **Emby 协议路径的认证由 Emby 自己负责，入口层不覆盖它**（否则 Emby 客户端无法使用）
- BR-10.4 局域网直连与家外入口共用同一套认证
- BR-10.5 维护暴露面清单：地址、是否公网可见、认证状态、风险等级
- BR-10.6 宿主 SSH 仅对局域网开放，不经 frp 暴露
- BR-10.7 认证失败限速与登录日志，防口令爆破
- BR-R8 单一入口不牺牲客户端兼容
- 现状硬约束（迁移前原环境口径，已由内置网关替代）：LuCI 已占 80/443；原入口层为 1Panel 的 OpenResty；frp 已把部分端口映到公网。当前 xibei16g 已改用 `pandanexus gateway` 监听 8080，公网经 frp 60725 接入。

## 技术方案

### 1. 入口形态（决策：单端口 + 路径分流，HTTP 直连公网 IP）

- 一个监听端口承载全部能力（线上：公网 frp `60725` → 网关 `0.0.0.0:8080` → 中枢 `127.0.0.1:8081`，避开 80/443；迁盒子时端口再定）：
  - `/` → 中枢前端
  - `/api/*` → 中枢 API
  - `/emby/*` → Emby 协议路径（反代到 Emby `:8096`）
- **不启用 HTTPS**：走公网 IP 直连（用户决定）。
- **反代硬要求**（承 BR-5）：
  - Emby 的 302 响应原样透传，**不得改写 Location**
  - **不得代理 115 流量**（否则公网带宽又被播放吃掉）
  - 不缓冲大响应体（避免把播放流经入口的内存/带宽放大）

### 2. 反代组件（决策：内置 `pandanexus gateway` 进程）

- **原方案为 Caddy，实际落地改为内置入口网关 `pandanexus gateway`**（独立进程，Go `net/http` `httputil.ReverseProxy`），`/emby/*` 反代 Emby + 302/直链拦截、`/play/{pickcode}` 换链、其余反代中枢；中枢停掉时网关仍保证已入库内容可播（承 BR-R4 / BR-A9）。
- 理由（以实际落地为准）：与 BR-R4 降级路径共用代码，不引入额外二进制依赖（原 Caddy 单二进制/低内存诉求由 Go 单二进制承接）。
- 详见下方「实现落地」。

### 3. 认证分流（BR-10.2 / BR-10.3）

| 路径 | 认证方 | 说明 |
|---|---|---|
| `/` 前端 | 中枢 | 未登录跳登录页 |
| `/api/*` | 中枢 | 会话 cookie；无会话返回 401 |
| `/emby/*` | **Emby 自己** | 入口层原样转发（含 `X-Emby-*` 等头），不改鉴权。**例外**：直链 302 拦截（`tryEmbyDirectPlay`）必须先提取请求方用户 token（`X-Emby-Token` / `Authorization: MediaBrowser Token="..."` / `api_key`），用该用户 token 调 Emby `/Items` 校验可见性后才发 `/play/<pickcode>` 302；无 token/无效 token 一律不拦截、透传给上游 Emby 自行返回 401/403。缓存 key 绑定 token 指纹（sha256），正缓存 5 分钟、负缓存 30 秒 |
| `/play/{pickcode}` | 无（公开） | 302 换链端点，供播放器按当次 UA 取链（BR-5 方案 1+2） |
| `/healthz`、`/api/v1/health`、`/login`、`/setup`、`/logout` | 公开 | 探活、登录页、首次建号、退出 |

- 中枢认证对中枢自身能力统一生效（BR-10.2）。
- 局域网与家外是**同一入口、同一套认证**（BR-10.4）。

### 4. 登录与防爆破（BR-10.7）

- 单账号 + 密码，登录成功发会话 cookie；可选 TOTP 二次验证（**当前未实现，未纳入本轮落地**）。
- 失败限速：同 IP / 同账号真实密码错误次数超阈值后指数退避 + 临时锁定。
- 所有登录尝试记 `login_log`（时间、来源 IP、结果、UA、锁定拒绝标记 `locked`）；`locked=1`（锁定期被拒绝、未校验口令）的记录不参与 `CountRecentLoginFailures` 与 `LatestLoginFailureAt` 计算，攻击者持续发请求不会延长锁定期或推高退避档位，原始锁定期满后合法用户可用正确密码登录。

### 5. 公网暴露面（决策：只开中枢入口一个口）

- frpc 只映射中枢入口端口到公网服务器。
- **不暴露**：Emby 原生 8096、SSH（BR-10.6 仅局域网）、1Panel/面板、PanSou、数据库等。
- 现状的 `18096`（MP 的 Emby302 反代）随 MP 下线而废弃。

### 6. 暴露面清单（BR-10.5）

- 维护一张「被管服务」表：地址、是否公网可见、认证状态、风险等级。
- 数据来源：**人工维护（`GET/POST /api/v1/exposures`）+ 启动时 seed 默认 4 条**（`exposure_item`，`/health` 页展示）+ **自动探测已接线**（端口/HTTP 探活并入 BR-7 `exposure` 深探测，见「实现落地」）。
- 与 BR-7 健康页共用一份「被管服务」清单。

### 7. 存储对象

| 对象 | 用途 |
|---|---|
| `exposure_item` | 暴露面清单：服务、地址、公网可见、认证状态、风险等级 |
| `login_log` | 登录尝试记录（审计与限速依据） |
| `session` | 中枢会话（cookie 对应） |

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 入口形态 | 多端口 / 单端口路径分流 | **单端口 + 路径分流** | 单一入口（BR-10.1） |
| HTTPS | 上证书 / 纯 HTTP | **不需要 HTTPS，公网 IP 直连** | 用户决定 |
| 反代组件 | OpenResty / Nginx / Caddy / 内置网关 | **内置 `pandanexus gateway` 进程**（原方案 Caddy → 落地改为内置 gateway） | 与 BR-R4 降级路径共用代码、不额外引入二进制依赖；以实际落地为准 |
| 认证分流 | 统一鉴权覆盖 Emby / 分流 | **中枢路径拦截，Emby 路径放行由 Emby 认证** | BR-10.3，客户端凭据是 Emby 的 |
| 登录方式 | — | **单账号 + 密码 + 会话 cookie（TOTP 可选但未实现）** | 用户同意 |
| 公网暴露面 | — | **只开中枢入口一个口** | 用户同意；SSH 仅局域网 |

## 实现落地（2026-12-31 收口；xibei16g 已部署验证）

### 拓扑与端口

```
公网 http://103.39.66.167:60725（frp 60725）
  → gateway 0.0.0.0:8080（pandanexus-gateway.service，独立进程）
      ├─ /emby*         → Emby 127.0.0.1:8096（原样反代 + 拉流拦截 302）
      ├─ /play/{pickcode} → 115 换链 302
      └─ 其余            → 中枢 127.0.0.1:8081（页面 / API）
内网：http://172.16.0.13:8080（server.lan_base_url）
```

- 公网 `60725` → 网关 `8080`，中枢只绑 `127.0.0.1:8081`，Emby 只绑 `127.0.0.1:8096`，公网只开入口一个口。
- 配置项：`gateway.addr`（默认/线上 `0.0.0.0:8080`）、`gateway.hub`（默认 `http://127.0.0.1:8081`）；`server.addr` 为中枢内部监听地址（线上 `127.0.0.1:8081`）。
- 中枢不可用时网关仍处理 `/emby*` 与 `/play/{pickcode}`，其余路径回 502「中枢不可用（入口网关仍在：用播放器连 /emby 仍可播放已入库内容）」，满足 BR-R4 / BR-A9 降级路径。

### 代码位置

| 内容 | 位置 |
|---|---|
| 口令哈希（pbkdf2-HMAC-SHA256 120000 次、32 字节）、登录/会话/失败指数退避锁定/暴露面默认清单 | `internal/auth/auth.go`、`internal/auth/auth_test.go` |
| Web 入口路由与认证包装（公开路径、`withAuth`、`/login` `/setup` `/logout`、`/health` 暴露面卡片、`SeedExposures`、可信代理 IP 解析） | `internal/server/web.go`、`internal/server/server.go` |
| 暴露面自动探活（深探测单元 `exposure`、告警键 `probe:exposure`）与人工维护 API `GET/POST /api/v1/exposures` | `internal/server/exposure.go`、`internal/server/health_units.go`、`internal/server/exposure_test.go` |
| 入口网关（`/emby` 反代、`/play` 换链、其余反代中枢、转发头重建） | `internal/server/gateway.go`、`cmd/pandanexus/gateway.go` |
| 配置项 `gateway.addr` / `gateway.hub`、`playback.trusted_proxies` | `internal/config/config.go`、`deploy/config.example.yaml` |
| 表结构 `exposure_item`、`login_log`、`session` | `internal/store/schema.sql` |
| 离线断言 BR-10（`verifyBR10`） | `cmd/pandanexus/verify.go` |

### 认证分流

- **公开路径**：`GET /healthz`、`GET /api/v1/health`、`GET /login`、`POST /login`、`POST /setup`、`POST /logout`、`/emby/*`（全部方法，Emby 自认证）、`GET /play/{pickcode}`。
- **需要会话**：其余页面与 `/api/*` 一律经 `withAuth`——未登录页面 303 跳 `/login`，`/api/*` 返回 401 `{"error":"未登录"}`。
- **账号与建号**：单账号；首次访问 `/login` 且库中无账号时页面显示首次设置表单，`POST /setup` 建号（**用户名必填、口令 ≥ 8 位**）；成功后 303 → `/login`。
- **会话**：cookie 名 `pn_session`，`HttpOnly` + `SameSite=Lax`，`MaxAge` 7 天（`SessionTTL` 默认 7×24h）；登出删除会话并清 cookie。
- **防爆破**：同账号或同 IP 在 **15 分钟窗口内失败 ≥ 5 次**后进入锁定（返回 `ErrTooManyAttempts`，锁定期间即使口令正确也拒绝）；锁定档位按 `LockWindow × 2^(fails-MaxFails)` 指数退避、封顶 `LockMax`（默认 24h），起点为最近一次失败时间（`LatestLoginFailureAt`）；每次登录尝试（成功/失败，含锁定期间）都写 `login_log`（用户名、来源 IP、结果、UA、时间）。
- **来源 IP**：登录限速的 IP 走可信代理白名单算法（`forwardedClientIP`，按 `playback.trusted_proxies`；仅直连对端命中白名单才采信 `X-Forwarded-For` 最右侧可信链，否则取 `RemoteAddr`），与 BR-5 网关/302 派生同口径。
- **口令存储**：PBKDF2-HMAC-SHA256，120000 次迭代，32 字节派生密钥 + 随机盐。

### 暴露面清单（BR-10.5）

- 中枢启动时 `SeedExposures`（幂等）向 `exposure_item` 写入默认 4 条（入口地址优先取 `gateway.addr`，空则回退 `server.addr` → `127.0.0.1:8080`；非回环或通配地址判公网可见）：
  1. `pandanexus entry`：`0.0.0.0:<入口端口>`（线上 `0.0.0.0:8080`），公网可见=true，认证 `central-session`，风险 medium
  2. `emby (via entry /emby)`：`entry/emby`，公网可见=true，认证 `emby-native`，风险 medium
  3. `emby native`：`127.0.0.1:8096`，公网可见=false，认证 `emby-native`，风险 low
  4. `ssh`：默认 `0.0.0.0:22`，公网可见=false，认证 `key/password`，风险 medium（BR-10.6 口径）；可用 `exposure.ssh_addr` / `exposure.ssh_public` 覆盖为实际对外地址与可见性（xibei16g 线上：`103.39.66.167:48871`、公网可见=true、风险 high）
- **人工维护**：`GET /api/v1/exposures`（清单 + 最近探活结果）、`POST /api/v1/exposures`（按 service 幂等 upsert），均需会话。
- **自动探测**：`internal/server/exposure.go` 的 `exposureProbe`（BR-7 深探测单元 `exposure`，告警键 `probe:exposure`）——`pandanexus entry` 走 `HTTP GET /healthz` 判 200，其余真实端口条目走 TCP 连接（`0.0.0.0`/`::` 折算本机回环；`entry/emby` 虚拟条目不探），结果写入 BR-7 `probe_record` 并进告警体系。
- `/health` 页面展示暴露面清单表格（服务 / 地址 / 是否公网可见 / 认证状态 / 风险等级）及最近一次自动探活结果。
- **注意（SSH 地址，2026-12-31 实测校正）**：xibei16g 的 sshd 只在本机监听 22（`PasswordAuthentication no`），**对外 SSH 端口是 `48871`**（公网 `103.39.66.167:48871` 可达并到达同一主机，`~/.ssh/config` Host xibei16g Port 48871；公网 22 是别的设备，指纹不同）。线上通过 `exposure.ssh_addr: "103.39.66.167:48871"` + `exposure.ssh_public: true` 显式声明，避免清单与探活写成 22。健康探测会 TCP 拨该地址（从服务器侧连公网 48871 可达）。BR-10.6「SSH 仅局域网、不经 frp」是盒子阶段口径；公网服务器阶段 SSH 必须公网可达，迁盒子时再收窄。

### 网关转发头与可信代理

- 网关反代到中枢前调用 `sanitizeForwardedHeaders` 重建转发头（承 BR-5 待办 #5，防客户端伪造 `X-Forwarded-Host/Proto`）：
  - 入站对端命中 `playback.trusted_proxies` → 保留可信代理给出的 Host/Proto/XFF 链；
  - 否则按 `r.Host` + 实际入站协议覆盖 `X-Forwarded-Host/Proto`，并丢弃客户端自带的 `X-Forwarded-For`（由 ReverseProxy 追加真实 RemoteAddr）。
- `playback.trusted_proxies` **默认仅回环**（`127.0.0.1/32`、`::1/128`），支持 IP 或 CIDR，配置非法启动时报错。

### 离线断言与部署记录

- 离线断言见 `cmd/pandanexus/verify.go` 的 `verifyBR10`（现共 19 条：建号/检出、会话签发与校验、拒错、连续失败锁定、指数退避锁定与到期放行、登出失效、暴露面清单落库与入口/Emby 路径、gateway 入口地址与回退、Emby/SSH 可见性、不可信 XFF 被忽略、可信代理 XFF 采信、暴露面 GET/POST API、登录成败留日志），对应 `docs/tech/verify-offline.md` 的 BR-10 行；全量 `pandanexus verify` 现 PASS=191 FAIL=0。
- 部署记录：2026-12-31 xibei16g 公网入口实测（承 BR-6 / BR-7 / BR-8 部署记录）：`http://103.39.66.167:60725/healthz` 200、`/api/v1/health` 200、`/emby/System/Info/Public` 200（ServerId 一致）、`/emby/Users/Public` `[]`、`/onboard` 匿名 303→`/login`；中枢匿名访问 `/`、`/health`、`/capacity` 等 303→`/login`，`/api/v1/*`（除公开项）401；网关与中枢双 systemd 服务独立运行，中枢停机降级演练通过（BR-5/BR-A9）。补部署 `c1518e2`：`exposure.ssh_addr: "103.39.66.167:48871"` + `exposure.ssh_public: true`，`exposure_item` 实测 `ssh` 行地址/可见性/风险（high）正确，`probe_record` `exposure` 深探测 ok（entry HTTP 200 / emby native TCP / ssh 48871 TCP 三条全通），`probe:exposure` 告警自动 resolved；服务器上 `verify` PASS=191 FAIL=0。

## 未决问题

- [x] 中枢入口端口号：已定并上线（公网 `60725` → 网关 `8080` → 中枢 `8081`）
- [x] 中枢账号的创建方式与初始凭据交付：建号方式已落地为 `/login` 无账号时 `/setup` 首次建号（用户名必填、口令 ≥8）；**初始凭据由运营者在 `/setup` 自设，不预置/不代发，M-13 关闭**
- [x] Emby 协议路径的具体前缀与客户端配置指引：已定 `/emby`（与 BR-6 一致，见 [br-06-client-onboarding.md](br-06-client-onboarding.md)）

## 风险

- **明文 HTTP 暴露到公网**：密码与会话 cookie 可被中间人截获（用户已知并接受；现状缓解项：15min/5 次锁定 + 登录日志 + `pn_session` HttpOnly/SameSite=Lax；后续可加 HTTPS）
- 入口层成为新单点（BR-R7；BR-5 的直链方案已保证入口不可用时已入库内容仍可播）；现状入口网关为独立进程 `pandanexus-gateway`，中枢停机时 `/emby` 反代与 `/play` 换链照常，已实测降级演练通过
- 公网暴露面与弱口令叠加；暴露面清单已接自动探活 + 人工维护 API，公网服务器阶段 SSH（xibei16g 对外 48871）已在清单登记为公网可见，BR-10.6「仅局域网」留待迁回盒子时落实
- **锁定档位抬高**：锁定期间的重试也会记入 `login_log` 并推高退避档位（符合「所有尝试留痕 + 指数退避」；若担心正常用户锁定期间重试推高档位，可另定「锁定拒绝不计新失败」细则）
- 反代若错误改写 302 或缓冲播放流，会破坏「流量走 115」（现状 gateway 原样透传 Emby 302，不代理播放载荷，实测通过）
