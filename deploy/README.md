# 部署说明（开发期：公网服务器 → 稳定后迁移盒子）

> 阶段说明：**当前部署在 `xibei16g`（公网 16G Debian 13 服务器），开发/测试完成后再迁移回 8G 盒子。**
> 方案依据：[architecture.md](../tech/architecture.md)（单二进制中枢 + SQLite + SSR）、[cross-cutting.md](../tech/cross-cutting.md)（T-1.1 宿主 / T-1.4 单端口）。
> 开发期部署形态：**systemd 单服务**（不做容器化；迁移盒子时再按 T-1.2 改 docker compose，或沿用 systemd）。

## 目录约定

```
/opt/pandanexus/
├── bin/pandanexus          # 单二进制（交叉编译 linux/amd64，CGO_ENABLED=0）
├── config.yaml             # 配置（参考 deploy/config.example.yaml）
├── data/                   # SQLite + raw + reports
│   └── pandanexus.db
└── media/                  # 媒体库根：.strm + nfo + 图片（Emby 侧只读挂载）
```

## 首次部署（xibei16g）

在开发机执行：

```bash
export PATH="$HOME/.local/go/bin:$PATH"
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/pandanexus-linux-amd64 ./cmd/pandanexus

ssh xibei16g 'id pandanexus >/dev/null 2>&1 || useradd -r -s /usr/sbin/nologin pandanexus'
ssh xibei16g 'mkdir -p /opt/pandanexus/{bin,data,media} && chown -R pandanexus:pandanexus /opt/pandanexus'
scp bin/pandanexus-linux-amd64 xibei16g:/opt/pandanexus/bin/pandanexus
scp deploy/config.example.yaml xibei16g:/opt/pandanexus/config.yaml
scp deploy/pandanexus.service xibei16g:/etc/systemd/system/pandanexus.service
scp deploy/pandanexus-gateway.service xibei16g:/etc/systemd/system/pandanexus-gateway.service
ssh xibei16g 'chmod +x /opt/pandanexus/bin/pandanexus && systemctl daemon-reload && systemctl enable --now pandanexus pandanexus-gateway'
```

## 验证

```bash
ssh xibei16g 'systemctl status pandanexus --no-pager | head -12'
ssh xibei16g 'curl -sS http://127.0.0.1:8080/healthz'          # -> ok
ssh xibei16g 'curl -sS http://127.0.0.1:8080/api/v1/health'    # -> {"status":"ok",...}
ssh xibei16g 'curl -sS http://127.0.0.1:8080/api/v1/config'    # 密钥为 ***
ssh xibei16g 'curl -sS http://127.0.0.1:8080/ | head -5'       # SSR 首页
```

开发期入口层为内置 `pandanexus gateway`（独立进程 `pandanexus-gateway.service`，`gateway.addr` 默认 `0.0.0.0:8080`），中枢 `server.addr` 只绑 `127.0.0.1:8081`（不直接暴露公网）；公网由 frp `60725` 映射到网关 `8080`，只开入口一个口（frps `134.175.163.213:7000`，xibei16g 上 `frpc.service` 运行 `/usr/local/bin/frpc -c /etc/frp/frpc.toml`，代理 `pandanexus-gateway` 映射 `60725 → 127.0.0.1:8080`；线上 frp 公网入口 `http://134.175.163.213:60725`、旧 NAT 直通 `http://103.39.66.167:60725` 暂留、内网 `http://172.16.0.13:8080`）。**中枢不代理播放流**（BR-5.2）。

### frp 入口（可配置项）

公网入口链路：`frps（134.175.163.213:7000）→ frpc（本机 systemd frpc.service）→ pandanexus gateway 127.0.0.1:8080`。配置模板在 `deploy/frp/`，**所有参数都是可配置项**：

| 配置项 | 位置 | 说明 |
|---|---|---|
| `serverAddr` / `serverPort` | `/etc/frp/frpc.toml` | frps 地址与 bindPort |
| `auth.token` | `/etc/frp/frpc.toml` | 与 frps 的 `auth.token` 一致（凭据，`chmod 600`，不进仓库） |
| `proxies[].name` | `/etc/frp/frpc.toml` | 代理名（线上 `pandanexus-gateway`） |
| `proxies[].localIP` / `localPort` | `/etc/frp/frpc.toml` | 本机 gateway 地址（线上 `127.0.0.1:8080`，即 `gateway.addr`） |
| `proxies[].remotePort` | `/etc/frp/frpc.toml` | **公网入口端口**（线上 `60725`；需在 frps 主机 ufw/安全组放行） |
| `server.base_url` / `server.lan_base_url` / `server.wan_base_url` / `playback.base_url` | `/opt/pandanexus/config.yaml` | 公网/局域网/家外入口地址（`/onboard` 页、二维码、配置片段与接入手册中「主机 / 端口 / 路径」分栏示例均随配置变化，不写死） |

安装/更新：

```bash
# 在 xibei16g（或盒子）上：frpc 二进制放 /usr/local/bin/frpc（与 frps 同版本，线上 0.69.1）
scp deploy/frp/frpc.service xibei16g:/etc/systemd/system/frpc.service
# /etc/frp/frpc.toml 按 deploy/frp/frpc.toml.example 填好（token 用线上值），chmod 600
ssh xibei16g 'systemctl daemon-reload && systemctl enable --now frpc && systemctl is-active frpc'
```

迁盒子时 frps 端零改动：把 frpc 二进制 + `/etc/frp/frpc.toml` + `frpc.service` 平移到盒子，按需改 `localIP/localPort` 与 `remotePort`，并把 `config.yaml` 的入口地址配置项改成盒子的公网入口即可。

## 更新代码

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/pandanexus-linux-amd64 ./cmd/pandanexus
# 运行中的二进制不能被直接覆盖（ETXTBSY）：先上传成 .new 再原子替换
scp bin/pandanexus-linux-amd64 xibei16g:/opt/pandanexus/bin/pandanexus.new
ssh xibei16g 'chmod +x /opt/pandanexus/bin/pandanexus.new && mv -f /opt/pandanexus/bin/pandanexus.new /opt/pandanexus/bin/pandanexus && systemctl restart pandanexus pandanexus-gateway'
```

重启节奏（V-5d）：短时间内连续多次 `systemctl restart` 时，旧进程可能还握着 SQLite 写锁，新进程启动瞬间可能报 `serve: 打开数据库: store: pragma "PRAGMA journal_mode=WAL;": database is locked (5)`。代码侧已加锁冲突短重试（约 5s 窗口），运维侧仍建议：重启后 `sleep 2` 并 `systemctl is-active pandanexus` / 探一下 `/healthz` 再确认（要连着重启，先等上一次的进程真退干净）。

配置文件改动后：`scp deploy/config.example.yaml xibei16g:/opt/pandanexus/config.yaml` 后 `systemctl restart pandanexus`（真实 config 里已填的密钥项不要用 example 覆盖）。

## Emby API Key 口径（不用找用户要）

中枢的 `emby.api_key` 是**中枢自持的应用级 key**：它在 Emby 自己的令牌表里 —— Emby 容器内 `/config/data/authentication.db` 的 `Tokens_2` 表，`AppName=PandaNexus` 且 `IsActive=1` 的那一行（xibei16g 上宿主路径 `/opt/emby/config/data/authentication.db`）。

- 首次部署 / 换机器 / 迁盒子：从那台 Emby 的 `authentication.db` 里按上面的条件取回，直接写进 `config.yaml` 的 `emby.api_key`（**不经对话传递、不进仓库**）。
- 同一张表里 `IsActive=0` 的是失效旧令牌，**别用**；其他 AppName 的令牌（如播放器自己建的）不要动。
- 核验：`curl -H "X-Emby-Token: <key>" http://127.0.0.1:8096/System/Info` 返回 200 即有效；服务器上 `pandanexus guard check` 四项全 ok 也说明这把 key 够用（BR-8 Inspector 靠它读 Emby 库选项与服务器配置）。
- 症状对照：Emby 一律回 `Access token is invalid or expired` 时，先查这张令牌表，**不要直接找用户要 key**（曾经就是把 TMDB Token 误填进 `emby.api_key` 导致的）。

**时区**：xibei16g 系统时区已设为 `Asia/Shanghai`（`timedatectl set-timezone Asia/Shanghai`）。夜间执行窗口配置 `transfer.night_window: "02:00-08:00"` + `transfer.night_window_tz: "Asia/Shanghai"`（显式指定判定时区，避免宿主时区变化导致窗口错位）。

## 迁移到 8G 盒子

要动的东西只有三处：

1. 二进制换成盒子的架构（arm64 / amd64）；
2. `config.yaml` 里的 `data.dir` / `media.root` 指向盒子的 `/media`（宿主 bind mount），并补上 `emby.base_url`、`proxy.url`、`netdisk.*`；
3. 入口层（`pandanexus gateway`）在盒子上接管 `/`、`/api/*` → 中枢，`/emby/*` → Emby 8096，`/play/{pickcode}` 换链；公网只由 frpc 映射入口端口。

迁移时按 `docs/tech/architecture.md` 的拓扑对齐，并在 `docs/todo.md` 记录切换日期与回退方式。

## 出网代理出口（mihomo，按需调用）

中枢需要访问墙外源（TMDB 刮削、境外搜盘源、GitHub feed）时走一个**本地代理出口**。
定位是「只提供一个本地端口给中枢按需调用」，**不做全局代理**：不开 TUN / redir / tproxy、不改系统路由、墙内流量（115 / 夸克 / Emby / 播放）永远直连。

```bash
# 1) 准备订阅 URL 文件（只含一行 URL，属凭据，用完即删）
printf '%s' "$SUBSCRIPTION_URL" > /root/sub_url.txt && chmod 600 /root/sub_url.txt

# 2) 安装（脚本会写 600 的配置、装 systemd unit、开机自启）
SUB_URL_FILE=/root/sub_url.txt bash deploy/mihomo/install.sh
# 服务器直连 GitHub 慢时，可先在本地下好 mihomo 二进制再传：
#   MIHOMO_BIN=/tmp/mihomo-linux-amd64 SUB_URL_FILE=/root/sub_url.txt bash deploy/mihomo/install.sh

# 3) 中枢接线（只改这一行，勿用 example 覆盖整个 config.yaml）
#    proxy:
#      url: "http://127.0.0.1:7890"
ssh xibei16g 'systemctl restart pandanexus'

# 4) 验证：应拿到 TMDB 自己的响应（401=key 无效；200=key 有效），而不是连接错误
ssh xibei16g 'curl -sS -x http://127.0.0.1:7890 -o /dev/null -w "%{http_code}\n" https://api.themoviedb.org/3/configuration'
```

红线（改动前先读）：

- 代理口只绑 `127.0.0.1`，`allow-lan: false`——**绝不公网暴露**（现状里 frp 映射端口即公网裸奔）。
- 订阅 URL 与 controller secret 属凭据：配置文件 600，provider 文件 600，不进日志/报告/仓库。
- 中枢侧 `proxy.url` 非法时**直接报错不静默直连**（`internal/httpclient`），避免「以为走了代理、实际裸奔」。
- 只让需要墙外的那几个客户端用代理：115 / 夸克 / Emby / 302 播放链路一律直连。

部署物：

| 文件 | 用途 |
|---|---|
| `deploy/mihomo/config.example.yaml` | mihomo 配置模板（端口、订阅 provider、节点组、规则） |
| `deploy/mihomo/mihomo.service` | systemd unit（非 root 运行、NoNewPrivileges、只写 proxy 目录） |
| `deploy/mihomo/install.sh` | 安装脚本（写 600 配置、装 unit、开机自启、打印接线提示） |

## 通知通道（BR-7，AstrBot）

中枢的告警通过**通知通道适配器**推送；当前实现的是 **AstrBot 通道**（同服务器上的 AstrBot 4.30，
面板 `127.0.0.1:16185`，已连微信个人号与 QQ 官方机器人）。AstrBot 的 Open API 会把消息
**直接投递到平台会话，不经过 LLM、不耗 token**。

启用步骤：

```bash
# 1) 在 AstrBot 面板（http://127.0.0.1:16185，用户名 astrbot）→ API 密钥 → 新建，
#    scope 勾 im → 复制 key（key 不进仓库、不进日志）
# 2) 绑定 key 到中枢（存凭据库，AES-GCM 加密；页面或 CLI 二选一）
curl -sS -b pn_session=$COOKIE -X POST http://127.0.0.1:8081/api/v1/notify/astrbot/key \
  -H 'Content-Type: application/json' -d '{"api_key":"<KEY>"}'
#    或： sudo -u pandanexus /opt/pandanexus/bin/pandanexus notify set-key
#    或： 健康页「通知通道」卡片 → 粘贴 key → 「绑定 Key（存凭据库）」
# 3) 找目标会话 umo：先在微信里给 bot 发一句话（平台要求对方先发过消息），
#    再看 AstrBot 会话列表里该会话的 umo（格式 <平台名>:<会话ID>，如 weixin_oc:xxxx）
sudo -u pandanexus /opt/pandanexus/bin/pandanexus notify bots   # 列出已连接的平台 id
# 4) 在 config.yaml 填 umo 并打开开关（api_key 留空即走凭据库）
#      notifier:
#        astrbot:
#          enabled: true
#          base_url: "http://127.0.0.1:16185"
#          umo: "weixin_oc:xxxx"
#    然后 systemctl restart pandanexus
# 5) 验证（能收到即链路通）
sudo -u pandanexus /opt/pandanexus/bin/pandanexus notify test
#    或：健康页「发送测试消息」按钮 / POST /api/v1/notify/test
```

要点：

- 缺 `api_key` 或 `umo` 时通道**跳过并记日志**，不报错、不空投（启动日志里能看到原因）。
- 告警去重、失败重试、`notify_log` 留痕、恢复通知（BR-7.7/7.8/7.10）都由中枢的 `health.Manager` 统一处理，
  astrbot 只是一个投递通道。
- 通道地址只在本机（`127.0.0.1`），不经公网。

## 中枢外部 watchdog（BR-7 §3，探活 + 推送）

中枢内置巡检之外还有一层**外部轻量探活**：独立进程 + systemd timer 每 60s 跑一次
`deploy/watchdog/pandanexus-watchdog.sh`，只做「`GET /healthz` + 推送 + 留痕」，**不做业务操作**。
它解决的是「中枢进程挂了，告警跟着一起停」的单点：中枢整个挂掉时，探活与告警仍独立运行。

安装（xibei16g 上中枢只绑 `127.0.0.1:8080`，同机装即可；也可装到 frp 公网服务器并改 `PROBE_URL`）：

```bash
scp -r deploy/watchdog xibei16g:/tmp/pandanexus-watchdog
ssh xibei16g 'bash /tmp/pandanexus-watchdog/install.sh'
# 安装脚本：脚本 → /opt/pandanexus/watchdog/；配置 → /etc/pandanexus-watchdog.env（600，已存在则不覆盖）；
#           unit → /etc/systemd/system/pandanexus-watchdog.{service,timer}；状态目录 /var/lib/pandanexus-watchdog
```

关键环境变量（完整表见 `deploy/watchdog/watchdog.env.example` 与 `deploy/watchdog/README.md`）：

| 变量 | 默认 | 说明 |
|---|---|---|
| `PROBE_URL` | `http://127.0.0.1:8080/healthz` | 探活地址 |
| `PROBE_EXPECT_STATUS` / `PROBE_EXPECT_BODY` | `200` / `ok` | 健康判定（响应体片段留空则不看响应体） |
| `FAIL_THRESHOLD` | `3` | 连续失败达此次数 → 告警（60s 周期下约 3 分钟，满足 BR-A6 ≤5 分钟） |
| `RECOVER_NOTIFY` | `1` | 恢复时也推恢复通知（BR-7.7） |
| `STATE_DIR` / `LOG_FILE` | `/var/lib/pandanexus-watchdog` / 其下 `watchdog.log` | 状态文件 `state` 与留痕日志 |
| `NOTIFY_CHANNEL` | `none` | `none`（只记日志）/ `astrbot` / `webhook` |
| `ASTRBOT_BASE_URL` / `ASTRBOT_API_KEY` / `ASTRBOT_UMO` | `http://127.0.0.1:16185` / 空 / 空 | 走 AstrBot（`POST /api/im/message`，与中枢同一格式）；缺 key 或 umo → 跳过只记日志不报错 |
| `WEBHOOK_URL` / `WEBHOOK_TOKEN` | 空 | 走通用 webhook（可选 Bearer）；缺 URL → 跳过只记日志 |

**告警通道现状**：用户 2026-12-30 决定告警通道先搁置（中枢 `notifier.astrbot.enabled=false`），
所以 watchdog 默认 `NOTIFY_CHANNEL=none`：探活/状态机/告警与恢复照常跑，但消息**只进日志不推送**。
要开推送改 `NOTIFY_CHANNEL=astrbot`（或 `webhook`）并填齐对应配置，然后
`systemctl restart pandanexus-watchdog.timer`（AstrBot 的 key/umo 与中枢侧同源，可复用）。

验证：

```bash
ssh xibei16g 'systemctl list-timers pandanexus-watchdog.timer --no-pager'
ssh xibei16g 'systemctl start pandanexus-watchdog.service'
ssh xibei16g '/opt/pandanexus/watchdog/pandanexus-watchdog.sh status'      # state / fail_count / threshold
ssh xibei16g 'tail -n 20 /var/lib/pandanexus-watchdog/watchdog.log'        # 只在状态变化时记一行
ssh xibei16g '/opt/pandanexus/watchdog/pandanexus-watchdog.sh test-notify' # 推送自测（none 时只打印跳过）
ssh xibei16g 'journalctl -u pandanexus-watchdog.service -n 20 --no-pager'
```

与中枢内置巡检的区别：内置巡检（`internal/health`）管**功能可用与静默故障**（限流、直链失效、跨盘失败…，
落库 + 健康页可见）；外部 watchdog 只管**中枢是否还活着**（`/healthz`），独立于中枢进程，中枢挂了它还在。
两者互补，不要互相替代。

部署物：

| 文件 | 用途 |
|---|---|
| `deploy/watchdog/pandanexus-watchdog.sh` | 探活脚本（POSIX sh + curl）：探活、连续失败计数、去重推送、恢复通知、留痕 |
| `deploy/watchdog/watchdog.env.example` | 配置模板（EnvironmentFile → `/etc/pandanexus-watchdog.env`，600） |
| `deploy/watchdog/pandanexus-watchdog.service` | systemd `Type=oneshot` unit（`StateDirectory`，NoNewPrivileges） |
| `deploy/watchdog/pandanexus-watchdog.timer` | timer：开机 30s 后首次，此后每 60s |
| `deploy/watchdog/install.sh` | 安装脚本（装脚本/配置/unit 并 `enable --now` timer） |
| `deploy/watchdog/README.md` | 环境变量全表、状态机行为、演练与排障 |

## 配置项说明

见 `deploy/config.example.yaml` 注释；密钥类（Cookie / API Key / 代理地址）由中枢侧按 `***` 脱敏，不落日志、不回显。
