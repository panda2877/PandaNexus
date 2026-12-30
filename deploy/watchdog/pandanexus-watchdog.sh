#!/bin/sh
# PandaNexus 中枢外部 watchdog（BR-7 技术方案 §3）
#
# 定位：中枢之外的轻量探活——只做「HTTP 健康检查 + 推送 + 留痕」，
#       不做任何业务操作。解决「中枢进程挂了，告警跟着一起停」的单点。
#
# 用法：
#   pandanexus-watchdog.sh                # 探活一次（systemd timer 每 60s 调一次）
#   pandanexus-watchdog.sh status         # 打印当前状态（连续失败次数 / 是否告警中）
#   pandanexus-watchdog.sh test-notify    # 用当前通道发一条测试消息（验证链路）
#   pandanexus-watchdog.sh -c FILE ...    # 指定配置文件（默认 /etc/pandanexus-watchdog.env）
#
# 配置：环境变量，或 EnvironmentFile 风格的配置文件（KEY=value，值含空格请加引号）。
# 全部变量与默认值见 deploy/watchdog/watchdog.env.example。
#
# 退出码：0 = 本次探活已处理（无论探活成功失败；失败由状态机与告警表达），
#         2 = 用法/配置错误。systemd timer 不会因为中枢挂了而报 unit failed。
set -eu

CONFIG_FILE="${WATCHDOG_CONFIG:-/etc/pandanexus-watchdog.env}"
CMD="run"

# 解析参数（-c 配置文件 / 子命令）
while [ $# -gt 0 ]; do
  case "$1" in
    -c|--config)
      [ $# -ge 2 ] || { echo "用法：$0 [-c 配置文件] [status|test-notify]" >&2; exit 2; }
      CONFIG_FILE="$2"; shift 2 ;;
    -h|--help)
      sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    run|status|test-notify)
      CMD="$1"; shift ;;
    *)
      echo "未知参数：$1（可用：status | test-notify | -c FILE）" >&2; exit 2 ;;
  esac
done

# 配置文件（可缺省：缺省时全部走环境变量默认值）
if [ -n "$CONFIG_FILE" ] && [ -f "$CONFIG_FILE" ]; then
  # shellcheck disable=SC1090
  . "$CONFIG_FILE"
fi

# ---- 默认值（全部可被环境变量 / 配置文件覆盖）----
PROBE_URL="${PROBE_URL:-http://127.0.0.1:8080/healthz}"
PROBE_EXPECT_STATUS="${PROBE_EXPECT_STATUS:-200}"
PROBE_EXPECT_BODY="${PROBE_EXPECT_BODY:-ok}"
PROBE_TIMEOUT="${PROBE_TIMEOUT:-5}"
FAIL_THRESHOLD="${FAIL_THRESHOLD:-3}"
RECOVER_NOTIFY="${RECOVER_NOTIFY:-1}"
STATE_DIR="${STATE_DIR:-/var/lib/pandanexus-watchdog}"
LOG_FILE="${LOG_FILE:-$STATE_DIR/watchdog.log}"

# 推送通道：none（只记日志，默认）| astrbot | webhook
NOTIFY_CHANNEL="${NOTIFY_CHANNEL:-none}"
NOTIFY_ATTEMPTS="${NOTIFY_ATTEMPTS:-3}"
NOTIFY_RETRY_DELAY="${NOTIFY_RETRY_DELAY:-2}"
NOTIFY_TIMEOUT="${NOTIFY_TIMEOUT:-10}"
ASTRBOT_BASE_URL="${ASTRBOT_BASE_URL:-http://127.0.0.1:16185}"
ASTRBOT_API_KEY="${ASTRBOT_API_KEY:-}"
ASTRBOT_UMO="${ASTRBOT_UMO:-}"
WEBHOOK_URL="${WEBHOOK_URL:-}"
WEBHOOK_TOKEN="${WEBHOOK_TOKEN:-}"

STATE_FILE="$STATE_DIR/state"

# 数值兜底
case "$FAIL_THRESHOLD" in ''|*[!0-9]*) FAIL_THRESHOLD=3 ;; esac
[ "$FAIL_THRESHOLD" -ge 1 ] 2>/dev/null || FAIL_THRESHOLD=3
case "$NOTIFY_ATTEMPTS" in ''|*[!0-9]*) NOTIFY_ATTEMPTS=3 ;; esac
[ "$NOTIFY_ATTEMPTS" -ge 1 ] 2>/dev/null || NOTIFY_ATTEMPTS=1
case "$PROBE_TIMEOUT" in ''|*[!0-9]*) PROBE_TIMEOUT=5 ;; esac

mkdir -p "$STATE_DIR" 2>/dev/null || true

WORK=""
cleanup() { if [ -n "$WORK" ]; then rm -rf "$WORK" 2>/dev/null || true; fi; }
trap cleanup EXIT INT TERM
WORK="$(mktemp -d 2>/dev/null || echo "/tmp/pnx-watchdog.$$")"
mkdir -p "$WORK"

now_utc() { date -u +%Y-%m-%dT%H:%M:%SZ; }
now_epoch() { date -u +%s; }

# 日志：stdout（journald 收集）+ LOG_FILE 留痕（设 LOG_FILE= 空则只走 stdout）
log() {
  _lvl="$1"; shift
  _line="$(now_utc) [$_lvl] $*"
  printf '%s\n' "$_line"
  if [ -n "$LOG_FILE" ]; then
    printf '%s\n' "$_line" >> "$LOG_FILE" 2>/dev/null || true
  fi
}

json_escape() {
  printf '%s' "$1" \
    | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/\t/\\t/g' \
    | tr -d '\r' \
    | awk 'BEGIN{ORS=""} {if (NR>1) printf "\\n"; printf "%s", $0}'
}

# ---- 状态机：ok -> firing（连续失败达阈值）；firing 期间不重复推送 ----
load_state() {
  FAIL_COUNT=0
  STATE=ok
  FIRST_FAIL_AT=""
  FIRST_FAIL_EPOCH=""
  LAST_ALERT_AT=""
  if [ -f "$STATE_FILE" ]; then
    while IFS='=' read -r _k _v; do
      case "$_k" in
        FAIL_COUNT) FAIL_COUNT="$_v" ;;
        STATE) STATE="$_v" ;;
        FIRST_FAIL_AT) FIRST_FAIL_AT="$_v" ;;
        FIRST_FAIL_EPOCH) FIRST_FAIL_EPOCH="$_v" ;;
        LAST_ALERT_AT) LAST_ALERT_AT="$_v" ;;
      esac
    done < "$STATE_FILE"
  fi
  case "$FAIL_COUNT" in ''|*[!0-9]*) FAIL_COUNT=0 ;; esac
  case "$STATE" in ok|firing) ;; *) STATE=ok ;; esac
}

save_state() {
  _tmp="$STATE_FILE.tmp.$$"
  {
    printf 'FAIL_COUNT=%s\n' "$FAIL_COUNT"
    printf 'STATE=%s\n' "$STATE"
    printf 'FIRST_FAIL_AT=%s\n' "$FIRST_FAIL_AT"
    printf 'FIRST_FAIL_EPOCH=%s\n' "$FIRST_FAIL_EPOCH"
    printf 'LAST_ALERT_AT=%s\n' "$LAST_ALERT_AT"
  } > "$_tmp"
  mv -f "$_tmp" "$STATE_FILE"
}

# ---- 推送通道（复用 AstrBot Open API 或通用 webhook；缺配置只记日志不报错）----
post_json() {
  # $1=url $2=payload $3=可选 Bearer token
  _code="$WORK/code"; _body="$WORK/resp"; _err="$WORK/err"
  if [ -n "${3:-}" ]; then
    _http="$(curl -sS --max-time "$NOTIFY_TIMEOUT" -o "$_body" -w '%{http_code}' \
      -X POST -H 'Content-Type: application/json' -H "Authorization: Bearer $3" \
      --data-binary "$2" "$1" 2>"$_err")" || _http="000"
  else
    _http="$(curl -sS --max-time "$NOTIFY_TIMEOUT" -o "$_body" -w '%{http_code}' \
      -X POST -H 'Content-Type: application/json' \
      --data-binary "$2" "$1" 2>"$_err")" || _http="000"
  fi
  case "$_http" in 2*) return 0 ;; esac
  _detail="$(tr -d '\n' < "$_err" 2>/dev/null || true)"
  [ -s "$_body" ] && _detail="$(head -c 200 "$_body" | tr -d '\n')"
  POST_ERR="HTTP ${_http} ${_detail}"
  return 1
}

notify_astrbot() {
  _text="$1"
  if [ -z "$ASTRBOT_API_KEY" ] || [ -z "$ASTRBOT_UMO" ]; then
    log WARN "notify 跳过：astrbot 缺 ASTRBOT_API_KEY 或 ASTRBOT_UMO（消息仅记日志）"
    return 0
  fi
  _payload="$(printf '{"umo":"%s","message":"%s","type":"text"}' \
    "$(json_escape "$ASTRBOT_UMO")" "$(json_escape "$_text")")"
  _url="${ASTRBOT_BASE_URL%/}/api/im/message"
  _i=1
  while [ "$_i" -le "$NOTIFY_ATTEMPTS" ]; do
    if post_json "$_url" "$_payload" "$ASTRBOT_API_KEY"; then
      log INFO "notify ok：astrbot（第 ${_i}/${NOTIFY_ATTEMPTS} 次尝试）"
      return 0
    fi
    log ERROR "notify 失败：astrbot 第 ${_i}/${NOTIFY_ATTEMPTS} 次：${POST_ERR}"
    _i=$((_i + 1))
    if [ "$_i" -le "$NOTIFY_ATTEMPTS" ]; then sleep "$NOTIFY_RETRY_DELAY"; fi
  done
  log ERROR "notify 放弃：astrbot 通道连续 ${NOTIFY_ATTEMPTS} 次失败（BR-7.10 留痕）"
  return 1
}

notify_webhook() {
  _level="$1"; _text="$2"; _status="$3"
  if [ -z "$WEBHOOK_URL" ]; then
    log WARN "notify 跳过：webhook 缺 WEBHOOK_URL（消息仅记日志）"
    return 0
  fi
  _payload="$(printf '{"source":"pandanexus-watchdog","level":"%s","status":"%s","target":"%s","host":"%s","message":"%s","fail_count":%s,"first_failure_at":"%s","ts":"%s"}' \
    "$(json_escape "$_level")" "$(json_escape "$_status")" "$(json_escape "$PROBE_URL")" \
    "$(json_escape "$(hostname 2>/dev/null || echo unknown)")" "$(json_escape "$_text")" \
    "${FAIL_COUNT:-0}" "$(json_escape "$FIRST_FAIL_AT")" "$(now_utc)")"
  _i=1
  while [ "$_i" -le "$NOTIFY_ATTEMPTS" ]; do
    if post_json "$WEBHOOK_URL" "$_payload" "$WEBHOOK_TOKEN"; then
      log INFO "notify ok：webhook（第 ${_i}/${NOTIFY_ATTEMPTS} 次尝试）"
      return 0
    fi
    log ERROR "notify 失败：webhook 第 ${_i}/${NOTIFY_ATTEMPTS} 次：${POST_ERR}"
    _i=$((_i + 1))
    if [ "$_i" -le "$NOTIFY_ATTEMPTS" ]; then sleep "$NOTIFY_RETRY_DELAY"; fi
  done
  log ERROR "notify 放弃：webhook 通道连续 ${NOTIFY_ATTEMPTS} 次失败（BR-7.10 留痕）"
  return 1
}

notify() {
  # $1=level(critical|resolved) $2=status(firing|resolved) $3=text
  _level="$1"; _status="$2"; _text="$3"
  case "$NOTIFY_CHANNEL" in
    none|"")
      log INFO "notify 跳过：NOTIFY_CHANNEL=none（告警通道搁置期，消息仅记日志）"
      return 0 ;;
    astrbot)
      notify_astrbot "$_text" || true
      return 0 ;;
    webhook)
      notify_webhook "$_level" "$_text" "$_status" || true
      return 0 ;;
    *)
      log WARN "notify 跳过：未知 NOTIFY_CHANNEL='$NOTIFY_CHANNEL'（消息仅记日志）"
      return 0 ;;
  esac
}

# ---- 探活 ----
# 返回 0=健康，1=不健康；原因写入 PROBE_REASON
probe() {
  PROBE_REASON=""
  _rc=0
  _body="$WORK/body"; _err="$WORK/curl.err"
  : > "$_body"
  _code="$(curl -sS --max-time "$PROBE_TIMEOUT" -o "$_body" -w '%{http_code}' "$PROBE_URL" 2>"$_err")" || _rc=$?
  if [ "$_rc" -ne 0 ]; then
    PROBE_REASON="curl 退出码 ${_rc}：$(head -c 200 "$_err" | tr -d '\n')"
    return 1
  fi
  if [ "$_code" != "$PROBE_EXPECT_STATUS" ]; then
    PROBE_REASON="HTTP ${_code}（期望 ${PROBE_EXPECT_STATUS}）"
    return 1
  fi
  if [ -n "$PROBE_EXPECT_BODY" ] && ! grep -qF -- "$PROBE_EXPECT_BODY" "$_body"; then
    PROBE_REASON="响应体不含 '${PROBE_EXPECT_BODY}'：$(head -c 120 "$_body" | tr -d '\n')"
    return 1
  fi
  return 0
}

duration_text() {
  # $1=起始 epoch；输出人类可读时长
  _start="${1:-}"
  case "$_start" in ''|*[!0-9]*) printf '未知'; return ;; esac
  _d=$(( $(now_epoch) - _start ))
  [ "$_d" -lt 0 ] && _d=0
  if [ "$_d" -lt 60 ]; then printf '%ss' "$_d"
  elif [ "$_d" -lt 3600 ]; then printf '%sm%ss' "$((_d / 60))" "$((_d % 60))"
  else printf '%sh%sm' "$((_d / 3600))" "$(((_d % 3600) / 60))"
  fi
}

cmd_run() {
  load_state
  if probe; then
    if [ "$STATE" = "firing" ]; then
      _dur="$(duration_text "$FIRST_FAIL_EPOCH")"
      _msg="$(printf '🔵 [PandaNexus watchdog] 中枢探活恢复\n目标：%s\n恢复时间：%s\n中断持续：%s\n探活机：%s' \
        "$PROBE_URL" "$(now_utc)" "$_dur" "$(hostname 2>/dev/null || echo unknown)")"
      log INFO "恢复：探活成功（此前连续失败 ${FAIL_COUNT} 次，持续 ${_dur}）"
      STATE=ok
      FAIL_COUNT=0
      FIRST_FAIL_AT=""
      FIRST_FAIL_EPOCH=""
      save_state
      if [ "$RECOVER_NOTIFY" = "1" ]; then
        notify resolved resolved "$_msg"
      else
        log INFO "恢复通知关闭（RECOVER_NOTIFY=${RECOVER_NOTIFY}）"
      fi
    else
      if [ "$FAIL_COUNT" -gt 0 ]; then
        log INFO "探活成功（此前连续失败 ${FAIL_COUNT} 次，未达阈值 ${FAIL_THRESHOLD}，计数清零）"
      fi
      FAIL_COUNT=0
      FIRST_FAIL_AT=""
      FIRST_FAIL_EPOCH=""
      STATE=ok
      save_state
    fi
    return 0
  fi

  # 失败
  FAIL_COUNT=$((FAIL_COUNT + 1))
  if [ -z "$FIRST_FAIL_AT" ]; then
    FIRST_FAIL_AT="$(now_utc)"
    FIRST_FAIL_EPOCH="$(now_epoch)"
  fi

  if [ "$STATE" != "firing" ]; then
    if [ "$FAIL_COUNT" -ge "$FAIL_THRESHOLD" ]; then
      STATE=firing
      LAST_ALERT_AT="$(now_utc)"
      _dur="$(duration_text "$FIRST_FAIL_EPOCH")"
      _msg="$(printf '🔴 [PandaNexus watchdog] 中枢探活连续失败 %s 次（阈值 %s），判定不可用\n目标：%s\n最近错误：%s\n首次失败：%s（持续 %s）\n探活机：%s' \
        "$FAIL_COUNT" "$FAIL_THRESHOLD" "$PROBE_URL" "$PROBE_REASON" "$FIRST_FAIL_AT" "$_dur" "$(hostname 2>/dev/null || echo unknown)")"
      log ERROR "告警触发：探活连续失败 ${FAIL_COUNT} 次（阈值 ${FAIL_THRESHOLD}）：${PROBE_REASON}"
      save_state
      notify critical firing "$_msg"
    else
      log WARN "探活失败 ${FAIL_COUNT}/${FAIL_THRESHOLD}：${PROBE_REASON}"
      save_state
    fi
    return 0
  fi

  # 已处于告警中：不重复推送（BR-7.8），只留痕（每 10 次记一条，避免刷日志）
  if [ $((FAIL_COUNT % 10)) -eq 0 ]; then
    log WARN "告警持续中（不重复推送）：已连续失败 ${FAIL_COUNT} 次，首次失败 ${FIRST_FAIL_AT}，持续 $(duration_text "$FIRST_FAIL_EPOCH")：${PROBE_REASON}"
  fi
  save_state
  return 0
}

cmd_status() {
  load_state
  printf 'state=%s\nfail_count=%s\nthreshold=%s\nfirst_failure_at=%s\nlast_alert_at=%s\nprobe_url=%s\nnotify_channel=%s\nstate_file=%s\nlog_file=%s\n' \
    "$STATE" "$FAIL_COUNT" "$FAIL_THRESHOLD" "${FIRST_FAIL_AT:-}" "${LAST_ALERT_AT:-}" \
    "$PROBE_URL" "$NOTIFY_CHANNEL" "$STATE_FILE" "$LOG_FILE"
}

cmd_test_notify() {
  load_state
  _msg="$(printf '🔵 [PandaNexus watchdog] 测试消息（%s，探活机 %s）\n目标：%s\n通道：%s' \
    "$(now_utc)" "$(hostname 2>/dev/null || echo unknown)" "$PROBE_URL" "$NOTIFY_CHANNEL")"
  log INFO "test-notify：channel=${NOTIFY_CHANNEL}"
  case "$NOTIFY_CHANNEL" in
    astrbot) notify_astrbot "$_msg" ;;
    webhook) notify_webhook info "$_msg" test ;;
    *) notify info test "$_msg" ;;
  esac
}

case "$CMD" in
  run) cmd_run ;;
  status) cmd_status ;;
  test-notify) cmd_test_notify ;;
esac
