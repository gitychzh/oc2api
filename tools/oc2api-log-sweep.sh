#!/usr/bin/env bash
# oc2api 每 2 小时定时日志扫描与轻量自修任务。
#
# 聚焦：本项目 /home/cc9/ps/oc2api（opencode2api 网关）及其 hermes 运行日志，
# 不碰其他项目。远程 ECS 100.99.99.98 不可达时降级为本地分析，不中断。
#
# 每次运行做：
#   1. 扫描本地 ~/.hermes/oc2api/gateway.log 最近 2 小时的异常（4xx/5xx、429、499、
#      非成功 outcome、分钟级慢请求、ERROR/WARN 级别）。
#   2. 尽量拉取 100.99.99.98 上 ECS 侧的 hermes/oc2api 日志； ssh 不通则记录并降级。
#   3. 跑本项目的 gofmt/go vet/go build 门禁，发现可自动修复的格式问题就修。
#   4. 报告写入 ~/.hermes/cron/output/oc2api-sweep-<ts>.log 并刷新 latest 链接。
#   5. 本次若有代码修改，用 hermes send 发 "继续"，让 hermes 推进当前未完成任务。
set -u

PROJECT_ROOT="/home/cc9/ps/oc2api"
HERMES_DIR="/home/cc9/.hermes"
OC2API_LOG="$HERMES_DIR/oc2api/gateway.log"
OUT_DIR="$HERMES_DIR/cron/output"
LATEST="$OUT_DIR/oc2api-sweep-latest.log"
TS="$(date +%Y%m%d-%H%M%S)"
REPORT="$OUT_DIR/oc2api-sweep-$TS.log"
HERMES_BIN="$HOME/.local/bin/hermes"

mkdir -p "$OUT_DIR"

say() { printf '[%s] %s\n' "$(date '+%Y-%m-%dT%H:%M:%S%z')" "$*" | tee -a "$REPORT"; }

say "=== oc2api log sweep start (window: last 2 hours) ==="
say "project: $PROJECT_ROOT"

# ---------- 1. 本地 oc2api 网关日志异常扫描 ----------
if [[ -f "$OC2API_LOG" ]]; then
  LINES=$(wc -l < "$OC2API_LOG")
  say "local oc2api gateway log: $OC2API_LOG ($LINES lines)"
  python3 - "$OC2API_LOG" "$REPORT" <<'PY'
import json, sys, datetime
from pathlib import Path
log_path, report_path = sys.argv[1], sys.argv[2]
now = datetime.datetime.now(datetime.timezone.utc)
cutoff = now - datetime.timedelta(hours=2)
suspect = []
total = 0
with open(log_path, "r", encoding="utf-8", errors="replace") as fh:
    for line in fh:
        line = line.strip()
        if not line:
            continue
        total += 1
        try:
            rec = json.loads(line)
        except Exception:
            continue
        t = rec.get("time", "")
        try:
            ts = datetime.datetime.fromisoformat(t.replace("Z", "+00:00"))
        except Exception:
            continue
        if ts.tzinfo is None:
            ts = ts.replace(tzinfo=datetime.timezone.utc)
        if ts < cutoff:
            continue
        status = rec.get("status", 0)
        outcome = rec.get("outcome", "")
        level = rec.get("level", "")
        comp = rec.get("component", "")
        event = rec.get("event", "")
        rid = rec.get("request_id", "")
        model = rec.get("model", "")
        dur = rec.get("duration_ms", 0)
        flag = False
        reason = []
        if level in ("ERROR", "WARN", "PANIC", "FATAL"):
            flag = True; reason.append(f"level={level}")
        if status and status >= 400:
            flag = True; reason.append(f"status={status}")
        if outcome and outcome not in ("success", ""):
            flag = True; reason.append(f"outcome={outcome}")
        if str(status) == "429":
            flag = True; reason.append("rate-limited")
        if isinstance(dur, (int, float)) and dur > 60000:
            flag = True; reason.append(f"slow={dur}ms")
        if flag:
            suspect.append((ts.isoformat(), comp, event, status, outcome, model, dur, rid, "; ".join(reason)))
with open(report_path, "a", encoding="utf-8") as rp:
    rp.write(f"\n-- local oc2api anomalies (last 2h, {len(suspect)} of {total} lines) --\n")
    for row in suspect:
        rp.write(" | ".join(str(x) for x in row) + "\n")
    if not suspect:
        rp.write("none\n")
PY
else
  say "WARN: local oc2api gateway log not found: $OC2API_LOG"
fi

# ---------- 2. 尝试 ECS 100.99.99.98 的 hermes/oc2api 日志（不可达则降级） ----------
if ssh -p 222 -o BatchMode=yes -o ConnectTimeout=5 -o ConnectionAttempts=1 user@100.99.99.98 'true' 2>/dev/null; then
  say "INFO: 100.99.99.98:222 reachable — pulling ECS hermes logs"
  # 所有 glob 在远端展开，避免本地 shell 先展开导致路径不匹配。
  ssh -p 222 -o BatchMode=yes -o ConnectTimeout=5 user@100.99.99.98 \
    'for remote in /var/log/hermes/gateway.log /home/*/hermes/gateway.log /home/*/.hermes/oc2api/gateway.log /home/*/.hermes/logs/gateway.log /home/*/.hermes/logs/errors.log /var/log/oc2api/gateway.log; do
       test -f "$remote" || continue
       echo "=== ECS: $remote ==="
       tail -n 200 "$remote"
     done' >> "$REPORT" 2>&1 && say "pulled ECS logs" || say "WARN: ECS log pull returned non-zero"
else
  say "WARN: 100.99.99.98:222 unreachable — analyzing local logs only"
fi

# ---------- 3. 本项目门禁（go；gofmt 的自动修复即“优化”） ----------
export PATH="/home/cc9/.local/go/bin:$PATH"
if command -v go >/dev/null 2>&1; then
  say "INFO: go $(go version) — running project gates"
  UNFMT=$(cd "$PROJECT_ROOT" && gofmt -l ./cmd ./internal ./webui 2>&1 | tee -a "$REPORT")
  if [[ -z "$UNFMT" ]]; then
    say "gofmt: clean"
  else
    say "WARN: gofmt found unformatted files — auto-fixing (gofmt -w)"
    cd "$PROJECT_ROOT" && gofmt -w $UNFMT >> "$REPORT" 2>&1 && say "gofmt -w applied" || say "WARN: gofmt -w failed"
  fi
  (cd "$PROJECT_ROOT" && go vet ./... 2>&1) >> "$REPORT" 2>&1 && say "go vet: clean" || say "WARN: go vet reported issues (see report)"
  (cd "$PROJECT_ROOT" && go build -trimpath ./cmd/opencode2api 2>&1) >> "$REPORT" 2>&1 && say "go build: ok" || say "WARN: go build failed (see report)"
else
  say "WARN: go not on PATH — compile gates skipped"
fi

# ---------- 4. 报告沉底 ----------
cp "$REPORT" "$LATEST"
say "report: $REPORT"
say "=== sweep done ==="

# ---------- 5. 让 hermes 推进当前未完成任务（“继续”） ----------
if [[ -x "$HERMES_BIN" ]]; then
  "$HERMES_BIN" send -t home "继续" >> "$REPORT" 2>&1 && say "delivered '继续' to hermes" || \
    say "INFO: '继续' not delivered (no messaging platform configured — expected until gateway setup)"
else
  say "INFO: hermes bin not found — skipping '继续' delivery"
fi
