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
ssh xibei16g 'chmod +x /opt/pandanexus/bin/pandanexus && systemctl daemon-reload && systemctl enable --now pandanexus'
```

## 验证

```bash
ssh xibei16g 'systemctl status pandanexus --no-pager | head -12'
ssh xibei16g 'curl -sS http://127.0.0.1:8080/healthz'          # -> ok
ssh xibei16g 'curl -sS http://127.0.0.1:8080/api/v1/health'    # -> {"status":"ok",...}
ssh xibei16g 'curl -sS http://127.0.0.1:8080/api/v1/config'    # 密钥为 ***
ssh xibei16g 'curl -sS http://127.0.0.1:8080/ | head -5'       # SSR 首页
```

开发期 `server.addr` 只绑 `127.0.0.1:8080`（不直接暴露公网）；需要外部访问时走 SSH 隧道或后续的入口层（Caddy 单端口 + 路径分流，公网只开一个口）。**中枢不代理播放流**（BR-5.2）。

## 更新代码

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/pandanexus-linux-amd64 ./cmd/pandanexus
# 运行中的二进制不能被直接覆盖（ETXTBSY）：先上传成 .new 再原子替换
scp bin/pandanexus-linux-amd64 xibei16g:/opt/pandanexus/bin/pandanexus.new
ssh xibei16g 'chmod +x /opt/pandanexus/bin/pandanexus.new && mv -f /opt/pandanexus/bin/pandanexus.new /opt/pandanexus/bin/pandanexus && systemctl restart pandanexus'
```

配置文件改动后：`scp deploy/config.example.yaml xibei16g:/opt/pandanexus/config.yaml` 后 `systemctl restart pandanexus`（真实 config 里已填的密钥项不要用 example 覆盖）。

**时区**：xibei16g 系统时区已设为 `Asia/Shanghai`（`timedatectl set-timezone Asia/Shanghai`）。夜间执行窗口配置 `transfer.night_window: "02:00-08:00"` + `transfer.night_window_tz: "Asia/Shanghai"`（显式指定判定时区，避免宿主时区变化导致窗口错位）。

## 迁移到 8G 盒子

要动的东西只有三处：

1. 二进制换成盒子的架构（arm64 / amd64）；
2. `config.yaml` 里的 `data.dir` / `media.root` 指向盒子的 `/media`（宿主 bind mount），并补上 `emby.base_url`、`proxy.url`、`netdisk.*`；
3. 入口层（Caddy）在盒子上接管 `/`、`/api/*` → 中枢，`/emby/*` → Emby 8096；公网只由 frpc 映射入口端口。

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

## 配置项说明

见 `deploy/config.example.yaml` 注释；密钥类（Cookie / API Key / 代理地址）由中枢侧按 `***` 脱敏，不落日志、不回显。
