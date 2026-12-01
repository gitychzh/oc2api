#!/usr/bin/env bash
# 读账本，打印每个出口 IP 的日消耗表。
#
# 用途：回答「这个 IP 今天用掉多少额度、还有多少」——额度按调用条数计，
# 中位约 40 条烧穿，所以 requests 列才是关键判据，token 列只作参考。
#
# 用法：
#   ledger_report.sh                 # 今天（UTC 日）
#   ledger_report.sh 2026-12-01      # 指定 UTC 日
#   ledger_report.sh --all           # 全部日期各一行汇总
set -u

LEDGER_DIR="${OC2API_LEDGER_DIR:-/opt/oc2api/data/ledger}"
# Python 解释器可覆盖：本机 Windows 上 `python3` 是应用商店的空壳，
# 而 ECS 上就是标准的 /usr/bin/python3。
PYTHON="${PYTHON:-python3}"
BUDGET="${OC2API_REQUEST_BUDGET:-32}"

day="${1:-$(date -u +%Y-%m-%d)}"

if [[ "$day" == "--all" ]]; then
  "$PYTHON" - "$LEDGER_DIR" <<'PY'
import glob, json, os, sys
rows = []
for p in sorted(glob.glob(os.path.join(sys.argv[1], "*.json"))):
    try:
        d = json.load(open(p, encoding="utf-8"))
    except Exception:
        continue
    t = d.get("totals") or {}
    rows.append((d.get("day", "?"), len(d.get("ips") or {}),
                 t.get("requests", 0), t.get("in", 0), t.get("cached", 0), t.get("out", 0),
                 (d.get("unattributed") or {}).get("requests", 0)))
print(f"{'UTC日 (CST 08:00~次日07:59)':26s} {'IP数':>4s} {'请求':>6s} {'输入(含缓存)':>13s} {'缓存读':>11s} {'输出':>8s} {'无归属':>6s}")
for r in rows:
    print(f"{r[0]:26s} {r[1]:4d} {r[2]:6d} {r[3]:13d} {r[4]:11d} {r[5]:8d} {r[6]:6d}")
PY
  exit 0
fi

f="$LEDGER_DIR/$day.json"
if [[ ! -f "$f" ]]; then
  echo "账本不存在: $f" >&2
  echo "（当天账本每 10 分钟刷新；历史日需要日志文件还在 48h 保留期内）" >&2
  exit 1
fi

"$PYTHON" - "$f" "$BUDGET" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
budget = int(sys.argv[2])
print(f"UTC 日 {d.get('day')}   窗口 {d.get('window_cst')}")
print(f"生成于 {d.get('generated_at')}   源文件 {d.get('source')}")
print()
print(f"{'出口':14s} {'IP':16s} {'请求':>5s} {'额度占用':>9s} {'输入(含缓存)':>13s} {'缓存读':>11s} {'输出':>8s}")
for ip, r in sorted(d.get("ips", {}).items(), key=lambda kv: -kv[1].get("requests", 0)):
    req = r.get("requests", 0)
    pct = f"{req / budget * 100:.0f}%" if budget else "-"
    print(f"{r.get('exit',''):14s} {ip:16s} {req:5d} {pct:>9s} "
          f"{r.get('in',0):13d} {r.get('cached',0):11d} {r.get('out',0):8d}")
u = d.get("unattributed") or {}
if u.get("requests"):
    print(f"{'(无出口归属)':14s} {'(直连腿)':16s} {u['requests']:5d} {'-':>9s} "
          f"{u.get('in',0):13d} {u.get('cached',0):11d} {u.get('out',0):8d}")
t = d.get("totals") or {}
print()
print(f"合计: {len(d.get('ips',{}))} 个 IP, {t.get('requests',0)} 条请求, "
      f"输入 {t.get('in',0)} (缓存 {t.get('cached',0)}), 输出 {t.get('out',0)}, "
      f"reasoning {t.get('reasoning',0)}")
print(f"预算参考: 单 IP {budget} 条（中位烧穿点在 40 条，32 留 20% 提前量）")
PY
