# BR-6 客户端接入 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已定 + 已落地 + 已部署验证（xibei16g，commit `14dd8b1`，2026-12-30） |
| 业务需求 | [BR-6 客户端接入](../requirements/v2.md#br-6-客户端接入) |
| 相关议题 | T-2.6 前端形态、T-1.4 服务地址规划、T-2.7 统一入口 |
| 前置验证 | 依赖 BR-5 播放地址方案（V-1） |
| 阻塞于 | — |

## 业务约束（不可违反）

- BR-6.1 唯一推荐接入地址，并说明与 Emby 原生地址的差异
- BR-6.2 目标客户端以第三方 Emby 协议客户端为主，官方 App 不作为推荐入口
- BR-6.3 提供二维码或配置片段，解决自动发现失效（现状 SSDP 只有绿联 agent 应答）
- BR-6.4 列出各客户端类型的配置步骤
- BR-6.5 列出家外接入地址与认证方式
- 验收：未配置设备按指引 5 分钟内完成接入并起播
- BR-R8 单一入口不牺牲客户端兼容

## 技术方案

### 1. 客户端矩阵（用户口述）

| 设备 | 客户端 | 备注 |
|---|---|---|
| iOS / macOS | **SenPlayer** | 用户现用 |
| PC | **Emby 客户端（破解版）** | 用户现用且正常，不干预、不限制 |
| 手机 Android / 平板 / 电视 / Apple TV | **不限具体 App** | 任何支持 Emby 协议的客户端都可以，指引给通用配置方式（手填地址） |

- 不维护「限定客户端白名单」；只要支持 Emby 协议即可接入。
- 官方 App 不作为推荐入口（免费版受限），但用户自己用破解版客户端不受限。
- **SenPlayer 地址栏分栏写法**：有的版本把地址拆成「主机 / 端口 / 路径」三栏 —— 主机填入口地址的主机名、端口填入口端口（**取 `server.wan_base_url` 配置动态生成，不写死**，2026-12-31 起）、路径填 `/emby`；没有路径栏就把完整地址 `http://<wan_base_url>/emby` 贴进单栏输入框。若客户端自动补 `/emby`，改用单栏完整地址并核对最终请求路径只有一层 `/emby`（不要写成 `/emby/emby/...`）。
- **公网必须手输账号密码**：公网匿名 `GET /emby/Users/Public` 返回 `[]`（有密码用户不列出），客户端不能靠自动列出用户，必须手输用户名 `panda` 与密码。

### 2. 唯一推荐接入地址（BR-6.1）

- 推荐地址 = **中枢入口的 Emby 协议路径**（由 BR-10 的统一入口反代到 Emby）。
- 与 Emby 原生地址的差异必须写清：原生 `:8096` 不对外推荐；现状客户端连的 `:18096`（MP 的 Emby302 反代入口）随 MP 下线而废弃。
- 客户端经中枢入口访问，不直连 Emby 原生端口（INV-4）。
- **前提**：反代必须原样透传 Emby 的 302（Location 指向 115 直链），也不得代理 115 流量（见 BR-5）。

### 3. 接入手册与二维码（BR-6.3 / BR-6.4）

- 因 SSDP 自动发现失效（现状只有绿联 agent 应答），**指引必须包含手填地址**。
- 中枢生成可扫描二维码（内容 = 入口地址）与配置片段；每个客户端类型一页步骤。
- 验收标准：未配置设备按指引 5 分钟内接入并起播。

### 4. 家外接入（BR-6.5，决策：沿用 frp）

- 继续用现有 frp 与自有公网服务器，暴露中枢入口。已定入口形态：公网 `http://103.39.66.167:60725`（frp `60725` → gateway `0.0.0.0:8080` → 中枢 `127.0.0.1:8081` → Emby `127.0.0.1:8096`），客户端地址为 `http://103.39.66.167:60725/emby`；内网入口 `http://172.16.0.13:8080`（`server.lan_base_url`），客户端地址 `http://172.16.0.13:8080/emby`。
- 家外地址与局域网地址分别列出；认证方式按 BR-10（Emby 协议路径由 Emby 自己认证，中枢路径统一认证）。
- 媒体库只有一套（`.strm` 内容为中枢 302 换链地址，UA 学习后可回写 115 直链），客户端只需按所在网络切换入口地址，不做双库；**302 换链地址按当次请求 Host 派生**，客户端连哪个入口就拿那个入口的地址（2026-12-30 落地）。
- 公网带宽有限：播放流量由客户端直连 115（302），不经 frp。

### 5. 认证与地址的边界

- BR-10.3：Emby 协议路径的认证由 Emby 自己负责，入口层不覆盖 → 客户端带 Emby 凭据（username/password 或 token）。
- 中枢自有页面（BR-7/9/11 等）走中枢自己的统一认证。

## 实现落地（2026-12-31 本地落地；2026-12-30 已部署 xibei16g 验证，commit `14dd8b1`）

### 代码位置

| 内容 | 位置 |
|---|---|
| 接入信息构建（推荐/LAN/WAN 地址、二维码内容、差异/认证说明、地址硬要求、3 类设备步骤、矩阵、5 分钟自测清单、`Snippet()`、`ValidatePath`） | `internal/onboard/onboard.go` |
| 单测（地址拼接与区分、二维码=推荐地址、步骤/硬要求覆盖、矩阵含家外行、认证说明、自测清单、配置片段） | `internal/onboard/onboard_test.go` |
| 配置项 `server.lan_base_url` / `server.wan_base_url` 与 `Server.EntryBaseURL()` / `LanBase()` / `WanBase()`（空回退 `server.base_url`） | `internal/config/config.go`（`internal/config/config_test.go:TestServerAccessURLs`） |
| `/onboard` SSR 页面与接线（`handleOnboardPage` 渲染、`prepareWeb` 调 `onboard.Build`） | `internal/server/web.go`（`internal/server/web_test.go:TestOnboardPageContent`） |
| 离线断言（BR-6 共 22 条：推荐地址=入口+`/emby`、二维码数据=推荐地址、片段含推荐/LAN/WAN 三地址与 `Emby`/`/emby`/认证/自动发现提示、矩阵覆盖 ≥3 类、`ValidatePath`、认证/差异/硬要求说明、3 类设备步骤、自测清单、`config.Server` 回退与去尾斜杠、真实 `/onboard` 页面 httptest 渲染 200） | `cmd/pandanexus/verify.go`（`verifyBR6(st, v)`） |
| 配置示例 | `deploy/config.example.yaml`（`lan_base_url` / `wan_base_url` 注释示例：公网 `http://103.39.66.167:60725`、内网 `http://172.16.0.13:8080`） |

### 配置项

| 键 | 默认 | 说明 |
|---|---|---|
| `server.base_url` | `""` | 对外基地址；空则回退 `http://` + `server.addr`（去尾斜杠） |
| `server.lan_base_url` | `""` | 局域网入口基地址；留空回退 `server.base_url`（线上示例 `http://172.16.0.13:8080`） |
| `server.wan_base_url` | `""` | 家外/公网入口基地址；留空回退 `server.base_url`（线上示例 `http://103.39.66.167:60725`） |

- 三个基地址去尾斜杠后各拼一层 `/emby`：`RecommendedBaseURL` / `LANURL` / `WANURL`；`QRPayload = RecommendedBaseURL`。

### `/onboard` 页面内容

- 展示推荐地址（公网入口 + `/emby`）、局域网地址、家外地址、二维码（PNG data URI，payload = 推荐地址，`qrcode.Encode(..., Medium, 256)`）。
- 与原生地址的差异（`DiffNote`：中枢入口 `/emby` 原样透传 302、不代理 115 流量、入口层不覆盖 Emby 认证；原生 `:8096` 不推荐；旧 MP `:18096` 废弃）。
- 认证方式（`AuthNote`：`/emby` 由 Emby 自己认证；公网匿名 `Users/Public` 返回空列表，必须手输用户名和密码；中枢自有页面走中枢会话；媒体库只有一套，家外只换入口地址）。
- 地址硬要求（`CommonNotes`：必须带且只带一层 `/emby`；不要写 `:8096` / `:18096`；漏 `/emby` 会看到中枢登录页；不要依赖 SSDP 自动发现；可匿名访问 `GET <地址>/System/Info/Public` 核对 ServerId/版本；保存后确认能看到「电影」库并能起播/拖动）。
- 各设备步骤（`Profiles`×3：iOS/macOS SenPlayer、PC Emby 客户端破解版、Android/平板/电视/Apple TV 任意 Emby 协议客户端）与客户端矩阵（`Matrix` 含家外行与局域网行）。
- 可复制配置片段 `Snippet()`：服务器地址（唯一推荐）/ 局域网 / 家外 / 协议 Emby / 认证（公网需手输用户名 panda 与密码）/ 路径（必须带且只带一层 `/emby`）/ 自动发现（不要用，SSDP 失效，必须手填）。
- 5 分钟自测清单（`Checklist`）：地址末尾带且只带一层 `/emby`；匿名 `GET <地址>/System/Info/Public` 返回 200 且 ServerId 与原生 Emby 一致；漏 `/emby` 得 303 → `/login`（中枢登录页）；登录后点开条目能起播并拖动；`/emby/Sessions` 可见客户端会话。

### 与实测口径一致（[br-08-emby-api-probe.md](br-08-emby-api-probe.md) §4.2）

- 公网入口 `http://103.39.66.167:60725`（frp `60725` → gateway `0.0.0.0:8080` → 中枢 `127.0.0.1:8081` → Emby `127.0.0.1:8096`）；地址必须带且只带一层 `/emby`；漏 `/emby` → 303 到中枢 `/login`。
- 公网匿名 `/emby/Users/Public` 返回 `[]`，必须手输用户名 `panda` + 密码；SSDP 自动发现失效；鉴权由 Emby 自己负责。
- ServerId `27eb353a39c645a7931e577727156acd`、Emby `4.10.3.0`；xibei16g 网卡 IP `172.16.0.13`。
- 验证状态：`go build`/`vet`/`test` 全过；`verify` **PASS=146 FAIL=0**（含 BR-6 22 条），见 [verify-offline.md](verify-offline.md)。

### 部署验证（xibei16g，2026-12-30，commit `14dd8b1`）

- 构建与部署：`git archive HEAD` 干净主干交叉编译 linux/amd64（`CGO_ENABLED=0`）→ scp `.new` 原子替换 → `pandanexus` + `pandanexus-gateway` 重启，均 `active`。
- 服务器配置 `/opt/pandanexus/config.yaml`（先备份）`server` 段补 `lan_base_url: "http://172.16.0.13:8080"`、`wan_base_url: "http://103.39.66.167:60725"`，`base_url` 保持 `http://103.39.66.167:60725`。
- 线上实测：`/healthz`=`ok`；`/api/v1/health` `status=ok db=ok`；公网 `http://103.39.66.167:60725/emby/System/Info/Public` → 200（`Id=27eb353a39c645a7931e577727156acd`、`Version=4.10.3.0`）；公网 `/emby/Users/Public` → `[]`（必须手输账号）；`/onboard` 匿名 → 303 `/login`（已登录页面渲染由 verify 的 httptest 覆盖）。
- 验收口径（用户 2026-12-30 确认）：**以 xibei16g 公网入口验证为准，不要求盒子/内网实测**；当前部署保持 xibei16g，盒子等全部能力验证无误后再考虑。

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| iOS / macOS 客户端 | — | **SenPlayer** | 用户现用 |
| PC 客户端 | — | **Emby 客户端（破解版）** | 用户现用正常，不干预 |
| 其它设备客户端 | 白名单 / 不限 | **不限，任何支持 Emby 协议的客户端** | 用户决定：只要求能连 Emby 即可 |
| 家外接入 | 沿用 frp / 新方案 | **沿用 frp 公网** | 用户决定，与访谈第 8 轮一致 |
| 推荐入口 | Emby 原生 8096 / MP 的 18096 / 中枢入口 | **中枢入口的 Emby 协议路径** | INV-4；18096 随 MP 下线 |

## 未决问题

- [x] 中枢入口对外暴露的域名/端口形态（BR-10 定）→ **已定（2026-12-31）**：公网 `http://103.39.66.167:60725`（frp `60725` → gateway `0.0.0.0:8080` → 中枢 `127.0.0.1:8081` → Emby `127.0.0.1:8096`）；地址必须带且只带一层 `/emby`；LAN/WAN 由 `server.lan_base_url` / `server.wan_base_url` 配置（留空回退 `server.base_url`），线上内网入口 `http://172.16.0.13:8080`
- [x] 局域网入口地址已定：由 `server.lan_base_url` 配置（xibei16g 网卡 `172.16.0.13`、gateway `0.0.0.0:8080` ⇒ `http://172.16.0.13:8080/emby`）；**验收口径以 xibei16g 公网入口验证为准，不要求盒子/内网实测**

## 风险

- Emby 自动发现失效，指引必须含手填地址
- 官方 App 在免费版受限（BR-6.2）
- 中枢反代若改写 302 或代理 115 流量，会破坏「流量走 115」的前提
