#!/usr/bin/env bash
# 安装 mihomo（Clash Meta 内核）作为 PandaNexus 的**本地代理出口**。
#
# 定位：只在本机提供 7890（mixed）与 9090（控制口）两个端口，供中枢按需调用；
#       不做全局代理（不开 TUN / redir / tproxy，不改系统路由）。
#
# 用法：
#   SUB_URL_FILE=/path/to/subscription_url bash deploy/mihomo/install.sh
# 环境变量：
#   PREFIX      安装目录（默认 /opt/pandanexus/proxy）
#   VERSION     mihomo 版本（默认 v1.19.36）
#   MIHOMO_BIN  本地已有的 mihomo 二进制（给了就跳过下载）
#   SUB_URL_FILE 存放订阅 URL 的文件（该文件只应含一行 URL；用完请删）
#
# 注意：订阅 URL 与 controller secret 属凭据，安装脚本会把配置写成 600。
set -euo pipefail

PREFIX="${PREFIX:-/opt/pandanexus/proxy}"
VERSION="${VERSION:-v1.19.36}"
BIN="$PREFIX/mihomo"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if [ -z "${SUB_URL_FILE:-}" ] || [ ! -s "${SUB_URL_FILE:-}" ]; then
  echo "用法：SUB_URL_FILE=/path/to/url bash $0" >&2
  exit 2
fi
SUB_URL="$(head -n1 "$SUB_URL_FILE" | tr -d '\r\n')"
case "$SUB_URL" in
  http://*|https://*) ;;
  *) echo "订阅 URL 非法" >&2; exit 2 ;;
esac

id pandanexus >/dev/null 2>&1 || useradd -r -s /usr/sbin/nologin pandanexus
mkdir -p "$PREFIX/providers"

# 1) 二进制：优先用本地提供的（服务器直连 GitHub 慢），否则下载
if [ ! -x "$BIN" ]; then
  if [ -n "${MIHOMO_BIN:-}" ] && [ -f "${MIHOMO_BIN:-}" ]; then
    cp "$MIHOMO_BIN" "$BIN"
  else
    tmp=$(mktemp)
    curl -sSL --max-time 300 -o "$tmp" \
      "https://github.com/MetaCubeX/mihomo/releases/download/${VERSION}/mihomo-linux-amd64-${VERSION}.gz"
    gunzip -c "$tmp" > "$BIN"
    rm -f "$tmp"
  fi
  chmod +x "$BIN"
fi
chown pandanexus:pandanexus "$BIN"

# 2) 配置：套用示例，替换订阅 URL 与 secret
SECRET="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
sed -e "s|REPLACE_WITH_SUBSCRIPTION_URL|${SUB_URL}|" \
    -e "s|REPLACE_WITH_RANDOM_SECRET|${SECRET}|" \
    "$HERE/config.example.yaml" > "$PREFIX/config.yaml"
chown pandanexus:pandanexus "$PREFIX/config.yaml"
chmod 600 "$PREFIX/config.yaml"

# 3) systemd unit
cp "$HERE/mihomo.service" /etc/systemd/system/mihomo.service
systemctl daemon-reload
systemctl enable --now mihomo

sleep 4
systemctl is-active mihomo
"$BIN" -t -d "$PREFIX" -f "$PREFIX/config.yaml" 2>&1 | tail -2
ss -ltn | grep -E ':7890|:9090' || true
chmod 600 "$PREFIX"/providers/*.yaml 2>/dev/null || true

cat <<EOF

下一步：
  1) 中枢配置加一行（只改这一行，别用 example 覆盖整个 config.yaml）：
       proxy:
         url: "http://127.0.0.1:7890"
  2) systemctl restart pandanexus
  3) 验证（应拿到 TMDB 自己的响应，而不是网络错误）：
       curl -sS -x http://127.0.0.1:7890 -o /dev/null -w '%{http_code}\n' \\
         https://api.themoviedb.org/3/configuration
EOF
