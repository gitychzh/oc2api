# 可观测性：事件、账本与口径

> 目的：能回答"这个出口为什么在 14:32 被降权、前后是什么状态、哪个出口在失败"，
> 同时**绝不记录**消息内容、prompt、tools、`Authorization` 或任何 key。
>
> 现状：本仓库的观测是**进程内**的（内存环形缓冲 + stdout JSON 日志），默认不写
> 磁盘事件文件。需要长期留存的部署可以把 stdout 收走，或开启可选的保留日志
> （`logging.file`，见 §7）与 per-IP 账本（§3.5）。

## 1. 三层观测

| 层 | 位置 | 回答什么 |
|---|---|---|
| **结构化日志** | stdout JSON | 单次事件的全貌：谁、何时、为什么 |
| **尝试记录** | `internal/telemetry` 内存环 | 一次客户端请求试过的每个出口、状态、耗时 |
| **聚合指标** | `internal/telemetry/metrics.go` | 请求量、Token、成功率、延迟分布 |

WebUI 的"诊断"页读的是后两层，"日志"面板读的是第一层的环形缓冲
（`logging.ring_size`，默认 2000 行）。

## 2. 结构化日志约定

每行一个 JSON，`slog` 输出。统一字段：

| 字段 | 含义 |
|---|---|
| `time` | RFC3339 |
| `level` | `DEBUG` / `INFO` / `WARN` / `ERROR` |
| `component` | `gateway` / `upstream` / `proxy` / `stream` / `policy` / `rotation` / `admin` |
| `event` | 稳定的机器可读事件名（见下表） |
| `request_id` | 串联一次客户端请求的所有尝试 |
| `msg` | 人读的一句话 |

**红线**：不含 `messages`、`content`、`prompt`、tools schema、`Authorization`、
API key、完整请求体。`SecretRedactor` 会对日志做最后一道脱敏。

### 2.1 事件名注册表

新增事件必须加进这张表，否则排障时没人知道该 grep 什么。

#### 请求与路由

| `event` | level | 含义 |
|---|---|---|
| `request_canceled` | DEBUG | 客户端在拿到响应前断开（不是上游故障） |
| `deterministic_rejection` | WARN | 上游判定请求本身无效，不再换出口重试 |
| `prompt_gate_refused` | INFO | **本地**字符门拒绝，未联系上游（耗时 < 10ms 可判别） |
| `stream_failed` | WARN | 下游流以错误结束 |
| `stream_collapse_failed` | WARN | 强制流式后合并回单文档失败 |
| `response_conversion_failed` | WARN | 跨协议响应转换失败 |
| `fallback_tier_skipped` | DEBUG | 回退 tier 的 wire 格式与请求不兼容，跳过 |

#### 上游尝试

| `event` | level | 含义 |
|---|---|---|
| `anonymous_attempt_succeeded` | DEBUG | 匿名出口成功 |
| `anonymous_attempt_transport_failed` | DEBUG | 匿名出口传输失败（会被降权） |
| `anonymous_attempt_response_failed` | DEBUG | 匿名出口返回错误状态（换下一个出口/上游） |
| `upstream_error_body` | INFO | 400 类错误体前 240 字符（已脱敏），用于看清这一类错误 |
| `reasoning_reference_retry` | INFO | 引用了上游已不认识的 reasoning item，剥掉后重放一次 |
| `reasoning_reference_retry_failed` | WARN | 上述重放也失败，返回原始错误 |

#### 出口与代理（两档判决）

| `event` | level | 含义 |
|---|---|---|
| `free_tier_ip_blocked` | WARN | 免费层判定出口 IP 滥用 → **cordon**，带 `block_for` |
| `anonymous_breaker_open` | WARN | 匿名车道熔断（连续失败，或全部出口被封锁） |
| `proxy_unavailable` | WARN | 代理不可达 → 键被迁走，带 `zen_keys_moved` / `go_keys_moved` |
| `proxy_restored` | INFO | 代理恢复 → 键迁回、匿名冷却清零 |
| `exit_rotation_started` | INFO | 开始换 IP，带 `exit`、`trigger`、`ip_from` |
| `exit_rotation_succeeded` | INFO | IP 已变，带 `ip_from` / `ip_to` / `elapsed_s` |
| `exit_rotation_budget` | INFO | 该出口当日调用数预算被跨过（`requests` / `budget`；`tokens_estimated` 仅供参考，不计量） |
| `exit_rotation_recycled` | WARN | 换到的新地址**今天已经烧过**（账本调用数已达预算）—— **这是失败**，出口保持封锁 |
| `exit_rotation_burst` | WARN | 两个出口在 10 秒内都硬 429 = 共享池阵发，**不**换 IP（`docs/PROTOCOL_FACTS.md` §8.3） |
| `exit_rotation_burst_cancelled` | WARN | 已开始换 IP，等待窗口内发现同伴也硬 429，放弃重启 |
| `exit_rotation_quota` | WARN | 硬 429 触发换 IP，带 `reason`，以及撞墙瞬间该 IP 的 `tokens_used` / `requests`（限额实测数据） |
| `exit_rotation_unchanged` | WARN | 重启后 IP 没变 —— **这是失败**，出口保持封锁 |
| `exit_rotation_failed` | WARN | agent 明确拒绝 |
| `exit_rotation_timeout` | WARN | 超时未恢复 |

> **降权（demote）当前不打日志**：它每个请求都可能发生，打日志会淹没有用信息。
> 它的可观测性来自尝试记录里的 `proxy` 字段与 `status`/`error`：同一出口连续
> 出现传输失败或 5xx，就是它正在被降权。

#### 配置与模型

| `event` | level | 含义 |
|---|---|---|
| `runtime_initialization_failed` | ERROR | 启动期构建 runtime 失败 |
| `shutdown_failed` | ERROR | 优雅关闭超时 |
| `server_started` / `server_failed` | INFO / ERROR | 监听器状态 |
| `model_catalog_refreshed` | INFO | 目录刷新（`/api/logs` 可查） |

## 3. 逐请求账本

### 3.1 为什么需要

只有决策事件回答不了"每个出口今天服务了多少请求、成功率多少、P95 多少"。
要求是**每出口 + 当时的状态**的逐请求统计，覆盖全部失败形态。

### 3.2 埋点位置

选出口发生在 `internal/gateway/pool.go`（`anonymousCursor.Next()` 返回节点），
请求收尾在 `upstream.go` 的尝试循环。所以埋点必须在**尝试的生命周期**里完成，
而不是在某个边缘 LB 上。

现状：`internal/telemetry/metrics.go` 的 `UpstreamRequest` / `UpstreamAttempt`
两条环形缓冲已覆盖这一点：

- `UpstreamRequest`：一次客户端请求一行（模型、tier、结局、Token、出口）。
- `UpstreamAttempt`：一次上游尝试一行（出口、状态、耗时、Key、匿名标记）。

保留窗口：最近 1 小时最多 10,000 请求 / 20,000 尝试；接口各返回最多 500 条。

请求级 `outcome` 由 `requestOutcome` 按状态码推出 `success` / `client_error` /
`server_error` / `not_routed`（从未到达上游）/ `unknown`；handler 显式设置时覆盖为
`client_canceled` / `stream_error`。

### 3.3 尝试记录字段（推荐 schema）

```json
{
  "time": "2026-11-26T08:42:15.832Z",
  "request_id": "req_7f43a7e2b3a4",
  "model": "big-pickle",
  "tier": "zen",
  "attempt": 2,
  "key_id": "anonymous",
  "channel": "anonymous",
  "anonymous": true,
  "proxy_node": "http://1.2.3.4:8443",
  "status": 429,
  "duration_ms": 842,
  "success": false,
  "outcome": "retryable_failure"
}
```

| 字段 | 说明 |
|---|---|
| `request_id` | 串联同一次客户端请求的多腿 |
| `proxy_node` | **必须**：选中出口（URL 已脱敏，凭据不出现）；无出口时为 `unavailable` |
| `status` | 无 HTTP 响应（超时/网络）时为 0 |
| `duration_ms` | 单次尝试耗时 |
| `success` | 是否 2xx |
| `outcome` | `success` / `retryable_failure` / `transport_error` / `rejected` |

**协议不在尝试记录里**：它在 `RequestMeta.Protocol`（请求级），因为同一请求的
回退 tier 可能换协议，而尝试记录只回答"这一腿打到了哪个出口、结果如何"。
传输错误的细分（`classifyAttemptError`）只写进请求日志的 `legs` 摘要
（形如 `anon:timeout:30001ms@http://…`），不单独建字段。

> 红线同上：不含消息内容、prompt、tools schema、凭据。

### 3.4 失败分类

`outcome` 只有四档（`internal/gateway/upstream.go` 的 `recordUpstreamAttempt`）：

| 场景 | `outcome` | `status` |
|---|---|---|
| 2xx | `success` | 200–299 |
| 有 HTTP 响应但非 2xx，且非"不可重试" | `retryable_failure` | 4xx / 5xx |
| 无 HTTP 响应（超时、连接失败、TLS EOF） | `transport_error` | 0 |
| 有 HTTP 响应但属不可重试的客户端错误 | `rejected` | 4xx |

**归因时不要只看 status**：429 有四个互斥成因（见 `PROTOCOL_FACTS.md` §1）。
账本只能告诉你"这个出口这一刻 429"，判断是不是真配额必须配合同窗对照。

### 3.5 per-IP 账本（`egress_ip` → 请求数 / token / 分模型）

免费层限额按**出口 IP** 计量，一个 IP 的日限额被所有免费模型共享。回答"这个 IP
今天烧了多少、烧在哪个模型上"不能靠事后从 `legs` 里反推——容器一重启，轮转边界
和当日账单一起消失。所以有一条常驻账本：

- `request_routed` 日志行新增 `egress_exit` / `egress_ip`：由**真正答复用**
  那一条腿在成功时盖章（`observeAnonymousResult` → `noteEgressAttribution`），
  失败的 walk 两字段为空。按 `egress_ip` 聚合即得单 IP 账单，无需解析 `legs`。
- `GET /healthz` 新增 `ip_ledger[]`：每个存活 IP 一行（`exit`、`first_seen`、
  `last_seen`、`requests`、`in`/`out`/`cached`/`reasoning`、分模型同款拆分）。
- 持久化：`<config>.ip-ledger.json`（与 egress-rotation.json 同目录），每 60s
  flush、关服时补写、启动时恢复；`last_seen` 超过 `logging.retain_hours`
  （默认 48h）的行被剪除。**只存计数器**，无 session、无内容、无凭据。
- 匿名车流的 token 是估算口径（上游流式不报 usage，见 §4.1）；账本照实记，
  不做真假混淆。

**局限**：这条账本在 UTC 日翻页时**清零**（见 `internal/gateway/ledger.go` 的
`Record`），它回答的是"今天这个 IP 烧了多少"，不是历史。要跨日留存，见 §3.6。

### 3.6 每日固化账本（`tools/oc2api-ip-ledger`）

§3.5 的进程内账本只保留当前 UTC 日，而保留日志本身只有
`logging.retain_hours`（默认 48h）。也就是说，一个 IP 前天的消耗在两天后**两边
都没有了**。要回答"这个 IP 从部署以来一共吃了多少"，必须把每个 UTC 日固化成
一条独立记录：

```
/opt/oc2api/data/ledger/2026-12-01.json
```

- **窗口**：`gateway-YYYY-MM-DD.log` 这个日文件本身就是 UTC 日，UTC 日界在
  Asia/Shanghai 正好是 **08:00**。所以一条 `day=D` 的记录就是你要的
  "D 日 08:00 → D+1 日 07:59"。
- **时钟**：`oc2api-ip-ledger.timer` 每天 **00:07 UTC**（= 08:07 CST）跑一次，
  此时 `D` 的日文件刚封口；另有每 10 分钟一次对当天文件的补算，让账本实时可看。
  定时器**必须**写 ` UTC` 后缀——`OnCalendar` 默认按本地时区解释，本机
  `Asia/Shanghai` 下会把 `00:07` 算成 16:07 UTC。
- **口径**（与 §3.5 一致）：`requests` 只计 `status=200` 且带 `egress_ip` 的
  `request_routed`；`in` 是提示总输入（含缓存读写，= `prompt_tokens`），
  `cached` 是其中的缓存读部分，`out` 含 `reasoning`。日志**没有** cache-write
  字段，账本也不编一个。
- **无归属流量**：直连腿 `@***` 赢下的成功请求没有 `egress_ip`，单列在
  `unattributed` 里。它确实烧了某个出口的额度，但网关不知道是哪个，不摊派。
- **为什么按调用数看**：免费层额度按**调用条数**计，实测中位约 40 条烧穿；
  同一批 IP 的 token 总量相差 20 倍以上（见 `docs/PROTOCOL_FACTS.md` §8.1.1）。
  所以 `requests` 才是额度判据，token 列只作参考。

查看：

```bash
/opt/oc2api/tools/oc2api-ip-ledger/ledger_report.sh              # 今天
/opt/oc2api/tools/oc2api-ip-ledger/ledger_report.sh 2026-12-01   # 指定 UTC 日
/opt/oc2api/tools/oc2api-ip-ledger/ledger_report.sh --all        # 每日一行
```

账本是**只读**这些日志行的纯计算，不连接网关、不需要密钥，写出的 JSON 里
同样没有消息内容、session 或任何凭据。

## 4. 聚合指标口径

### 4.1 Token 计数

- 只统计**上游报告值**，不估算缺失用量。
- 流式请求的上游不报 usage 时，网关补的估算帧标记 `estimated: true`。
  遥测里它与真实账单是**不同口径**，聚合时不得混算。
- Playground 的用量单独归类，不混进生产流量。

### 4.2 请求结果与尝试指标是不同口径

- **请求结果**：客户端最终拿到什么（成功/失败/取消）。
- **尝试指标**：每个出口每次尝试的结果，含最终没被选中的。

一个请求可能产生 5 次尝试记录但只有 1 条请求记录。看成功率时先确认自己在看哪个。

### 4.3 健康检查

`GET /healthz` 不发上游请求、无需 Key：

- 目录未就绪/为空、WARP 不可用、必要代理全部不健康 → **503**
- 可用但过期 → **200** + `status: "degraded"`（过期阈值 = 2 倍刷新间隔，最低 60s）

**就绪不保证 Key 有效、额度充足或推理成功。** 公开响应只含计数与状态，
不含凭据或代理地址。

配了 `egress_agents` 时响应多一个 `rotation` 数组：每个出口的当日调用数用量
（`requests` / `request_budget`，以及仅供参考的 `tokens_used` / `token_budget`）、
是否已触发、是否正在换 IP、上次结果与 IP。它是排"这个出口今天为什么不动了"的
第一手数据。同响应还有 `ip_ledger[]`（见 §3.5）：按 IP 的请求/token 账单，
含分模型拆分，48h 滚动。

## 5. 排障时的查询路径

| 问题 | 看哪里 |
|---|---|
| 客户端 401 | `server_keys`、启用状态、请求头 |
| 启动报缺凭证 | 配置上游 Key / 已有 OAuth / 显式 `anonymous: true` |
| 无模型 / health 503 | 目录状态、原生协议支持、凭证配置、资源可用性 |
| HTTP 200 但生成失败 | SSE 错误事件、请求结果、`x-request-id` 对应的日志 |
| 429 | **按六道门顺序排**（`PROTOCOL_FACTS.md` §1），别直接怀疑配额 |
| 出口一直 429 但没换 IP | 看 `rotation[]`：`triggered=true` 且 `rotations` 不涨 = 换 IP 失败；`last_result` 说原因 |
| 换 IP 后还是 429 | `exit_rotation_unchanged` = ISP 发了同一个地址；`exit_rotation_recycled` = 发来的是今天已经烧过的地址；`exit_rotation_burst*` = 撞的是共享池阵发，换 IP 治不好 |
| 本地 400 vs 上游 400 | 耗时（ms vs 秒）+ 是否有 `prompt_gate_refused` |
| 修改无效 | 保存/重载实际配置；监听变化需重启 |
| 重启后用量清零 | 计数器仅在内存；持久化的是 rotation 与 ip_ledger 两个账本文件（默认开） |
| 这个 IP 烧了多少 | `/healthz` → `ip_ledger[]`；或按保留日志的 `egress_ip` 聚合（§7） |
| 每个 IP 的限额实测 | `exit_rotation_quota` 行的 `requests` = 撞墙瞬间该出口当日的调用数（`tokens_used` 是网关估算，与额度无关） |

## 6. 明确不做

- **默认不写磁盘事件文件**：保持单进程无状态依赖。需要长期留存就收集 stdout，
  或显式配置 `logging.file` 开启保留日志（§7）——那是同一份 JSON 流的拷贝，
  不是第二种格式。
- **不做逐请求持久化账本**：持久化的只有 rotation 计数器与 per-IP 聚合账本
  （§3.5），且只含计数与路由元数据，绝不含消息内容、session 或凭据。
- **不在日志里打请求体**（除 `dump_request_bodies` + `debug` 双开，且截断脱敏）。
- **不根据估算 Token 判配额**：估算与账单是两个口径。

## 7. 保留日志（opt-in，`logging.file`）

容器 stdout 的 json-file 驱动按**大小**轮转（20m × 3），不留驻历史也留不住小流量
的长历史。`logging.file` 把同一份 JSON 流再写进按 UTC 天切分的文件，并按**年龄**
删除：

- `logging.file`：基路径，如 `/data/logs/gateway.log`；实际写入
  `<dir>/<name>-YYYY-MM-DD.<ext>`。留空 = 不启用（默认）。
- `logging.retain_hours`：保留小时数，0 = 48h。过期文件每天文件名里的日期判定，
  边界语义：48h 窗口下昨天的文件在、前天的走。
- 每 5 分钟检查一次翻天与删除；启动即写、关服即关。打不开目录只退化为
  stdout（不影响启动）。
- 代价：每条日志多一次 write；实测体量见部署记录（ECS：重载日 ≈ 6MB/天，
  48h ≈ 12MB，磁盘占用可忽略）。

聚合口径：直接读 `/healthz` 的 `ip_ledger[]`（已含分模型拆分），或按保留日志行
的 `egress_ip` 字段聚合——两条路同源，都不需要重新解析 `legs`。
