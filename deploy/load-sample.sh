#!/usr/bin/env bash
# deploy/load-sample.sh — BR-07 / V-5「待补 24h 观察」只读负载采样器
#
# 在 xibei16g 本机运行，每 --interval 秒（默认 60）向 --out（默认 /tmp/pnx-load-24h.log）
# 追加一行 key=value 采样，默认跑 --count 次（默认 1440 = 24h，0 = 一直跑）。
#
# 采样字段（每行）：
#   ts=<UTC ISO8601>                 采样时刻（UTC）
#   load=<1m,5m,15m>                 /proc/loadavg
#   pid=<MainPID>                    systemctl show -p MainPID --value pandanexus
#   rss_kb=<KiB> cpu_pct=<%>         ps -o rss=,pcpu= -p <MainPID>
#   mem_available_kb=<KiB>           /proc/meminfo MemAvailable
#   db_bytes=<bytes>                 /opt/pandanexus/data/pandanexus.db 大小（不存在记 0）
#   wal_bytes=<bytes>                pandanexus.db-wal 大小（不存在记 0）
#   probe_rows=<n|->                 probe_record 行数（python3 sqlite3 以 mode=ro 只读查询，失败记 -）
#
# 约定：
#   - 只读：不写 DB、不改配置、不重启服务、不触发任何探测；只写 --out 与 --pidfile。
#   - set -euo pipefail；单次采样/单字段故障只在行内记 `-`（整行采样失败记 `err=sample_failed`），
#     不会让采样循环退出。
#   - 单实例：已有存活实例（按 --pidfile 判定）默认拒绝启动并 exit 1；加 --replace 先停旧实例。
#   - 分析见同目录 load-sample-report.py（--report 由该脚本负责）：
#       ssh xibei16g 'python3 - --log /tmp/pnx-load-24h.log --db /opt/pandanexus/data/pandanexus.db' \
#         < deploy/load-sample-report.py
#
# 用法：
#   bash deploy/load-sample.sh [--interval 60] [--count 1440] [--out /tmp/pnx-load-24h.log]
#                              [--pidfile /tmp/pnx-load-sample.pid] [--db /opt/pandanexus/data/pandanexus.db]
#                              [--service pandanexus] [--replace]
#   bash deploy/load-sample.sh --help
set -euo pipefail

INTERVAL=60
COUNT=1440
OUT=/tmp/pnx-load-24h.log
PIDFILE=/tmp/pnx-load-sample.pid
DB=/opt/pandanexus/data/pandanexus.db
SERVICE=pandanexus
REPLACE=0

usage() {
  cat <<'EOF'
deploy/load-sample.sh — BR-07 24h 只读负载采样器

用法:
  load-sample.sh [选项]

选项:
  --interval <秒>    采样间隔（默认 60）
  --count <次>       采样次数，0 表示无限（默认 1440 = 24h）
  --out <路径>       采样日志（默认 /tmp/pnx-load-24h.log）
  --pidfile <路径>   pid 文件（默认 /tmp/pnx-load-sample.pid）
  --db <路径>        SQLite 库（默认 /opt/pandanexus/data/pandanexus.db）
  --service <名>     systemd 服务名（默认 pandanexus）
  --replace          已有存活实例则先停掉再启动
  -h, --help         显示本帮助

只读：不写 DB、不改配置、不重启服务、不触发探测。
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --interval) INTERVAL="${2:?--interval 需要参数}"; shift 2 ;;
    --count)    COUNT="${2:?--count 需要参数}"; shift 2 ;;
    --out)      OUT="${2:?--out 需要参数}"; shift 2 ;;
    --pidfile)  PIDFILE="${2:?--pidfile 需要参数}"; shift 2 ;;
    --db)       DB="${2:?--db 需要参数}"; shift 2 ;;
    --service)  SERVICE="${2:?--service 需要参数}"; shift 2 ;;
    --replace)  REPLACE=1; shift ;;
    -h|--help)  usage; exit 0 ;;
    *) echo "未知参数: $1" >&2; usage >&2; exit 2 ;;
  esac
done

[[ "$INTERVAL" =~ ^[0-9]+$ && "$INTERVAL" -gt 0 ]] || { echo "--interval 须为正整数" >&2; exit 2; }
[[ "$COUNT" =~ ^[0-9]+$ ]] || { echo "--count 须为非负整数" >&2; exit 2; }

# 单实例守卫：pidfile 里的 pid 还活着 => 默认拒绝；--replace 则先停旧实例。
if [[ -f "$PIDFILE" ]]; then
  old="$(cat "$PIDFILE" 2>/dev/null || true)"
  if [[ "$old" =~ ^[0-9]+$ ]] && kill -0 "$old" 2>/dev/null; then
    if [[ "$REPLACE" == "1" ]]; then
      kill "$old" 2>/dev/null || true
      for _ in $(seq 1 20); do kill -0 "$old" 2>/dev/null || break; sleep 0.5; done
      kill -9 "$old" 2>/dev/null || true
    else
      echo "load-sample 已在运行 (pid $old)，如需重启请加 --replace" >&2
      exit 1
    fi
  fi
fi

mkdir -p "$(dirname "$OUT")" 2>/dev/null || true
printf '%s\n' "$$" > "$PIDFILE"

cleanup() {
  if [[ "$(cat "$PIDFILE" 2>/dev/null || true)" == "$$" ]]; then
    rm -f "$PIDFILE" 2>/dev/null || true
  fi
}
trap cleanup EXIT INT TERM

probe_rows() {
  python3 - "$DB" <<'PY' 2>/dev/null
import sqlite3, sys
uri = "file:" + sys.argv[1] + "?mode=ro"
con = sqlite3.connect(uri, uri=True, timeout=5)
try:
    print(con.execute("select count(*) from probe_record").fetchone()[0])
finally:
    con.close()
PY
}

sample_once() {
  local ts load pid rss_cpu rss cpu mem db wal rows
  ts="$(date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || echo -)"
  load="$(awk 'NR==1{print $1","$2","$3}' /proc/loadavg 2>/dev/null || echo -)"
  [[ -n "$load" ]] || load=-

  pid="$(systemctl show -p MainPID --value "$SERVICE" 2>/dev/null || true)"
  [[ "$pid" =~ ^[0-9]+$ ]] || pid=-
  rss_cpu=""
  if [[ "$pid" != "-" && "$pid" != "0" ]]; then
    rss_cpu="$(ps -o rss=,pcpu= -p "$pid" 2>/dev/null | awk 'NR==1{print $1","$2}' || true)"
  fi
  if [[ -n "$rss_cpu" ]]; then
    rss="${rss_cpu%,*}"
    cpu="${rss_cpu#*,}"
  else
    rss=-
    cpu=-
  fi

  mem="$(awk '/^MemAvailable:/{print $2; exit}' /proc/meminfo 2>/dev/null || true)"
  [[ -n "$mem" ]] || mem=-
  db="$(stat -c %s "$DB" 2>/dev/null || echo 0)"
  wal="$(stat -c %s "${DB}-wal" 2>/dev/null || echo 0)"
  rows="$(probe_rows 2>/dev/null || echo -)"
  [[ -n "$rows" ]] || rows=-

  printf 'ts=%s load=%s pid=%s rss_kb=%s cpu_pct=%s mem_available_kb=%s db_bytes=%s wal_bytes=%s probe_rows=%s\n' \
    "$ts" "$load" "$pid" "$rss" "$cpu" "$mem" "$db" "$wal" "$rows"
}

start="$(date +%s)"
i=0
while :; do
  i=$((i + 1))
  line="$(sample_once 2>/dev/null || true)"
  if [[ -z "$line" ]]; then
    line="ts=$(date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || echo -) err=sample_failed"
  fi
  printf '%s\n' "$line" >> "$OUT" 2>/dev/null || true

  if [[ "$COUNT" -gt 0 && "$i" -ge "$COUNT" ]]; then
    break
  fi
  target=$((start + i * INTERVAL))
  now="$(date +%s)"
  left=$((target - now))
  if [[ "$left" -gt 0 ]]; then
    sleep "$left"
  else
    sleep 1
  fi
done
