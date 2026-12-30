# 中枢外部 watchdog（BR-7 技术方案 §3）

中枢内置巡检之外的**外部轻量探活**：一个 systemd timer 每 60s 调一次 shell 脚本，只做
「HTTP 健康检查 + 推送 + 留痕」，**不做任何业务操作**。它解决的是「中枢进程挂了，告警跟着一起停」
这个单点——即使中枢 / 告警管理器全挂，探活与推送仍独立运行。

## 与中枢内置巡检的区别

| | 中枢内置巡检（`internal/health`） | 外部 watchdog（本目录） |
|---|---|---|
| 运行位置 | 中枢进程内 | 独立进程 + systemd timer（中枢之外） |
| 检查内容 | 存活 / 功能可用 / 深探测（BR-7.4–7.5、§4 全部探测项） | **只有一项**：`GET /healthz`（进程活着 + HTTP 能应答） |
| 故障判定 | dedupe key 状态机 `open → resolved` | 连续失败 N 次（默认 3）→ 判定不可用 |
| 告警去向 | `health.Manager` → notifier 适配器（AstrBot） | 同一通道（AstrBot Open API）或通用 webhook；默认 `none` 只记日志 |
| 历史与页面 | 落库 `probe_record` / `alert_state` / `notify_log`，健康页可见 | 只落本地 `watchdog.log` + 状态文件（`state`） |
| 覆盖的故障 | 功能降级、静默故障（限流、直链失效、跨盘失败…） | **中枢整体不可用**（进程死 / 端口不通 / HTTP 非 200） |
| 挂了会怎样 | 中枢挂 → 内置巡检与告警一起停 | 独立于中枢，仍会告警 |

两者互补：内置巡检管「功能是否可用」，外部 watchdog 管「中枢是否还活着」。外部探活只探
`/healthz`（不探 `/api/v1/health`，避免把中枢的 DB/依赖问题与进程存活混在一起，也避免探活机
承担中枢业务查询的开销）。若要更严格，把 `PROBE_URL` 指向 `/api/v1/health` 并调
`PROBE_EXPECT_BODY` 即可（脚本本身不改）。

## 部署物

| 文件 | 用途 |
|---|---|
| `pandanexus-watchdog.sh` | 探活脚本（POSIX sh，需 `curl`）：探活 → 状态机 → 推送 → 留痕 |
| `watchdog.env.example` | 配置模板（EnvironmentFile，安装到 `/etc/pandanexus-watchdog.env`，600） |
| `pandanexus-watchdog.service` | systemd `Type=oneshot` unit |
| `pandanexus-watchdog.timer` | systemd timer（开机 30s 后首次，此后每 60s） |
| `install.sh` | 安装脚本（装脚本 + 配置模板 + unit + 启用 timer） |

## 安装

在**中枢之外的机器**（或同机但独立于中枢进程）执行：

```bash
# 把整个 deploy/watchdog/ 目录拷到目标机后执行
bash deploy/watchdog/install.sh

# 可调：PREFIX=/opt/pandanexus/watchdog  ENV_FILE=/etc/pandanexus-watchdog.env
#       TIMER_SEC=60  NO_START=1（只装不启用）
```

安装脚本做的事：脚本装到 `/opt/pandanexus/watchdog/`；`watchdog.env.example` 装到
`/etc/pandanexus-watchdog.env`（**已存在则不覆盖**，权限 600）；unit 装到 `/etc/systemd/system/`；
`mkdir /var/lib/pandanexus-watchdog`；`daemon-reload` + `enable --now pandanexus-watchdog.timer`。

> 当前 xibei16g 上中枢与 watchdog 同机（中枢只绑 `127.0.0.1:8080`，`PROBE_URL` 用默认值即可）。
> 同机部署解决的是「中枢进程挂」的单点；电源/网络故障域仍共享（见 br-07 §风险）。

## 配置（环境变量 / `/etc/pandanexus-watchdog.env`）

完整说明见 `watchdog.env.example`，要点：

| 变量 | 默认 | 说明 |
|---|---|---|
| `PROBE_URL` | `http://127.0.0.1:8080/healthz` | 探活地址 |
| `PROBE_EXPECT_STATUS` / `PROBE_EXPECT_BODY` | `200` / `ok` | 判定健康的 HTTP 状态与响应体片段（`PROBE_EXPECT_BODY=` 空则不看响应体） |
| `PROBE_TIMEOUT` | `5` | 单次探活超时（秒） |
| `FAIL_THRESHOLD` | `3` | 连续失败达此次数 → 告警（约 3 分钟，满足 BR-A6 ≤5 分钟） |
| `RECOVER_NOTIFY` | `1` | 恢复时也推恢复通知（BR-7.7） |
| `STATE_DIR` | `/var/lib/pandanexus-watchdog` | 状态文件 `state` 与日志 `watchdog.log` 所在目录 |
| `LOG_FILE` | `$STATE_DIR/watchdog.log` | 留痕日志（留空只走 stdout/journald） |
| `NOTIFY_CHANNEL` | `none` | `none`（只记日志）/ `astrbot` / `webhook` |
| `NOTIFY_ATTEMPTS` / `NOTIFY_RETRY_DELAY` / `NOTIFY_TIMEOUT` | `3` / `2` / `10` | 推送重试次数、间隔秒、单次超时（BR-7.10） |
| `ASTRBOT_BASE_URL` / `ASTRBOT_API_KEY` / `ASTRBOT_UMO` | `http://127.0.0.1:16185` / 空 / 空 | 走 AstrBot 时用；缺 key 或 umo → **跳过只记日志，不报错** |
| `WEBHOOK_URL` / `WEBHOOK_TOKEN` | 空 | 走通用 webhook 时用；缺 URL → 跳过只记日志。`WEBHOOK_TOKEN` 作 `Authorization: Bearer` |

**告警通道现状（2026-12-30）**：用户决定告警通道先搁置（中枢侧 `notifier.astrbot.enabled=false`），
所以 watchdog 默认 `NOTIFY_CHANNEL=none`——探活、状态机、告警/恢复都照常跑，但消息**只进日志不推送**。
要开推送只需改 `NOTIFY_CHANNEL`（AstrBot 的 key 与 umo 与中枢侧同源，可复用同一个会话 umo）。

## 状态机与行为

1. 探活失败 → `FAIL_COUNT++`，记首次失败时间；未达阈值只记 `WARN` 日志。
2. `FAIL_COUNT >= FAIL_THRESHOLD` 且当前不是告警中 → 置 `STATE=firing`，记 `ERROR` 日志，**推一次**告警。
3. 告警中继续失败 → **不重复推**（BR-7.8），每 10 次失败记一条 `WARN` 留痕（含持续时长）。
4. 探活成功 → 计数清零；若此前 `STATE=firing`，推一次**恢复通知**（BR-7.7，`RECOVER_NOTIFY=1` 时）。
5. 推送失败 → 按 `NOTIFY_ATTEMPTS` 重试，全部失败记 `ERROR` 日志「notify 放弃」（BR-7.10 留痕），
   不影响脚本退出码，也不改变状态机（告警仍算已触发，避免反复推送刷屏）。
6. 脚本**恒返回 0**（除非用法/配置错误）：探活失败不是 unit failed，systemd timer 不会因此标红。

留痕位置：`/var/lib/pandanexus-watchdog/watchdog.log`（每次状态变化一行，ISO UTC 时间戳）+
`journalctl -u pandanexus-watchdog.service`。状态文件 `state` 是 `KEY=value`：
`FAIL_COUNT / STATE / FIRST_FAIL_AT / FIRST_FAIL_EPOCH / LAST_ALERT_AT`。

## 验证

```bash
# 1) timer 在跑、周期 60s
systemctl list-timers pandanexus-watchdog.timer --no-pager
systemctl status pandanexus-watchdog.timer --no-pager | head -8

# 2) 立刻探活一次，看日志（健康时无输出是正常的：只在状态变化时记日志）
systemctl start pandanexus-watchdog.service
/opt/pandanexus/watchdog/pandanexus-watchdog.sh status
tail -n 20 /var/lib/pandanexus-watchdog/watchdog.log

# 3) 演练：制造连续失败（把 PROBE_URL 指到不通的端口，或在测试机上停掉中枢）
PROBE_URL=http://127.0.0.1:1/healthz FAIL_THRESHOLD=2 \
  STATE_DIR=/tmp/pnx-wd-test NOTIFY_CHANNEL=none \
  /opt/pandanexus/watchdog/pandanexus-watchdog.sh        # 跑两次 → 第 2 次记「告警触发」
PROBE_URL=http://127.0.0.1:1/healthz FAIL_THRESHOLD=2 \
  STATE_DIR=/tmp/pnx-wd-test /opt/pandanexus/watchdog/pandanexus-watchdog.sh   # 第 3 次 → 不重复推
# 恢复：把 PROBE_URL 指回可达地址再跑一次 → 记「恢复」

# 4) 推送通道自测（当前 NOTIFY_CHANNEL=none 时只会打印「notify 跳过」）
/opt/pandanexus/watchdog/pandanexus-watchdog.sh test-notify
# 临时用 AstrBot 测一条：
NOTIFY_CHANNEL=astrbot ASTRBOT_BASE_URL=http://127.0.0.1:16185 \
  ASTRBOT_API_KEY=<KEY> ASTRBOT_UMO=<平台名:会话ID> \
  /opt/pandanexus/watchdog/pandanexus-watchdog.sh test-notify
```

## 注意

- `ASTRBOT_API_KEY` 属凭据：只写在 `/etc/pandanexus-watchdog.env`（600，root），不进仓库、不进日志
  （脚本只记录「notify 失败 + HTTP 状态 + 响应体前 200 字节」，不回显 key）。
- 探活只发一个 `GET /healthz`，无业务请求、无副作用；60s 一次对中枢与宿主负载可忽略。
- 推送体（webhook）：`{"source":"pandanexus-watchdog","level":"critical|resolved|info","status":"firing|resolved|test","target":...,"host":...,"message":...,"fail_count":N,"first_failure_at":...,"ts":...}`。
- AstrBot 通道复用中枢同一格式：`POST {ASTRBOT_BASE_URL}/api/im/message`，`Authorization: Bearer <key>`，
  体 `{"umo":...,"message":...,"type":"text"}`（直投平台会话，不经 LLM、不耗 token）。
