#!/usr/bin/env python3
"""deploy/load-sample-report.py — 汇总 BR-07 / V-5「待补 24h 观察」数据（只读）

读取：
  1) 采样日志（deploy/load-sample.sh 输出的 /tmp/pnx-load-24h.log）：24h 峰值/均值/增长曲线；
  2) 业务库 /opt/pandanexus/data/pandanexus.db（只读 mode=ro）：
     - probe_record 按 target 的小时分小时聚合：n / 失败数 / p50 / p95 / 相邻间隔中位数与最大；
     - alert_state 中 probe:% 与 cross_validate% 的开合次数与持续时长，并额外用 probe_record
       的连续失败段推导真实开合次数（alert_state 只保留每个 dedupe_key 最近一段）。

用法（本机无库，从开发机经 ssh 执行）：
  ssh xibei16g 'python3 - --log /tmp/pnx-load-24h.log --db /opt/pandanexus/data/pandanexus.db' \\
    < deploy/load-sample-report.py

参数：
  --log <路径>           采样日志（默认 /tmp/pnx-load-24h.log）
  --db <路径>            SQLite 库（默认 /opt/pandanexus/data/pandanexus.db）
  --hours <N>            观察窗口（默认 24，从当前时刻往前；若日志起点更晚则从日志起点起算）
  --no-collapse-links    不把 target 以 link/ 开头的深探测折叠为 link/*（默认折叠）
  --top <N>              明细表最多显示多少行（默认 0 = 全部）

只读：不写 DB、不写日志，仅打印到 stdout。
"""
import argparse
import re
import sqlite3
import statistics
import sys
from collections import defaultdict
from datetime import datetime, timedelta, timezone

CST = timezone(timedelta(hours=8))
FAIL_RESULTS = {"failed", "fail", "timeout"}


def parse_iso(ts):
    """解析 RFC3339（容忍纳秒小数与 Z 后缀）为 aware UTC datetime。"""
    if not ts:
        return None
    m = re.match(r"^(\d{4}-\d{2}-\d{2})[T ](\d{2}:\d{2}:\d{2})(?:\.(\d+))?(Z|[+-]\d{2}:?\d{2})?$", ts.strip())
    if not m:
        return None
    d, t, frac, tz = m.groups()
    base = datetime.strptime(d + " " + t, "%Y-%m-%d %H:%M:%S").replace(tzinfo=timezone.utc)
    if frac:
        base = base.replace(microsecond=int((frac + "000000")[:6]))
    if tz and tz != "Z":
        sign = 1 if tz[0] == "+" else -1
        hh = int(tz[1:3])
        mm = int(tz[-2:])
        base = base - sign * timedelta(hours=hh, minutes=mm)
    return base


def parse_kv_line(line):
    out = {}
    for tok in line.strip().split():
        if "=" in tok:
            k, v = tok.split("=", 1)
            out[k] = v
    return out


def to_float(v):
    try:
        return float(v)
    except (TypeError, ValueError):
        return None


def to_int(v):
    try:
        return int(float(v))
    except (TypeError, ValueError):
        return None


def load_log(path):
    rows = []
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            for line in f:
                line = line.strip()
                if not line or "err=sample_failed" in line or "ts=" not in line:
                    continue
                kv = parse_kv_line(line)
                ts = parse_iso(kv.get("ts", ""))
                if ts is None:
                    continue
                load = kv.get("load", "")
                load1 = load5 = load15 = None
                parts = load.split(",") if load and load != "-" else []
                if len(parts) == 3:
                    load1, load5, load15 = (to_float(x) for x in parts)
                rows.append({
                    "ts": ts,
                    "load1": load1,
                    "load5": load5,
                    "load15": load15,
                    "pid": to_int(kv.get("pid")),
                    "rss_kb": to_int(kv.get("rss_kb")),
                    "cpu_pct": to_float(kv.get("cpu_pct")),
                    "mem_available_kb": to_int(kv.get("mem_available_kb")),
                    "db_bytes": to_int(kv.get("db_bytes")),
                    "wal_bytes": to_int(kv.get("wal_bytes")),
                    "probe_rows": to_int(kv.get("probe_rows")),
                })
    except OSError:
        pass
    rows.sort(key=lambda r: r["ts"])
    return rows


def percentile(sorted_vals, p):
    if not sorted_vals:
        return None
    if len(sorted_vals) == 1:
        return sorted_vals[0]
    k = (len(sorted_vals) - 1) * p
    lo = int(k)
    hi = min(lo + 1, len(sorted_vals) - 1)
    frac = k - lo
    return sorted_vals[lo] + (sorted_vals[hi] - sorted_vals[lo]) * frac


def fmt_num(v, nd=2):
    if v is None:
        return "-"
    if isinstance(v, float):
        return f"{v:.{nd}f}"
    return str(v)


def fmt_dur(sec):
    if sec is None:
        return "-"
    sec = int(round(sec))
    h, rem = divmod(sec, 3600)
    m, s = divmod(rem, 60)
    if h:
        return f"{h}h{m:02d}m{s:02d}s"
    if m:
        return f"{m}m{s:02d}s"
    return f"{s}s"


def report_samples(samples):
    print("=" * 78)
    print("1) 采样日志（宿主 / 中枢进程 / DB / probe_record 增长）")
    print("=" * 78)
    if not samples:
        print("  无有效采样行")
        return None
    t0, t1 = samples[0]["ts"], samples[-1]["ts"]
    span_h = (t1 - t0).total_seconds() / 3600.0
    print(f"  样本数: {len(samples)}  窗口: {t0.isoformat()} → {t1.isoformat()} "
          f"(UTC, {span_h:.2f}h / {span_h*60:.0f}min)")

    # 采样间隔稳定性
    gaps = [(samples[i]["ts"] - samples[i - 1]["ts"]).total_seconds()
            for i in range(1, len(samples))]
    if gaps:
        big = [g for g in gaps if g > 90]
        print(f"  采样间隔: 中位 {statistics.median(gaps):.1f}s  最大 {max(gaps):.0f}s  "
              f">90s 缺口 {len(big)} 次")

    def stat(key, label, nd=2):
        vals = [r[key] for r in samples if r[key] is not None]
        if not vals:
            print(f"  {label}: -")
            return
        sv = sorted(vals)
        print(f"  {label}: n={len(vals)}  mean={statistics.fmean(vals):.{nd}f}  "
              f"p50={percentile(sv, 0.5):.{nd}f}  p95={percentile(sv, 0.95):.{nd}f}  "
              f"max={max(vals):.{nd}f}  min={min(vals):.{nd}f}")

    stat("load1", "loadavg 1m")
    stat("load5", "loadavg 5m")
    stat("load15", "loadavg 15m")
    stat("rss_kb", "MainPID RSS (KiB)", 0)
    stat("cpu_pct", "%CPU (ps pcpu)")
    stat("mem_available_kb", "MemAvailable (KiB)", 0)
    stat("wal_bytes", "WAL bytes", 0)

    def grow(key, label, scale=1, unit="", nd=2):
        vals = [(r["ts"], r[key]) for r in samples if r[key] is not None]
        if len(vals) < 2:
            print(f"  {label}: -")
            return
        span = (vals[-1][0] - vals[0][0]).total_seconds() / 3600.0
        delta = (vals[-1][1] - vals[0][1]) / scale
        rate = delta / span if span > 0 else 0.0
        print(f"  {label}: {vals[0][1]/scale:.{nd}f} → {vals[-1][1]/scale:.{nd}f}{unit}  "
              f"Δ={delta:+.{nd}f}{unit}  速率={rate:+.2f}{unit}/h  投影24h={rate*24:+.2f}{unit}")

    grow("db_bytes", "DB 大小", 1024 * 1024, " MiB")
    grow("wal_bytes", "WAL 大小", 1024 * 1024, " MiB")
    grow("probe_rows", "probe_record 行数", 1, " rows", 0)
    vals = [(r["ts"], r["probe_rows"]) for r in samples if r["probe_rows"] is not None]
    if len(vals) >= 2:
        span_min = (vals[-1][0] - vals[0][0]).total_seconds() / 60.0
        if span_min > 0:
            print(f"  probe_record 写入速率: {(vals[-1][1]-vals[0][1])/span_min:.2f} 行/分钟 "
                  f"≈ {(vals[-1][1]-vals[0][1])/span_min*1440:.0f} 行/天")

    # 采样缺失的数分钟段（中枢重启/故障期间 MainPID 不可取）
    bad_pid = sum(1 for r in samples if r["pid"] in (None, 0, -1))
    print(f"  MainPID 不可用样本: {bad_pid}")
    return samples[0]["ts"]


def connect_ro(db_path):
    return sqlite3.connect(f"file:{db_path}?mode=ro", uri=True, timeout=5)


def report_probes(db_path, since_dt, collapse_links=True, top=0):
    print()
    print("=" * 78)
    print(f"2) probe_record 按 target 分小时聚合（UTC+8 / Asia/Shanghai，since {since_dt.astimezone(CST).isoformat()}）")
    print("=" * 78)
    con = connect_ro(db_path)
    try:
        rows = con.execute(
            "SELECT target, kind, result, elapsed_ms, created_at FROM probe_record "
            "WHERE created_at >= ? ORDER BY created_at ASC, id ASC",
            (since_dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),),
        ).fetchall()
    finally:
        con.close()

    if not rows:
        print("  窗口内无 probe_record")
        return

    grouped = defaultdict(list)
    for target, kind, result, elapsed_ms, created_at in rows:
        ts = parse_iso(created_at)
        if ts is None:
            continue
        key_target = "link/*" if (collapse_links and target.startswith("link/")) else target
        hour = ts.astimezone(CST).strftime("%Y-%m-%d %H:00")
        grouped[(key_target, kind, hour)].append((ts, result, elapsed_ms))

    header = (f"  {'hour(+08)':<16} {'target':<28} {'kind':<8} {'n':>4} {'fail':>4} {'ns':>3} "
              f"{'p50ms':>7} {'p95ms':>8} {'maxms':>8} {'iv_med':>8} {'iv_max':>8}")
    print(header)
    print("  " + "-" * (len(header) - 2))
    lines = []
    for (target, kind, hour), items in sorted(grouped.items()):
        items.sort(key=lambda x: x[0])
        n = len(items)
        fail = sum(1 for _, res, _ in items if res in FAIL_RESULTS)
        ns = sum(1 for _, res, _ in items if res == "no_signal")
        elapsed = sorted(ms for _, _, ms in items if isinstance(ms, (int, float)))
        p50 = percentile(elapsed, 0.5)
        p95 = percentile(elapsed, 0.95)
        mx = elapsed[-1] if elapsed else None
        ivs = [(items[i][0] - items[i - 1][0]).total_seconds() for i in range(1, n)]
        iv_med = statistics.median(ivs) if ivs else None
        iv_max = max(ivs) if ivs else None
        lines.append(
            f"  {hour:<16} {target:<28} {kind:<8} {n:>4} {fail:>4} {ns:>3} "
            f"{fmt_num(p50, 1):>7} {fmt_num(p95, 1):>8} {fmt_num(mx, 1):>8} "
            f"{fmt_num(iv_med, 1):>8} {fmt_num(iv_max, 1):>8}"
        )
    for ln in (lines[:top] if top and top > 0 else lines):
        print(ln)
    if top and top > 0 and len(lines) > top:
        print(f"  ...（共 {len(lines)} 行，已截断至 {top}）")


def report_alerts(db_path, since_dt):
    print()
    print("=" * 78)
    print("3) 告警开合与持续时长（probe:% / cross_validate%）")
    print("=" * 78)
    con = connect_ro(db_path)
    try:
        alert_rows = con.execute(
            "SELECT dedupe_key, level, state, first_seen_at, resolved_at, updated_at "
            "FROM alert_state WHERE dedupe_key LIKE 'probe:%' OR dedupe_key LIKE 'cross_validate%' "
            "ORDER BY dedupe_key"
        ).fetchall()
        probe_rows = con.execute(
            "SELECT target, result, created_at FROM probe_record "
            "WHERE created_at >= ? ORDER BY target, created_at ASC, id ASC",
            (since_dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),),
        ).fetchall()
    finally:
        con.close()

    print("  [3a] alert_state 当前/最近一段（只保留每个 dedupe_key 最后一段开合）：")
    if not alert_rows:
        print("    无 probe:% / cross_validate% 记录")
    else:
        now = datetime.now(timezone.utc)
        for key, level, state, first_seen, resolved_at, updated_at in alert_rows:
            t0 = parse_iso(first_seen)
            t1 = parse_iso(resolved_at)
            if t0 and t1:
                dur = (t1 - t0).total_seconds()
                dur_s = fmt_dur(dur)
            elif t0 and state == "open":
                dur_s = fmt_dur((now - t0).total_seconds()) + " (open)"
            else:
                dur_s = "-"
            print(f"    {key:<30} {level:<8} {state:<8} first={first_seen or '-'} "
                  f"resolved={resolved_at or '-'} dur={dur_s}")

    print()
    print("  [3b] 由 probe_record 连续失败段推导的开合（窗口内）：")
    by_target = defaultdict(list)
    for target, result, created_at in probe_rows:
        ts = parse_iso(created_at)
        if ts is None:
            continue
        by_target[target].append((ts, result))

    # 映射：alert_state 的 probe:<target> => target；cross_validate:<x> => cross_validate_<x>（及前缀匹配）
    watched = []
    for target in sorted(by_target):
        if target.startswith("cross_validate"):
            watched.append(target)
        elif not target.startswith("link/"):
            watched.append(target)

    if not watched:
        print("    窗口内无相关 target")
        return
    now = datetime.now(timezone.utc)
    for target in watched:
        items = by_target[target]
        episodes = []
        cur_start = None
        cur_fail = 0
        prev_ts = None
        for ts, result in items:
            is_fail = result in FAIL_RESULTS
            if is_fail:
                if cur_start is None:
                    cur_start = ts
                    cur_fail = 0
                cur_fail += 1
            elif cur_start is not None:
                # 下一个非失败样本即视为恢复时刻
                episodes.append((cur_start, ts, cur_fail, False))
                cur_start = None
                cur_fail = 0
            prev_ts = ts
        if cur_start is not None:
            episodes.append((cur_start, now, cur_fail, True))

        if not episodes:
            continue
        durs = [(end - start).total_seconds() for start, end, _, _ in episodes]
        open_ep = [e for e in episodes if e[3]]
        detail = ", ".join(
            f"{s.astimezone(CST).strftime('%m-%d %H:%M')}→{'now' if ongoing else e.astimezone(CST).strftime('%m-%d %H:%M')}"
            f"({fmt_dur((e - s).total_seconds())}, {n}次失败)"
            for s, e, n, ongoing in episodes
        )
        print(f"    {target:<28} 开合={len(episodes)} 次  open中={len(open_ep)}  "
              f"总时长={fmt_dur(sum(durs))}  最长={fmt_dur(max(durs))}  次: {detail}")


def main():
    ap = argparse.ArgumentParser(description="BR-07 24h 观察数据汇总（只读）")
    ap.add_argument("--log", default="/tmp/pnx-load-24h.log")
    ap.add_argument("--db", default="/opt/pandanexus/data/pandanexus.db")
    ap.add_argument("--hours", type=float, default=24.0)
    ap.add_argument("--no-collapse-links", action="store_true")
    ap.add_argument("--top", type=int, default=0)
    args = ap.parse_args()

    samples = load_log(args.log)
    log_start = report_samples(samples)

    now = datetime.now(timezone.utc)
    # 窗口起点：now - hours；若采样日志起点更晚（刚开始攒数据），以日志起点为准
    since = now - timedelta(hours=args.hours)
    if log_start is not None and log_start > since:
        since = log_start
    try:
        report_probes(args.db, since, collapse_links=not args.no_collapse_links, top=args.top)
        report_alerts(args.db, since)
    except sqlite3.Error as exc:
        print(f"\n[DB 错误] {exc}（只读打开 {args.db} 失败；请确认权限与路径）", file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
