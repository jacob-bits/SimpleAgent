# Phase 2 设计：持久化与恢复

> 状态：已实施（第 0–5 步全部落地，实现口径见 §15）· 日期：2026-12-04
> 上游：[overview.md](overview.md) §7 Phase 2、§5 数据模型；[readiness.md](readiness.md)
> 相关：[phase1.md](phase1.md)（单实例服务）、[stack.md](stack.md)（选型与版本）、[dependency_policy.md](../dependency_policy.md)

## 0. 决策摘要

| 决策 | 结论 |
|---|---|
| 存储 | Postgres 单库；`internal/store` 接口 + memory / postgres 两个实现 |
| 配置 | YAML 文件 + viper `v1.21.0`（[ADR-0007](../adr/0007-config-yaml-viper.md)）；默认值 < 文件 < 显式 flag，不绑定 env、不热加载 |
| 队列 | `FOR UPDATE SKIP LOCKED` 抢任务，不引 Redis；事件与状态同事务 |
| 驱动 | `github.com/jackc/pgx/v5 v5.13.0`（MIT，`go 1.25`，兼容 1.26 下限） |
| 迁移 | 自写约 80 行：`//go:embed` + `schema_migrations` + advisory lock；不引 goose / golang-migrate |
| 指标 | Prometheus SDK `v1.25.0`（stack §1 决策 2），`/metrics` 与主 mux 同端口 |
| 幂等 | `Idempotency-Key` 头 + 唯一约束；同 hash 返回原 run，不同 hash 返回 422 |
| 账本 | 本阶段只做**结算**（每个终态 run 一行，按 usage 记账）；预扣、工具计费与配额留到 Phase 3 |
| 恢复 | `worker_id` + `heartbeat_at` + reaper：超时未心跳的 `running` 标为 `interrupted` |
| 保留期 | `retention.days`（默认 30）；过期清事件与正文，账本与 run 头保留 |
| OIDC | 不在本阶段（stack 决策 5 顺延到 Phase 3） |
| 多副本 | 不承诺；schema 与 claim 机制天然支持，部署仍单实例 |

## 1. 范围

**做**：

- 配置栈迁移：JSON → YAML + viper（§13 第 0 步）；
- `internal/store`：接口、memory 实现、postgres 实现；
- schema 与迁移、`/readyz` 探活 DB、`STORE_UNAVAILABLE`；
- DB 队列 + 租约 + 心跳 + reaper、`interrupted` 终态；
- 事件持久化与回放（`Last-Event-ID` 从库里续）；
- 幂等键、结算账本、保留期清理；
- `/metrics` 与 [phase1.md](phase1.md) §8 的 9 项指标。

**不做**：多副本调度、OIDC、审批流、Executor / 沙箱、MCP、上下文压缩、token 级流式；`messages` / `sessions` / `approvals` / `audit_log` 四张表留到 Phase 3。

## 2. 包结构

~~~text
internal/store/          接口
internal/store/storetest/ 契约测试（各实现共用）
internal/store/memory/   进程内实现（测试与 dev-local）
internal/store/postgres/ pgx 实现、SQL、迁移嵌入
migrations/              0001_init.sql 起
~~~

依赖方向：`api → runmgr → store → postgres`；`store` 不依赖 `agent`（事件用 `store.Event` 的扁平结构，`agent.Event` 的 `error` 字段落库前会变成字符串）。

## 3. 依赖

本阶段新增两个模块：**pgx**（Postgres 驱动，第 2 步已落地）与 **Prometheus SDK**（`/metrics`，第 4 步）。**viper** 在第 0 步的配置栈迁移里已引入，理由与边界见 [ADR-0007](../adr/0007-config-yaml-viper.md)。

版本只写 [stack.md](stack.md) §10；登记状态、依赖树与许可证在 [dependency_policy.md](../dependency_policy.md) §4。这里只记取舍理由。

viper 的维护状态不满足依赖政策 §2「近 12 个月有发布或提交」：最近发布 2025-09、最近提交 2025-10。按该条目的例外条款登记——配置层功能稳定、上游仍在处理 issue。这是本阶段**唯一**带例外的依赖，复评触发点是出现安全问题。

不引入的候选：

- **lib/pq**：零依赖，但没有连接池、没有 `LISTEN/NOTIFY`、没有 batch，维护节奏慢于 pgx。否决。
- **goose / golang-migrate**：只要 `embed` + 版本表 + advisory lock，约 80 行；引入它们会带来一条比迁移逻辑本身大得多的依赖树。否决。
- **testcontainers-go**：集成测试用 CI 的 Postgres service + `TEST_DATABASE_URL` 即可。否决。
- **只引 `gopkg.in/yaml.v3` 自写合并**：依赖最小，但合并与覆盖逻辑要自己写并测试；如果将来要砍掉 viper，这是首选回退。当前否决。
- **koanf**：模块化、依赖更小，但生态与示例少于 viper。当前否决。

`prometheus/client_golang` 是 stack §1 决策 2 已定的；代价是约 15 个模块。若将来回到零依赖，可换成手写 exposer（text/plain 0.0.4，约 150 行）——那是一次显式决策，不在本阶段做。

## 4. 数据模型

Schema 的正文是 [migrations/0001_init.sql](../../migrations/0001_init.sql)；`schema_migrations`、advisory lock 与迁移顺序由 [internal/store/postgres](../../internal/store/postgres/postgres.go) 维护。本节只写代码不会自己说明的部分。

规则：

- **事件表是账本，状态表是缓存**：每次状态迁移与事件追加在同一个事务里；
- `seq` 在事务内分配（`SELECT … FOR UPDATE` 锁住 run 行 + `coalesce(max(seq), 0) + 1`），`(run_id, seq)` 唯一约束兜底；
- `interrupted` 是**终态**（第 3 步加入）：进程崩溃由 reaper 写入，不会回到 `running`；
- 账本不设外键：保留期清理不删账本，计费行要活过 run 本身；
- 事件载荷与 principal scopes 用 `jsonb`；状态迁移未命中时区分「run 不存在」与「状态不对」。

## 5. Store 接口

接口正文是 [internal/store/store.go](../../internal/store/store.go)。当前（第 1–2 步）是 8 个方法：`CreateRun` / `GetRun` / `StartRun` / `FinishRun` / `AppendEvent` / `Events` / `Ping` / `Close`。

第 3–4 步会在同一接口上追加：`Claim`（`SKIP LOCKED` 抢占，落地后取代 `StartRun`）、`Heartbeat`、`Reap`、`Cancel`、`List`、`RecordUsage`、`Sweep`。加方法时同步本节与契约测试。

设计取向：**不暴露事务**。每个方法是一个完整意图，事务边界留在实现里；调用方写不出「半步提交」。memory 与 postgres 两个实现都必须通过 [internal/store/storetest](../../internal/store/storetest/storetest.go) 的同一套契约。

## 6. 编排改造

- **创建**：`Start` → `store.Create`（`queued`）→ `NOTIFY run_queued` 唤醒同进程 worker；claim 仍然读库，内存队列不再承担正确性。
- **抢占**：`UPDATE runs SET status='running', worker_id=$1, started_at=now() WHERE id = (SELECT id FROM runs WHERE status='queued' ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 1) RETURNING ...`。
- **心跳**：`heartbeat` 每 10 秒；reaper 每 10 秒把 `heartbeat_at < now() - stale_after` 的 `running` 标为 `interrupted`（写终态事件）。
- **订阅**：先挂 live 广播、再按 `seq > after` 回放，按 seq 去重后转发——避免「回放结束到 live 开始」之间的丢事件窗口。
- **关闭**：停止 claim → 等本地 run 到终态或超时 → 仍未完成的保持 `running`，交给下一次启动的 reaper（或优雅取消时直接写 `canceled`）。
- **GET / 列表**：直接读库；`runmgr` 不再持有全量历史。

## 7. 幂等与账本

- **幂等**：`INSERT ... ON CONFLICT (tenant_id, key) DO NOTHING RETURNING`。冲突时读原行：`request_hash` 相同 → 返回原 run（202，同一个 id）；不同 → `422 IDEMPOTENCY_CONFLICT`。并发重复提交由唯一约束裁决。
- **账本**：每个终态 run 结算一行 `kind=llm, unit=token, quantity=总 token`；`cost_fen` 由定价表换算（定价表属 Phase 3，本阶段固定 0）。`entry_type` 预留 `hold`，但只写 `settle`。工具调用计费（`kind=tool, unit=call`）随 `tool_invocations` 一起留到 Phase 3；粒度与理由见 §15.8。

## 8. 指标与 `/metrics`

[phase1.md](phase1.md) §8 的 9 项之外补两项：

| 指标 | 类型 | 埋点 |
|---|---|---|
| `simpleagent_store_errors_total{op}` | counter | store 实现返回错误时 |
| `simpleagent_queue_oldest_seconds` | gauge | claim 循环每轮 |

约束：标签只用**有界**值（`route` 用 chi 的 `RoutePattern`，不用原始路径；不放 `tenant` / `run_id`）。`/metrics` 不鉴权、与主 mux 同端口；绑定回环或内网由部署决定，README 写清。

## 9. 保留期与 PII

- 只记尺寸与摘要：`question` / `answer` 入库，但日志只记 `input_bytes` / `answer_bytes`；`tool_invocations` 只存 `input_digest`。
- `Sweep` 按 `retention.days` 处理：删 `run_events` 与 `tool_invocations`，清空 `runs.question` / `answer`，保留 run 头与账本。
- 被清理的 run 查详情返回 `410 RUN_EXPIRED`。

## 10. 配置

配置文件是 YAML，由 viper 读取（格式按扩展名识别；`.json` 仍能读，但不再出现在文档与示例里）。完整示例：

```yaml
llm:
  base_url: https://api.openai.com/v1
  api_key_env: OPENAI_API_KEY        # 只存变量名，明文永不进配置文件
  model: gpt-4o-mini
  temperature: 0
  max_tokens: 1024
  timeout_seconds: 60

agent:
  min_steps: 1
  max_steps: 8
  max_repeated_actions: 2
  no_progress_threshold: 0.95
  no_progress_min_chars: 80
  max_history_chars: 200000
  timeout_seconds: 120
  verbose: false

tools:
  allowed_root: .
  max_file_bytes: 65536

server:
  addr: 127.0.0.1:8080
  max_concurrent_runs: 4
  queue_size: 32
  run_timeout_seconds: 120
  shutdown_seconds: 15
  api_keys_env: SIMPLEAGENT_API_KEYS
  metrics_enabled: true
  tenants:
    acme:
      allowed_roots: ["/srv/acme/docs"]

store:
  driver: memory                     # memory | postgres
  postgres:
    dsn_env: SIMPLEAGENT_DATABASE_URL   # 与 host/database 二选一
    max_conns: 8
    min_conns: 0
    connect_timeout_seconds: 5
    # 不用 DSN 时的结构化写法；密码仍然只给变量名
    host: 127.0.0.1
    port: 5432
    database: simpleagent
    user: simpleagent
    sslmode: disable
    password_env: SIMPLEAGENT_DB_PASSWORD

worker:
  poll_interval_ms: 500
  heartbeat_seconds: 10
  stale_after_seconds: 30

retention:
  days: 30
  sweep_minutes: 60
```

> 当前接受 `llm` / `agent` / `tools` / `server` / `store` / `worker` / `retention` 七段。严格解码不变：这七段之外的字段仍按未知字段报错（退出码 2）。

优先级（不变）：内置默认值 < 配置文件 < 显式 flag。

规则：

- **严格解码**：`viper.UnmarshalExact` + `ErrorUnused`，未知字段报错并映射为 `ErrInvalidConfig`（退出码 2）；关闭 mapstructure 的弱类型输入，`"4"` 不会静默变 4。
- **结构体标签**：`mapstructure` 与 `json` 标签同名（viper 的键不区分大小写，我们的键全小写）。
- **密钥与 DSN**：`*_env` 只存变量名，使用点 `os.Getenv`；配置结构体与日志永不持有明文（ADR-0003）。不使用 viper 的 `AutomaticEnv` / `BindEnv`。
- **不热加载**：启动时读一次，不使用 `WatchConfig`。
- **校验**：`config.Validate()` 仍是唯一校验点——driver 枚举、`postgres` 时 `dsn_env` 与 `database` 恰好一个、`stale_after_seconds ≥ 3 × heartbeat_seconds`、`retention.days ≥ 1` 等。
- **配置文件位置**：`-config <path>` 显式指定，默认用内置默认值；不搜索 `/etc`、`$HOME` 或当前目录。

迁移：`config.example.json` → `config.example.yaml`；`-config` 语义不变；README、[docs/cli.md](../cli.md) 与示例配置在 §13 第 0 步一起改，避免文档与代码两套说法并存。

## 11. API 契约变化

| 变化 | 说明 |
|---|---|
| `Idempotency-Key` 请求头 | 可选；存在时按租户去重 |
| `status=interrupted` | 新增终态；客户端按失败处理但可区分 |
| `422 IDEMPOTENCY_CONFLICT` | 同一个 key 配不同请求体 |
| `410 RUN_EXPIRED` | run 已过保留期 |
| `503 STORE_UNAVAILABLE` | DB 不可用；`/readyz` 同时转 503 |
| `GET /metrics` | 不鉴权，Prometheus 文本格式 |

## 12. 测试与验收

- **store 契约测试**：一套用例跑 memory 与 postgres 两个实现（同一断言，两个驱动）。
- **集成测试**：`//go:build integration` + `TEST_DATABASE_URL`；CI 起 `postgres:17-alpine` service，`make test-integration`。
- **kill -9 模拟**：插入 `running` 且 `heartbeat_at` 过期的 run → `Reap` → 状态 `interrupted` 且有一条终态事件。
- **幂等并发**：N 个 goroutine 用同一 key 提交 → 只产生 1 个 run。
- **回放**：从 seq 0 拉事件到终态，断言 seq 连续、终态与 runs 行一致。

验收（沿用 overview §7）：`kill -9` 后无脏状态；同一幂等键只产生一次费用；事件流可完整回放。

## 13. PR 拆分

0. **配置栈迁移**：YAML + viper——严格解码、`mapstructure` 标签、校验、`config.example.yaml`、CLI 与 server 接线、README 与 [docs/cli.md](../cli.md) 同步。先做，因为它决定后面所有配置段长什么样。
1. `store` 接口 + memory 实现 + `runmgr` 写入改造（行为不变，默认 memory，带 store 契约测试）。
2. postgres 实现 + schema + 迁移 + CI 集成测试。
3. 队列租约 / 心跳 / reaper / `interrupted` + 幂等键。
4. 结算账本 + `/metrics` + 保留期 sweeper + `/readyz` 探活。
5. 文档收口：stack / readiness 更新、phase2 从设计稿转已实施。

第 0–5 步全部落地：第 3 步拆成三个 PR（见 §15.5），第 4 步的落地口径见 §15.8，第 5 步即本节与各文档的状态更新。

## 14. 已决事项（2026-12-04）

| # | 决策 | 结论 |
|---|---|---|
| 1 | 账本 | 仅结算；`hold` 与配额留到 Phase 3 |
| 2 | OIDC | Phase 3；Phase 2 保持静态 Key 与 dev-local |
| 3 | 默认 store | `memory` + 启动 warning；`postgres` 写进示例配置 |
| 4 | `/metrics` | 与主 mux 同端口、不鉴权；README 写清绑定要求 |
| 5 | 表范围 | 本阶段 5 张表；`messages` / `sessions` / `approvals` / `audit_log` 留到 Phase 3 |
| 6 | 指标实现 | Prometheus SDK（stack 决策 2） |
| 7 | 配置栈 | YAML + viper `v1.21.0`，见 [ADR-0007](../adr/0007-config-yaml-viper.md) |

未决项：无。

## 15. 第 3 步实现细节：租约、恢复与幂等

> 本节是第 3 步的落地口径，2026-12-04 评审后定稿。§4–§7 的目标态不变；两者冲突时以本节为准。

### 15.1 准入计数：进程内精确计数，不用 advisory lock

单实例是当前明确的范围（[stack.md](stack.md) §1 决策 4），DB 锁在这个前提下是纯开销，而且全局上限的锁会把所有租户的入队串起来。

- **启动对账**：`SELECT count(*) FROM runs WHERE status='queued'` 初始化计数器；进程崩溃后重启以库为准。
- **Start**：CAS `queued+1 ≤ queue_size` 通过才插库；插入失败回退计数。
- **Claim 成功**：计数 -1。
- **取消「queued 且未 claim」**：计数 -1。
- **崩溃**：不需要补偿，靠启动对账。

计数器放在 `runmgr` 的准入层；`store` 为此提供两个方法：`CountQueued` 与 `CancelQueued`（后者返回自己是否真的关掉了一行 queued，计数才准确）。

多副本（未来）再换成计数行 `UPDATE … WHERE n < limit`；advisory lock 是最后手段。

### 15.2 幂等

同一个 `Idempotency-Key` + 同样请求体 → 同一个 run，**无论它处于什么状态**；不同请求体 → `422 IDEMPOTENCY_CONFLICT`。要重试就换一个新 key。

响应状态码按命中的 run 区分：

| 命中的 run 状态 | 响应 |
|---|---|
| `queued` / `running` | `202` + 当前对象（与首次创建一致） |
| 终态（succeeded / failed / canceled / interrupted） | `200` + 当前对象——已经结束的 run 再回 202 会让客户端误以为还在排队 |
| 请求体 hash 不同 | `422` `IDEMPOTENCY_CONFLICT` |

重放响应带 `Idempotent-Replayed: true` 头，客户端据此区分「刚创建」与「复用」。键按租户隔离。

### 15.3 `interrupted` 是独立的终态

它表示基础设施故障（进程崩溃、心跳过期），不是业务失败；客户端可以据此换新 key 自动重试，而 `failed` 混着 `LLM_ERROR` / `TIMEOUT` / `CONTEXT_BUDGET` / `INVALID_RESPONSE` 等不同原因。

要同步三处，缺一处监控就看不出崩溃率：

1. API 状态映射：`status=interrupted`（不归入 `failed`）；
2. 终态事件：`run.finished` 的 `stop_reason=interrupted`；
3. 指标：`simpleagent_runs_total{status="interrupted"}`（第 4 步落地）。

### 15.4 Cancel 的边界

本步**不加** `cancel_requested` 列：单实例下取消就是内存里的 `cancel()` 或对 queued 行的一次条件更新，没有「取消信号需要持久化」的场景；多副本时在实现里加列、worker 抢占后检查，调用方不用改。

但要把「queued 且尚未 claim」这条边写死，别留到加列时才发现状态机缺一条边：

- 条件更新 `WHERE status='queued'`：命中 → 终态 `canceled`、计数 -1、返回成功；
- 与 Claim 竞争时输的一方走 running 路径：本地有记录就 `cancel()`，没有就返回 `ErrNotCancelable`。

### 15.5 实现拆分（三个 PR）

原计划把第 3 步拆成「claim+心跳」与「reaper+幂等」两份。实现时发现 store 契约扩展与编排改造的评审面差别太大——一个没有调用方、行为不变，一个换掉运行时队列——合成一个 PR 反而难审。改成三份，每份都能独立合并、独立回滚：

| PR | 内容 | 独立可合并 |
|---|---|---|
| 3.1a | store 契约扩展：`Claim` / `Heartbeat` / `CountQueued` / `CancelQueued` / `ListRuns` + 契约测试（`StartRun` 暂时保留，3.1b 用 `Claim` 取代后再删） | 是。无调用方，行为不变 |
| 3.1b | runmgr：抢占循环、心跳、准入计数、移除内存队列、读路径切 store | 是。已知窗口：没有 reaper，崩溃留下的 `running` 行要等 3.2 |
| 3.2 | reaper + `interrupted`（§15.3 三处）+ 幂等键 | 是 |

3.1b 上线后尽快接 3.2；中间的 `running` 僵尸行是已知状态，文档写清。

### 15.6 测试补充

契约测试（memory 与 postgres 各跑一遍）新增：`CountQueued` 对账、`CancelQueued` 的竞争语义、`Claim` 顺序与 `SKIP LOCKED`、`Heartbeat` 只更新持有者、`Reap` 只动过期行并写终态事件、幂等的同 hash / 不同 hash / 并发同 key、队列满。

端到端：`kill -9` 后重启 → reaper 标 `interrupted`；同一 key 并发提交只产生一个 run；从 `Last-Event-ID` 续传能拿到断线期间的事件。

### 15.7 3.1b 落地细节：抢占、读路径与队列过期

> 2026-12-04 评审后补充。§15.5 的三行拆分不变，本节钉住 3.1b 的口径。

**Close 与「留库」**：`Close` 的顺序固定为 /readyz 先 503 → 停止 Claim → 等本地 `running` 至多 `shutdown_seconds` → 退出；`queued` 行留在表里，由下一次启动 Claim。这条语义只在持久化 store 上成立（memory 重启即丢），因此必须配下面两条，否则「留库」只是把问题推迟：

- **队列过期**：`runs` 增加 `deadline_at timestamptz`（迁移 `0002_run_deadline.sql`），`CreateRun` 写入 `created_at + worker.queue_ttl_seconds`（默认 600）。Claim 拿到行先比较：已过期就不执行，直接写终态失败 + 一条 stop 事件；未过期才执行。**执行预算仍是 `started_at + run_timeout`**，排队时间不吃执行预算。
- **Close 顺序**：不变量是「先停接入、再排空本地 running、最后退出」；「执行完队列里的活再退出」被否决——关闭时间会变成 N×run_timeout，且多副本下没有「谁有权 drain 共享队列」的答案。

**读路径**：`Manager.Get/List` 改为带 `ctx` 的签名，handler 传 `r.Context()`（已有 30s 请求超时）。**不用** `WithoutCancel`——它是给「必须活过请求」的写与审计用的，返回给客户端的读应随请求取消。

**SSE 回放**：3.1b 继续用进程内 ring（此时 store 还是 memory，记录本身就在内存，语义自洽）；**3.2 必须把 backlog 换成 `store.Events(afterSeq)`**，并保持顺序：先挂 live 订阅 → 按 `seq` 回放 → 按 `seq` 去重。否则 Postgres 下重启后 run 还在、事件还在，但 SSE 回放不出来——这是最难排查的「看起来正常」的 bug。**3.2 已按此落地**（#46）：`Subscribe` 先注册 live、再读 `store.Events(afterSeq)`、按 `seq` 去重，ring 已删除。

**StartRun 的删除条件**：只在引入 Claim 的同一 PR 里删（即 3.1b），并把契约测试从 `StartRun` 组替换为 claim 组：claim 成功迁移、重复 claim 不返回同一条、已 claim 的不可再 claim、claim 后 Finish 合法、claim 空队列返回 false。

### 15.8 第 4 步落地细节：结算、指标与保留期

> 2026-12-04 评审后补充。§7–§9 的目标态不变；两者冲突时以本节为准。

**结算粒度**：按终态 run 写一行（`kind=llm`、`entry_type=settle`、`unit=token`、`quantity=usage.Total`），不是每次 LLM 调用。编排层拿到的是 run 级汇总（`agent.Result.Usage` 本身由每次调用累加），按调用结算要改 `Completer` 回调链、新增逐次落库，而定价按 token 计价，run 级粒度已经够用。行的形状与写入条件只在 `store.Outcome.Settlement()` 里定义，memory 与 Postgres 都照它写，契约测试读回校验；`cost_fen` 固定 0，定价表属 Phase 3。

**工具调用的账本**：`kind=tool, unit=call` 本阶段不写。`tool_invocations` 直到 Phase 3 才有写入方，`Invoker` 也不回传每次调用的结算信息；现在写只会得到无法与工具调用对上的行。

**`interrupted` 的计量**：`runs_total{status="interrupted"}` 在 reaper 里按批累加，不走 `finish`——被 reaper 关闭的 run 在本进程没有执行者。迁移成功只会发生在一个副本上，所以不会重复计数。

**队列 gauge 的采样点**（偏离 §8 的「claim 循环每轮」）：`queue_depth` 与 `queue_oldest_seconds` 由独立 ticker 按 `worker.poll_interval_ms` 直接读 store 的 `CountQueued` / `OldestQueued`。claim 只在 worker 空闲时跑，而空闲意味着队列为空——按 claim 埋点会让这两个读数在最需要它们的时候（worker 全忙）停更。

**store 错误的埋点**：`store.Observe` 装饰器在 `runmgr.New` 里包一层，`op` 取方法名（`claim`、`finish_run`…），有界；同一份 store 契约在装饰器后面再跑一遍，证明它对调用方透明。

**保留期**：`Sweep(ctx, before)` 只处理 `finished_at < before` 的终态 run，每批 500 行、批内一个事务（`FOR UPDATE SKIP LOCKED`）：删 `run_events`、清 `question` / `answer`、写 `swept_at`（迁移 `0004_run_swept.sql`）。run 头与 `usage_ledger` 保留；`tool_invocations` 本阶段是空表，`Sweep` 不碰它（外键已是 `ON DELETE CASCADE`）。`retention.days` 必须 ≥ 1：0 会让清理在 run 结束的瞬间生效。被清理的 run：`GET /v1/runs/{id}` 返回 `410 RUN_EXPIRED`，列表仍返回 run 头（正文为空），SSE 回放为空流。

**测试**：store 契约（memory + Postgres 各跑一遍）覆盖结算行、被拒的第二次终态不重复记账、保留期清正文留账本；`internal/metrics` 断言 exposition 文本与标签；`/readyz` 在 store 故障时 503。
