# oc2api-ip-ledger — 每出口 IP 的日额度账本

免费层按「出口 IP / UTC 日」计量成功调用，额度在 UTC 0 点重置（= Asia/Shanghai
08:00）。这个子工具把每个 UTC 日的消耗**固化**成一条独立记录，长期保留——因为
`internal/telemetry/logfile.go` 的保留日志只留 48 小时，而进程内账本
（`internal/gateway/ledger.go`）在日翻页时清零，两边都回答不了历史。

口径与局限的完整说明见 [`docs/OBSERVABILITY.md`](../../docs/OBSERVABILITY.md) §3.6。

## 文件

| 文件 | 作用 |
|---|---|
| `daily_ledger.py` | 采集器：读 `gateway-YYYY-MM-DD.log`，聚合出 `ledger/YYYY-MM-DD.json`。幂等，可反复跑。 |
| `ledger_report.sh` | 只读查看器：打印某天每个出口 IP 的请求数 / token / 额度占用。 |
| `oc2api-ip-ledger.service` / `.timer` | systemd 单元：每天 00:07 UTC 固话前一日，每 10 分钟刷新当天。 |

## 安装（在网关宿主机上）

```bash
install -d /opt/oc2api/tools/oc2api-ip-ledger /opt/oc2api/data/ledger
cp daily_ledger.py ledger_report.sh /opt/oc2api/tools/oc2api-ip-ledger/
chmod +x /opt/oc2api/tools/oc2api-ip-ledger/*
cp oc2api-ip-ledger.service oc2api-ip-ledger.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now oc2api-ip-ledger.timer
```

`service` 假定日志在 `/opt/oc2api/data/logs`、账本写 `/opt/oc2api/data/ledger`。
路径不同就改 `ExecStart` 的两个参数。

## 首次回填

定时器只覆盖「现在还留在盘上」的日志。要立刻统计已有的全部历史：

```bash
/usr/bin/python3 /opt/oc2api/tools/oc2api-ip-ledger/daily_ledger.py \
    --log-dir /opt/oc2api/data/logs \
    --out /opt/oc2api/data/ledger
```

## 查看

```bash
ledger_report.sh              # 今天（UTC 日 = CST 08:00 起）
ledger_report.sh 2026-12-01   # 指定 UTC 日
ledger_report.sh --all        # 每个 UTC 日一行
```

`额度占用` 列按 `OC2API_REQUEST_BUDGET`（默认 32）算百分比。这个 32 是网关自己的
换 IP 预算，不是上游的真实额度——真实烧穿点中位约 40 条，所以看到 100% 不代表
已经撞墙，只代表网关下次会优先换走这个出口。

## 验证

```bash
# 定时器应显示「每天 08:07 CST + 每 10 分钟」
systemctl list-timers oc2api-ip-ledger.timer

# 手动触发一次
systemctl start oc2api-ip-ledger.service
journalctl -u oc2api-ip-ledger.service -n 20 --no-pager
```
