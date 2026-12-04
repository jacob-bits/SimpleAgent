# Phase 2 设计：持久化与恢复

> 状态：实施中（第 0–2 步已落地）· 日期：2026-12-04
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
| 账本 | 本阶段只做**结算**（按 usage 与工具调用记账）；预扣与配额留到 Phase 3 |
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
internal/store/          接口 + 契约测试
internal/store/memory/   进程内实现（测试与 dev-local）
internal/store/postgres/ pgx 实现、SQL、迁移嵌入
migrations/              0001_init.sql 起
~~~

依赖方向：`api → runmgr → store → postgres`；`store` 不依赖 `agent`（事件用 `runmgr.Event` 的 DTO 形状，避免把 `agent.Event` 的 `error` 字段带进库）。

## 3. 依赖提案（按依赖政策 §3 登记为 `proposed`）

| 模块 | 版本 | `go` 指令 | 许可 | 依赖树 | 用途 |
|---|---|---|---|---|---|
| `github.com/jackc/pgx/v5` | `v5.13.0` | 1.25 | MIT | 6 个直接（pgpassfile / pgservicefile / puddle / x/sync / x/text），无 cgo | Postgres 驱动、连接池、`LISTEN/NOTIFY` |
| `github.com/prometheus/client_golang` | `v1.25.0` | 1.26 | Apache-2.0 | 约 15 个（common / procfs / protobuf / xxhash / compress 等） | `/metrics` 暴露 |
| `github.com/spf13/viper` | `v1.21.0` | 1.23 | MIT | 17 个直接（多数仅测试用），运行时约 10 个 | 配置读取、格式识别与层级合并；见 [ADR-0007](../adr/0007-config-yaml-viper.md) |

viper 的维护状态不满足依赖政策 §2「近 12 个月有发布或提交」：最近发布 2025-09、最近提交 2025-10。按该条目的例外条款登记，理由写在 ADR-0007——配置层功能稳定、上游仍在处理 issue。这是本阶段**唯一**带例外的依赖，复评触发点是出现安全问题。

不引入的候选：

- **lib/pq v1.12.3**：零依赖，但没有连接池、没有 `LISTEN/NOTIFY`、没有 batch，维护节奏慢于 pgx。否决。
- **goose / golang-migrate**：只要 `embed` + 版本表 + advisory lock，约 80 行；引入它们会带来一条比迁移逻辑本身大得多的依赖树。否决。
- **testcontainers-go**：集成测试用 CI 的 Postgres service + `TEST_DATABASE_URL` 即可。否决。
- **只引 `gopkg.in/yaml.v3` 自写合并**：依赖最小，但合并与覆盖逻辑要自己写并测试；如果将来要砍掉 viper，这是首选回退。当前否决。
- **koanf**：模块化、依赖更小，但生态与示例少于 viper。当前否决。

`prometheus/client_golang` 是 stack §1 决策 2 已定的；代价是约 15 个模块。若将来回到零依赖，可换成手写 exposer（text/plain 0.0.4，约 150 行）——那是一次显式决策，不在本阶段做。

## 4. 数据模型

~~~sql
CREATE TABLE runs (
    id            text PRIMARY KEY,
    tenant_id     text NOT NULL,
    principal_id  text NOT NULL,
    status        text NOT NULL,            -- queued|running|succeeded|failed|canceled|interrupted
    question      text,
    answer        text,
    stop_reason   text,
    spec_json     jsonb NOT NULL,
    usage_json    jsonb,
    cost_fen      bigint NOT NULL DEFAULT 0,
    worker_id     text,
    heartbeat_at  timestamptz,
    created_at    timestamptz NOT NULL,
    started_at    timestamptz,
    finished_at   timestamptz
);
CREATE INDEX runs_queue_idx ON runs (created_at) WHERE status = 'queued';
CREATE INDEX runs_stale_idx ON runs (heartbeat_at) WHERE status = 'running';

CREATE TABLE run_events (
    run_id     text NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    seq        bigint NOT NULL,
    type       text NOT NULL,
    at         timestamptz NOT NULL,
    payload    jsonb NOT NULL,
    PRIMARY KEY (run_id, seq)
);

CREATE TABLE tool_invocations (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id     text NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    step       int NOT NULL,
    tool       text NOT NULL,
    input_digest text NOT NULL,             -- 只存摘要，不存原文
    status     text NOT NULL,
    duration_ms int NOT NULL,
    cost_fen   bigint NOT NULL DEFAULT 0,
    error_code text,
    at         timestamptz NOT NULL
);

CREATE TABLE usage_ledger (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id  text NOT NULL,
    run_id     text NOT NULL,               -- 不设外键：账本不随 run 清理
    kind       text NOT NULL,               -- llm|tool
    entry_type text NOT NULL DEFAULT 'settle', -- hold|settle，本阶段只写 settle
    quantity   bigint NOT NULL,
    unit       text NOT NULL,               -- token|call
    cost_fen   bigint NOT NULL,
    at         timestamptz NOT NULL
);
CREATE INDEX usage_ledger_tenant_idx ON usage_ledger (tenant_id, at);

CREATE TABLE idempotency_keys (
    tenant_id    text NOT NULL,
    key          text NOT NULL,
    request_hash text NOT NULL,
    run_id       text NOT NULL,
    created_at   timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, key)
);

CREATE TABLE schema_migrations (
    version    int PRIMARY KEY,
    name       text NOT NULL,
    applied_at timestamptz NOT NULL
);
~~~

规则：

- **事件表是账本，状态表是缓存**：每次状态迁移与事件追加在同一个事务里；
- `seq` 在事务内分配（`INSERT ... SELECT coalesce(max(seq), 0) + 1`），`(run_id, seq)` 唯一约束兜底；
- `interrupted` 是**终态**：进程崩溃由 reaper 写入，不会回到 `running`；
- 账本不设外键，保留期清理不删它。

## 5. Store 接口

~~~go
type Store interface {
    Create(ctx context.Context, n NewRun) (Run, error)            // 含幂等键，同一事务
    Claim(ctx context.Context, workerID string) (Run, bool, error) // SKIP LOCKED
    Heartbeat(ctx context.Context, runID, workerID string) error
    Reap(ctx context.Context, staleAfter time.Duration) (int, error)

    AppendEvent(ctx context.Context, runID string, ev Event) (int64, error)
    Finish(ctx context.Context, runID string, out Outcome) error   // 状态 + 事件，同一事务
    Cancel(ctx context.Context, tenantID, runID string) error

    Get(ctx context.Context, tenantID, runID string) (Run, error)
    List(ctx context.Context, tenantID string, q ListQuery) ([]Run, string, error)
    Events(ctx context.Context, tenantID, runID string, after int64) ([]Event, error)

    RecordUsage(ctx context.Context, u Usage) error
    Sweep(ctx context.Context, before time.Time) (int, error)
    Ping(ctx context.Context) error
}
~~~

设计取向：**不暴露事务**。每个方法是一个完整意图，事务边界留在实现里；调用方写不出「半步提交」。memory 实现用一把锁 + 内存表，语义与 postgres 实现一致。

## 6. 编排改造

- **创建**：`Start` → `store.Create`（`queued`）→ `NOTIFY run_queued` 唤醒同进程 worker；claim 仍然读库，内存队列不再承担正确性。
- **抢占**：`UPDATE runs SET status='running', worker_id=$1, started_at=now() WHERE id = (SELECT id FROM runs WHERE status='queued' ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 1) RETURNING ...`。
- **心跳**：`heartbeat` 每 10 秒；reaper 每 10 秒把 `heartbeat_at < now() - stale_after` 的 `running` 标为 `interrupted`（写终态事件）。
- **订阅**：先挂 live 广播、再按 `seq > after` 回放，按 seq 去重后转发——避免「回放结束到 live 开始」之间的丢事件窗口。
- **关闭**：停止 claim → 等本地 run 到终态或超时 → 仍未完成的保持 `running`，交给下一次启动的 reaper（或优雅取消时直接写 `canceled`）。
- **GET / 列表**：直接读库；`runmgr` 不再持有全量历史。

## 7. 幂等与账本

- **幂等**：`INSERT ... ON CONFLICT (tenant_id, key) DO NOTHING RETURNING`。冲突时读原行：`request_hash` 相同 → 返回原 run（202，同一个 id）；不同 → `422 IDEMPOTENCY_CONFLICT`。并发重复提交由唯一约束裁决。
- **账本**：每次 LLM 完成写 `kind=llm, unit=token`，每次工具调用写 `kind=tool, unit=call`；`cost_fen` 由定价表换算（定价表属 Phase 3，本阶段先记 0 或配置值）。`entry_type` 预留 `hold`，但只写 `settle`。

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
