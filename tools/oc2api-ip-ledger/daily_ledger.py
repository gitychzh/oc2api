#!/usr/bin/env python3
"""oc2api 每出口 IP 的日额度账本采集器。

背景：开源免费层按「出口 IP / UTC 日」计量成功调用，额度在 UTC 0 点重置。
UTC 日边界正好落在 CST（Asia/Shanghai）08:00，也就是 gateway-YYYY-MM-DD.log
这个文件的自然分界——一个日文件 = 你要的「当天 08:00 到次日 07:59」。

为什么必须每天跑而不是事后翻日志：internal/telemetry/logfile.go 的
RetainedLog 只保留 retain_hours（部署值 48h）的日文件，两天前的账本会被
prune 删掉。所以这里按 UTC 日把每个 IP 的计数固化成一条独立记录，长期保留。

口径（与 internal/gateway/ledger.go 的 ipLedger 一致）：
  requests  成功（status=200）且归属到该出口 IP 的路由请求条数
  in        提示总输入 token，含缓存读与缓存写（= OpenAI prompt_tokens）
  cached    其中来自缓存读的部分（日志只记缓存读，不记缓存写）
  out       输出 token，reasoning_tokens 含在其中
  reasoning 其中 reasoning 的部分

不记录消息内容、prompt、tools、Authorization 或任何 key —— 只读
request_routed 事件里的路由与计数非敏感字段。

用法：
  daily_ledger.py --log-dir /data/logs --out /data/ledger
  每天 UTC 00:07 由 systemd timer 触发，可重复执行（幂等）。
"""

import argparse
import glob
import json
import os
import re
import sys
import tempfile
from datetime import datetime, timezone

LEDGER_VERSION = 1

# 日文件名里的日期就是该文件的 UTC 日，也是日志写入器切文件的口径。
DAY_FILE_RE = re.compile(r"gateway-(\d{4}-\d{2}-\d{2})\.log$")


def parse_time(value):
    """解析日志里的 RFC3339 时间，失败返回 None。"""
    try:
        ts = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except (TypeError, ValueError):
        return None
    if ts.tzinfo is None:
        ts = ts.replace(tzinfo=timezone.utc)
    return ts


def load_day(path):
    """把一个日文件聚合成 {(exit, ip): counters}。

    只统计 status=200 且带 egress_ip 的 request_routed 事件。没有 egress_ip
    的成功请求（直连腿 `@***` 赢下的）单列在 unattributed 里：它确实消耗了
    上游额度，但网关不知道出口是哪一条，不能凭空摊给某个 IP。
    """
    by_ip = {}
    unattr = {"requests": 0, "in": 0, "out": 0, "cached": 0, "reasoning": 0}
    seen = 0
    with open(path, "r", encoding="utf-8", errors="replace") as fh:
        for line in fh:
            # 廉价预筛：绝大多数行不是我们要的事件。
            if '"request_routed"' not in line:
                continue
            try:
                rec = json.loads(line)
            except ValueError:
                continue
            if rec.get("event") != "request_routed" or rec.get("status") != 200:
                continue
            seen += 1
            counters = {
                "requests": 1,
                "in": int(rec.get("in") or 0),
                "out": int(rec.get("out") or 0),
                "cached": int(rec.get("cached") or 0),
                "reasoning": int(rec.get("reasoning_tokens") or 0),
            }
            ip = rec.get("egress_ip") or ""
            if not ip:
                for k, v in counters.items():
                    unattr[k] += v
                continue
            key = (rec.get("egress_exit") or "", ip)
            acc = by_ip.get(key)
            if acc is None:
                acc = {"requests": 0, "in": 0, "out": 0, "cached": 0,
                       "reasoning": 0, "models": {}}
                by_ip[key] = acc
            for k in ("requests", "in", "out", "cached", "reasoning"):
                acc[k] += counters[k]
            model = rec.get("model") or ""
            if model:
                m = acc["models"].setdefault(model, {"requests": 0, "in": 0, "out": 0, "cached": 0})
                m["requests"] += 1
                m["in"] += counters["in"]
                m["out"] += counters["out"]
                m["cached"] += counters["cached"]
    return by_ip, unattr, seen


def build_day(day, path):
    """把一个日文件构建成账本记录。"""
    by_ip, unattr, seen = load_day(path)
    ips = {}
    for (exit_name, ip), acc in by_ip.items():
        models = acc.pop("models")
        rec = {"exit": exit_name, "ip": ip}
        rec.update(acc)
        rec["models"] = models
        ips[ip] = rec

    totals = {"requests": 0, "in": 0, "out": 0, "cached": 0, "reasoning": 0}
    for rec in ips.values():
        for k in totals:
            totals[k] += rec.get(k, 0)
    for k in totals:
        totals[k] += unattr[k]

    return {
        "version": LEDGER_VERSION,
        "day": day,
        # UTC 日边界在 CST 是 08:00，这就是你要的窗口；写出来省得每次换算。
        "window_cst": f"{day} 08:00 → 次日 07:59 (Asia/Shanghai)",
        "generated_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        "source": os.path.basename(path),
        "successful_requests": seen,
        "ips": ips,
        "unattributed": unattr,
        "totals": totals,
    }


def write_atomic(path, payload):
    """先写临时文件再 rename，避免定时任务被杀时留下半截 JSON。"""
    os.makedirs(os.path.dirname(path), exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path), prefix=".tmp-", suffix=".json")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(payload, fh, ensure_ascii=False, indent=1, sort_keys=True)
            fh.write("\n")
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def main():
    ap = argparse.ArgumentParser(description="按出口 IP 固化 oc2api 的每日额度账本")
    ap.add_argument("--log-dir", default=os.environ.get("OC2API_LOG_DIR", "/data/logs"),
                    help="包含 gateway-YYYY-MM-DD.log 的目录")
    ap.add_argument("--out", default=os.environ.get("OC2API_LEDGER_DIR", "/data/ledger"),
                    help="账本 JSON 的输出目录")
    ap.add_argument("--days", default="",
                    help="只处理这些 UTC 日，逗号分隔；缺省处理日志目录里全部日文件")
    ap.add_argument("--force", action="store_true",
                    help="目标文件已存在也重写；缺省跳过（历史日不会变，省 IO）")
    ap.add_argument("--quiet", action="store_true")
    args = ap.parse_args()

    wanted = {d.strip() for d in args.days.split(",") if d.strip()}
    found = {}
    for path in glob.glob(os.path.join(args.log_dir, "gateway-*.log")):
        m = DAY_FILE_RE.search(path)
        if not m:
            continue
        day = m.group(1)
        if wanted and day not in wanted:
            continue
        found[day] = path

    if not found:
        print(f"no matching log files in {args.log_dir}"
              + (f" for days {sorted(wanted)}" if wanted else ""), file=sys.stderr)
        return 1

    written = skipped = 0
    for day in sorted(found):
        out_path = os.path.join(args.out, f"{day}.json")
        if os.path.exists(out_path) and not args.force:
            # 昨天的日文件已经封口，重算不会变；但当天文件还在增长，必须重算。
            if day < datetime.now(timezone.utc).strftime("%Y-%m-%d"):
                skipped += 1
                continue
        payload = build_day(day, found[day])
        write_atomic(out_path, payload)
        written += 1
        if not args.quiet:
            t = payload["totals"]
            print(f"{day}  ips={len(payload['ips']):2d}  req={t['requests']:4d}  "
                  f"in={t['in']:9d}  cached={t['cached']:9d}  out={t['out']:7d}  "
                  f"unattr_req={payload['unattributed']['requests']}")

    if not args.quiet:
        print(f"written={written} unchanged={skipped} out={args.out}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
