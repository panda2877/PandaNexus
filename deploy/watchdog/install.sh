#!/usr/bin/env bash
# 安装 PandaNexus 中枢外部 watchdog（BR-7 技术方案 §3）。
#
# 定位：中枢之外的轻量探活（systemd timer 每 60s 跑一次），只做「HTTP 健康检查 + 推送 + 留痕」，
#       不做业务操作。解决「中枢进程挂了，告警跟着一起停」的单点。
#
# 用法（在被探活的中枢之外的机器上，或同机独立进程跑）：
#   bash deploy/watchdog/install.sh
#
# 环境变量：
#   PREFIX       安装目录（默认 /opt/pandanexus/watchdog）
#   ENV_FILE     配置文件路径（默认 /etc/pandanexus-watchdog.env）
#   NO_START=1   只装不 enable/start（默认装完直接启用 timer）
#   TIMER_SEC    探活周期秒数（默认 60，写进 timer 的 OnUnitActiveSec）
set -euo pipefail

PREFIX="${PREFIX:-/opt/pandanexus/watchdog}"
ENV_FILE="${ENV_FILE:-/etc/pandanexus-watchdog.env}"
TIMER_SEC="${TIMER_SEC:-60}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

command -v curl >/dev/null 2>&1 || { echo "缺少 curl，先装 curl" >&2; exit 1; }
case "$TIMER_SEC" in ''|*[!0-9]*) echo "TIMER_SEC 必须是整数秒" >&2; exit 2 ;; esac

# 1) 脚本
mkdir -p "$PREFIX"
install -m 0755 "$HERE/pandanexus-watchdog.sh" "$PREFIX/pandanexus-watchdog.sh"

# 2) 配置：已存在就不覆盖（避免盖掉真实 key / 已调好的 URL）
if [ -f "$ENV_FILE" ]; then
  echo "保留已有配置：$ENV_FILE"
else
  install -m 0600 "$HERE/watchdog.env.example" "$ENV_FILE"
  echo "已写入配置模板：$ENV_FILE（权限 600，按需改 PROBE_URL / NOTIFY_CHANNEL）"
fi

# 3) systemd unit（timer 周期按 TIMER_SEC 落地）
sed "s|^OnUnitActiveSec=.*|OnUnitActiveSec=${TIMER_SEC}s|" \
  "$HERE/pandanexus-watchdog.timer" > /etc/systemd/system/pandanexus-watchdog.timer
install -m 0644 "$HERE/pandanexus-watchdog.service" /etc/systemd/system/pandanexus-watchdog.service
mkdir -p /var/lib/pandanexus-watchdog
systemctl daemon-reload

# 4) 启用 timer（默认只 enable --now，不先跑一次探活）
if [ "${NO_START:-0}" = "1" ]; then
  systemctl enable pandanexus-watchdog.timer
  echo "已 enable timer（NO_START=1，未启动）：systemctl start pandanexus-watchdog.timer"
else
  systemctl enable --now pandanexus-watchdog.timer
fi

cat <<EOF

安装完成：
  脚本     $PREFIX/pandanexus-watchdog.sh
  配置     $ENV_FILE（600）
  unit     /etc/systemd/system/pandanexus-watchdog.{service,timer}
  周期     ${TIMER_SEC}s
  状态目录 /var/lib/pandanexus-watchdog（state + watchdog.log）

验证与排障：
  systemctl list-timers pandanexus-watchdog.timer --no-pager
  systemctl start pandanexus-watchdog.service      # 立刻探活一次
  $PREFIX/pandanexus-watchdog.sh status            # 当前状态（连续失败数 / 是否告警中）
  $PREFIX/pandanexus-watchdog.sh test-notify       # 用当前通道发测试消息
  tail -n 20 /var/lib/pandanexus-watchdog/watchdog.log
  journalctl -u pandanexus-watchdog.service -n 30 --no-pager

默认 NOTIFY_CHANNEL=none：只记日志、不推送（告警通道搁置期）。
要开推送：改 $ENV_FILE 里 NOTIFY_CHANNEL=astrbot（填 ASTRBOT_API_KEY / ASTRBOT_UMO）
或 NOTIFY_CHANNEL=webhook（填 WEBHOOK_URL），然后 systemctl restart pandanexus-watchdog.timer。
EOF
