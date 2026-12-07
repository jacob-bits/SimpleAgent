# 后端化缺口分析

> 分析稿。对象：当前 v0（单进程 CLI）与"健壮后端"之间的差距。
> 相关：[DESIGN.md](../../DESIGN.md) §2/§12、[MCP 客户端设计（v2）](../design-drafts/mcp.md)、[docs/llm_adapter.md](../llm_adapter.md)。
> 本文只讨论缺口与目标形态，不含实施代码。

## 0. 结论

当前程序是一个**函数**：`Run(ctx, question) -> (Result, error)`，进程启动、读一个问题、跑完退出。
后端是一个**服务**：一个进程里同时存在很多 Run，每个 Run 有身份、有状态、有预算、有审计。

从"函数"到"服务"，缺的不是 HTTP 框架，而是三个中心：

1. **运行上下文**——模型、预算、工具集、system prompt 仍绑定在构造期；root 已随 `run.Call` 下移到调用期；
2. **运行状态与事件日志**——现在 messages 是 Run 内的局部切片，trace 是截断后写 stderr 的字符串，进程退出即丢失；
3. **执行边界**——工具的沙箱、认证、审批目前只是注册期三个 bool，没有任何运行时实现。

HTTP、数据库、指标是围绕这三者的管线。**先加 HTTP 而不先立这三个中心，会得到一个"能并发、不能多租户、不能恢复、不能审计、不能计费"的服务。**

### 0.1 前置条件

进入 Phase 0 之前，先清零 [基础建设检查](readiness.md) 的 P0 项；P1 项与 Phase 1 并行补齐。结论、证据与复现命令只维护在该文中，此处不复述。

## 1. 现状盘点

| 类别 | 内容 |
|---|---|
| 已经可用 | 配置加载与校验、ReAct 循环与 7 类终止守卫、工具契约与参数校验、read_file 边界、CLI 与退出码、httptest 端到端、CI（race/shuffle/gofmt/vet）、parser fuzz |
| 半成品 | `Capabilities`（3 个 bool，无实现）、`Budget`（只预扣不结算）、限流（进程内、按工具名窗口）、`Event`（截断；只有 run id，无 seq/时间戳/持久化）、`Usage`（已按 Run 累计；成本与账本未做） |
| 只有设计稿 | MCP 客户端（docs/design-drafts/mcp.md）、LLM 重试/流式、人工审批 |
| 完全缺失 | HTTP/API 契约、会话与运行状态、持久化、认证授权、多租户、队列与背压、结构化日志/指标/追踪、评测体系 |

关键代码事实（后文反复引用）：

- `agent.New` 一次性绑定 `cfg`、`registry`、`systemPrompt`，`Agent` 无 run 级状态（agent.go:93-109）。
- `readfile.New` 不再绑定根目录：根目录随 `run.Call` 在调用期传入，一个实例可服务多个根（readfile.go）。
- `Invoker` 的限流窗口以工具名为 key，`Budget` 由 Invoker 持有，都是进程级（invoker.go:17-22, 78-86）。
- `llm.Complete` 丢掉 `CompleteResult` 的 usage/finish_reason，Agent 无法做 token 账本（client.go:99-105）。
- `Event` 对 thought/observation 做 200/256 rune 截断，是**调试信号**，不能充当审计记录（trace.go:13-35）。
- `main` 用 signal 直接 cancel context：CLI 正确，服务端会把进行中的 Run 打断且不落状态（main.go:13-21）。

## 2. 三个缺失的中心

### 2.1 运行上下文：把"进程级"改成"调用级"

现在每个可配置项都只有一份：一个 root、一个模型、一个预算、一个工具集。第二个调用方进来时，要么共享（隔离失效），要么重启进程（不可用）。

需要一条贯穿 `Run -> Tool -> LLM` 的上下文：

```go
type Principal struct { TenantID, UserID string; Scopes []string }

type RunSpec struct {
    Model          string
    PromptVersion  string
    ToolAllowlist  []string
    AllowedRoots   []string
    MaxSteps       int
    TokenBudget    int64
    CostBudgetFen  int64
    Deadline       time.Time
}

type RunContext struct {
    RunID     string
    Principal Principal
    Spec      RunSpec
    Quota     *Quota      // 预扣与结算
    Events    EventSink   // 运行事件出口
}
```

原则：**能共享的不要 per-run 构造，必须 per-run 的不要放进单例。**
Agent、Registry、Invoker、LLM Client 都可以共享；root、工具白名单、预算、截止时间、事件出口必须随 Run 传入。

这是收益最高、风险最低的一步，因为可以做到行为不变：现有 CLI 构造一个固定的 RunContext 即可。

### 2.2 运行状态与事件日志：让"过程"成为一等公民

现在一次运行的过程只存在于栈上。后端需要的持久化、流式、审计、计费、断点恢复、问题排查，本质上是同一个东西的五个读法：**一条按序追加的事件流**。

```text
queued -> running -> (waiting_approval | waiting_tool) -> succeeded
                    \-> failed | canceled | expired
```

规则：

- `run_events(run_id, seq, type, ts, payload)` 只追加，`seq` 每 Run 单调递增；
- 状态迁移与事件追加在**同一个事务**里，事件流是唯一的真相源，`runs` 表只是当前状态的物化视图；
- 事件类型直接继承现有 EventKind（step/tool/control/stop）并扩展：`run.started`、`llm.requested`、`llm.completed`、`approval.requested`、`run.finished`；
- 流式客户端用 `Last-Event-ID` 断线重连，从任意 seq 回放，不需要额外的"会话恢复"设计。

### 2.3 执行边界：从"声明"到"强制"

`Capabilities{Authenticator, SandboxRunner, Approver}` 目前只是注册期的 fail-closed 门控，没有实现；而内置 read_file 三项都声明为 false，所以这道门在生产里从未真正触发。

只要后端要写文件、执行命令、访问第三方 API，就必须有执行器：

```go
type Executor interface {
    Run(ctx context.Context, req ExecRequest) (ExecResult, error)
}
```

四种实现，按信任等级选择：进程内（可信内置工具）、子进程（rlimit + 超时强杀）、容器（不可信工具）、远程（MCP Server）。

配套三件：

- **凭据代理**：per-tenant secret handle，工具拿到的是引用而不是明文，明文永远不进 prompt、不进日志；
- **审批**：审批请求要持久化（waiting_approval 是一个可跨越进程重启的状态），带 TTL 和恢复点；
- **强制隔离**：现在 `memory_limit_mb` 只是元数据，`timeout` 依赖工具自觉遵守 context。边界必须由执行器强制，而不是由工具承诺。

## 3. 缺口清单

优先级：P0 = 不做就不能对外提供稳定服务；P1 = 上线后三个月内必然要补；P2 = 规模化后再做。

### 3.1 接口与契约

| 缺口 | 为什么 | P |
|---|---|---|
| API 契约（OpenAPI + 版本前缀） | 现在 flag 和退出码就是契约，无法被 SDK/前端消费 | P0 |
| 统一错误模型 | 内部哨兵错误到外部 code/HTTP 状态/是否可重试的映射表不存在 | P0 |
| 业务失败 vs 传输失败 | `stop_reason=max_steps` 应是 200 + status=failed，不是 500；很多实现会混淆 | P0 |
| 流式输出（先 step 级 SSE） | LLM 不流式也能按步推送事件；token 级流式可以后置 | P1 |
| 取消与幂等键 | 客户端断开是否取消 Run、重试是否重复计费，必须先定语义 | P1 |
| 列表/分页/保留期查询 | 运维与前端都需要 | P2 |

> 2026-12-05 更新：OpenAPI 契约已由代码生成，见 [api/openapi.yaml](../../api/openapi.yaml) 与 [ADR-0009](../adr/0009-openapi-generated-from-code.md)；本表保留 2026-12-03 的缺口分析，其余项不变。

### 3.2 运行编排

| 缺口 | 为什么 | P |
|---|---|---|
| RunManager（状态机 + 准入） | 无准入时，几个并发 Run 就能打满上游配额和内存 | P0 |
| 并发/租户配额 + 有界队列 | 需要背压；队列满时要快速 429 而不是无限堆积 | P0 |
| 优雅关闭与排空 | 现在 signal 直接 cancel，进行中的 Run 丢失且状态不落库 | P0 |
| 异步执行（202 + 事件流） | 8 步 × 60s LLM 超时的最坏情况远超网关超时 | P1 |
| 断点恢复 | 进程重启后 running 状态的 Run 需要明确结局 | P2 |
| 超时层级（接入层/Run/步/工具） | 现在只有 Run 与 LLM 两级，且接入层不设预算 | P1 |

### 3.3 智能体核心

| 缺口 | 为什么 | P |
|---|---|---|
| 解析失败修复（一次重问） | 8 步循环的成功率是乘性的：每步 98% 时整轮只有约 85% | P0 |
| token 预算与上下文压缩 | 现在按 UTF-8 字节计，且超预算直接终止；后端用户会频繁撞上 | P1 |
| 原生 tool calling（或作为主协议） | 提示词 JSON 协议的固有失败率在规模化后会被放大 | P1 |
| 单步多工具/并行工具 | 每步一个工具会加速耗尽 max_steps，拖长延迟 | P2 |
| 模型路由与降级 | 单 provider 意味着单点，且无法按租户做成本分层 | P2 |
| 提示词版本化 + 指纹 | 复现与灰度都需要知道"这条 Run 用的是哪个 prompt/model" | P1 |
| 多轮会话 | 现在一次 Run 只有一个问题 | P1 |
| 用量与成本结算 | `Usage` 在 Agent 层被丢弃，token 成本无法入账 | P1 |

### 3.4 工具与执行

| 缺口 | 为什么 | P |
|---|---|---|
| Executor 抽象与沙箱 | 见 §2.3；任何写操作都依赖它 | P1 |
| 审批流（持久化 + TTL + 恢复） | `Dangerous` 工具目前根本无法注册，也没有替代路径 | P1 |
| 凭据代理 | 现在只有全局一个 API Key | P1 |
| MCP 客户端 | 设计已完成（[MCP 客户端设计（v2）](../design-drafts/mcp.md)），是低成本扩展工具面的路径 | P1 |
| 工具输出信任标记 | 文件内容会进 prompt，提示词注入需要在协议层标注来源 | P1 |
| 工具级资源强制 | 内存/CPU/时间目前是声明式的 | P2 |
| 结果大小上限与截断策略 | 大 observation 会挤爆预算并放大成本 | P1 |

### 3.5 状态与数据

| 缺口 | 为什么 | P |
|---|---|---|
| 持久化层与 schema 迁移 | 目前零状态，重启即清空 | P1 |
| Run/事件/用量/审批/幂等 数据模型 | 见 §5 | P1 |
| 一致性（事件与状态同事务） | 否则会出现"状态成功但事件缺失" | P1 |
| 保留期、PII 脱敏、删除 | 有用户数据就必须有 | P2 |
| 缓存（配置/工具定义/prompt） | 高频构造时的浪费 | P2 |

### 3.6 身份、授权与配额

| 缺口 | 为什么 | P |
|---|---|---|
| 调用方认证（API Key / OIDC） | 现在没有任何调用方身份 | P0（一旦多租户） |
| 租户隔离（文件根、工具集、密钥、数据） | 进程级 root 直接阻断多租户 | P0 |
| 工具级授权（scope → 工具白名单） | `RequiresAuth` 说的是**工具的上游凭据**，不是调用方身份，两者常被混淆 | P1 |
| 配额与限流（RPM/TPM/成本） | 现有窗口是进程内、按工具名，无法跨副本 | P1 |
| 审计日志 | 谁、何时、用哪个凭据、读了哪个文件 | P1 |

### 3.7 可观测性

| 缺口 | 为什么 | P |
|---|---|---|
| 结构化日志（slog JSON + run_id/tenant/step） | 现在只有 stderr 的格式化 trace，无关联 id | P0 |
| 指标（Run/步数/延迟/token/成本/工具错误/解析失败/队列深度） | 没有指标就无法定义 SLO，也无法定位劣化 | P0 |
| 分布式追踪（OTel span：run → step → llm/tool） | 跨 LLM 与工具的耗时归因 | P1 |
| 审计日志与调试日志分离 | 审计要求完整，调试要求截断，两者不能共用一条流 | P1 |
| pprof / 持续 profiling | 内存与 goroutine 泄漏排查 | P2 |
| 健康检查（live/ready + 依赖探测） | 部署前置条件 | P0 |

### 3.8 交付与运维

| 缺口 | 为什么 | P |
|---|---|---|
| HTTP server | 已用 `net/http` 落地；路由层确定改用 chi，见 [stack.md](stack.md) §1 决策 7 | P0 |
| 中间件链（recover/request-id/超时/鉴权/限流/访问日志/指标） | 健壮性的主要落点 | P0 |
| 配置分层（env 覆盖、12-factor） | 现在只有 JSON 文件 + flag，容器化不便 | P1 |
| 部署物（Dockerfile、健康探针） | 已落地（2026-12-07）：Dockerfile、compose、`-healthcheck`、GHCR 镜像 | P1（已完成） |
| 连接池与并发上限 | 上游 LLM 与 DB 都需要 | P1 |
| 灰度与特性开关（模型/prompt 维度） | 换模型不应该靠重启 | P2 |

### 3.9 质量工程

| 缺口 | 为什么 | P |
|---|---|---|
| 集成测试（真实 DB/队列） | 现有 httptest 覆盖不到存储与并发 | P1 |
| 并发与泄漏测试（goleak、-race 下的多 Run） | 服务端第一类故障 | P1 |
| 负载与容量测试 | 单 Run 的内存/连接占用需要量化 | P2 |
| 混沌（LLM 429/超时、DB 断连、工具挂死） | 健壮性必须被主动验证 | P2 |
| 评测集（任务成功率、工具准确率、步数、成本） | 智能体的"功能正确"是概率性的，必须用评测回归 | P2 |
| 契约测试（OpenAPI、MCP 一致性） | 防止客户端与服务端漂移 | P2 |

## 4. 目标架构

```text
             clients: web / SDK / CLI / MCP host
                          |
        HTTP+JSON, SSE (/v1/runs, /v1/runs/{id}/events)
                          |
   +----------------------v---------------------------+
   | api: 鉴权 -> 租户 -> 限流 -> 幂等 -> handler      |
   +----------------------+---------------------------+
                          | create(202) / stream / cancel
   +----------------------v---------------------------+
   | run.Manager: 状态机、准入、配额、恢复、取消        |<----+
   +----------------------+---------------------------+     |
                          | RunContext(principal,spec,quota) |
   +----------------------v---------------------------+     |
   | agent core: 循环/解析/守卫/prompt（已有）          |     |
   +------+-------------------------------+-----------+     |
          |                               |                 |
   +------v------+               +--------v-------------+    |
   | llm gateway |               | tool runtime         |    |
   | 重试/流式   |               | executor/sandbox     |    |
   | 路由/计量   |               | approval/credential  |    |
   +------+------+               | MCP client           |    |
          |                      +--------+-------------+    |
          v                               v                  |
     providers                    external systems           |
                                                             |
   +---------------------------------------------------------+
   | store: runs / run_events / tool_invocations / ledger     |
   |        approvals / idempotency / audit                   |
   +---------------------------------------------------------+
```

新增包建议（核心保持标准库，基础设施层按 [dependency_policy.md](../dependency_policy.md) 逐项引入）：

```text
cmd/server/          新入口
internal/api/        路由、中间件、DTO、错误映射
internal/run/        Manager、状态机、准入、恢复
internal/store/      接口 + memory/ + postgres/
internal/exec/       Executor：inproc / subprocess / container / mcp
internal/auth/       principal、token 校验、scope
internal/obs/        slog、metrics、otel、event sink
migrations/          SQL
api/openapi.yaml
```

## 5. 数据模型草案

| 表 | 关键列 | 用途 |
|---|---|---|
| runs | id, tenant_id, principal_id, status, spec_json, stop_reason, answer, usage_json, cost_fen, created_at, started_at, finished_at | 运行头与终态 |
| run_events | run_id, seq, type, ts, payload_json | 流式回放 / 审计 / 调试 |
| messages | run_id, seq, role, content, tokens | 上下文与复现 |
| tool_invocations | id, run_id, step, tool, input_digest, status, duration_ms, cost_fen, error_code | 工具审计与计费 |
| approvals | id, run_id, tool_call_id, status, expires_at, decided_by, decided_at | 人工审批 |
| sessions | id, tenant_id, principal_id, created_at | 多轮会话 |
| usage_ledger | id, tenant_id, run_id, kind(llm/tool), quantity, unit, cost_fen, ts | 账本（预扣 + 结算） |
| idempotency_keys | tenant_id, key, request_hash, run_id | 重复提交去重 |
| audit_log | id, tenant_id, actor, action, resource, ts, detail | 合规 |

一句话原则：**事件表是账本，状态表是缓存**。

## 6. API 契约草案

```text
POST /v1/runs                      -> 202 {run_id, status}
GET  /v1/runs/{id}                 -> 终态或当前状态
GET  /v1/runs/{id}/events          -> SSE，支持 Last-Event-ID 续传
POST /v1/runs/{id}/cancel          -> 202
POST /v1/runs/{id}/approvals/{aid} -> {decision, reason}
GET  /v1/runs?status=&cursor=      -> 列表
GET  /v1/tools                     -> 按租户过滤后的工具定义
GET  /healthz  /readyz  /metrics
```

错误信封：

```json
{"error":{"code":"UPSTREAM_RATE_LIMITED","message":"...","retryable":true,
          "request_id":"req_...","details":{}}}
```

映射要点：

| 情形 | HTTP | code |
|---|---|---|
| 参数/配置非法 | 400 | INVALID_REQUEST |
| 未认证 / 无权限 | 401 / 403 | UNAUTHENTICATED / FORBIDDEN |
| 配额或并发超限 | 429 + Retry-After | QUOTA_EXCEEDED / TOO_MANY_RUNS |
| Run 不存在 | 404 | RUN_NOT_FOUND |
| Run 正常结束但未答出 | **200** | status=failed + stop_reason |
| 上游 LLM 5xx/超时 | 502 / 504 | UPSTREAM_UNAVAILABLE / UPSTREAM_TIMEOUT |
| 本服务超时 | 504 | RUN_TIMEOUT |

"业务失败不是传输失败"是这张表里最容易做错的一行。

事件类型（继承并扩展现有 EventKind）：

```text
run.queued | run.started | step.started | llm.requested | llm.completed
tool.requested | tool.completed | approval.requested | approval.resolved
run.finished | run.canceled
```

## 7. 演进路线

### Phase 0 — 立缝（无行为变化，3~5 天）

- `RunContext/RunSpec` 从 Agent/readfile 构造期移到 Run 调用期（已完成）；
- 事件模型扩展为 `Event{run_id, seq, ts, type, data}` + `EventSink`（run id 已就位，缺 seq/ts；stderr sink 保持 CLI 不变）；
- Agent 接收并按 Run 累计 `Usage`，`Result` 增加 usage/duration（已完成；cost 需定价表，属 P1）；
- 现有测试不改断言全绿，CLI 输出逐字节不变。

**验收**：`make check` 通过；CLI 行为零变化；新增的 context 参数有单元测试。

### Phase 1 — 可并发的单实例服务

> 实施设计见 [phase1.md](phase1.md)；以下只保留阶段目标，细节以设计稿为准。

- `cmd/server` + `internal/api`（Go 1.22 ServeMux，不引框架）；
- 中间件：recover、request-id、访问日志、超时、静态 API Key 鉴权；
- `internal/runmgr`：状态机、信号量准入、取消；
- 内存态 Record；SSE 按步推送；
- `/healthz`、`/readyz`；优雅关闭（停止接入 → 排空 → 落终态）。`/metrics` 留到 Phase 2。

**验收**：100 并发 Run 在 `-race` 下无竞态；取消在 1 秒内生效；关闭时不丢终态。

### Phase 2 — 持久化与异步

> 实施设计见 [phase2.md](phase2.md)；以下只保留阶段目标，细节以设计稿为准。

- Postgres + migrations：§5 的表；
- 队列用 Postgres `SKIP LOCKED`（先不引 Redis）；worker pool；
- 事件与状态同事务；`Idempotency-Key` 唯一约束；
- 预扣 + 结算账本（LLM 按 usage 结算，工具按 cost_per_use）；
- 重启后 `running` 标记为 `interrupted`，支持从 checkpoint 续跑；
- 保留策略与 PII 脱敏。

**验收**：`kill -9` 后无脏状态；同一幂等键重复提交只产生一次费用；事件流可完整回放。

### Phase 3 — 执行面

- Executor 抽象 + 子进程/容器沙箱；
- 审批流（waiting_approval + TTL + 恢复）；
- 凭据代理；
- MCP 客户端（按 [MCP 客户端设计（v2）](../design-drafts/mcp.md)）；
- 原生 tool calling + 单步多工具；
- 上下文压缩与 token 预算。

**部署**：本阶段引入 Executor 与沙箱，部署形态与需要容器化的依赖清单见 [deployment.md](deployment.md)。

**验收**：危险工具在无 approver 时仍 fail-closed；审批超时后 Run 终态明确且可审计。

### Phase 4 — 质量与规模

- 评测集与 golden traces（模型/prompt 版本固定）；
- 负载与混沌测试；SLO 看板与告警；
- 灰度（按租户/模型/prompt）与特性开关。

**验收**：发布门槛包含任务成功率、平均步数、P95 延迟、单 Run 成本四项回归。

## 8. 关键决策（2026-12-03 部分已定）

| 决策 | 选项 / 结论 | 影响 |
|---|---|---|
| 单租户内部服务 / 多租户 | 多租户要引入 tenant 维度、配额、隔离、审计 | 决定 §3.6 是否 P0 |
| 同步 HTTP / 异步 Run + SSE | 8 步长任务基本只能异步 | 决定 RunManager 与队列 |
| 工具执行边界 | 进程内 / 子进程 / 容器 / 远程 | 决定 Executor 与凭据模型 |
| 依赖方向 | **已定（2026-12-03）**：Postgres、Prometheus SDK、OpenTelemetry | 按 [dependency_policy.md](../dependency_policy.md) 登记；模块/版本见 [stack.md](stack.md) §6 |
| 主协议 | 提示词 JSON 继续为主 / 原生 tool calling 为主 | 决定 parser 的命运与失败率 |
| 存储 | **已定（2026-12-03）：Postgres 单库，不加 Redis** | 队列用 `SKIP LOCKED`；跨副本限流仍待解 |

已定项见 [stack.md](stack.md) §1；其余边做边定。

## 9. 不该做的事

- 不拆微服务、不上 service mesh；一个二进制 + 一个数据库足够撑到很高量级。
- 不引 DI 框架（wire/fx）；现在只有 4 个组件，构造函数注入更清楚。
- 不自研任务队列；Postgres `SKIP LOCKED` 起步。
- 不在只有一个存储实现时抽象三层 repository；一个接口 + 一个内存 fake 就够。
- 不自研沙箱；用容器或既有工具。
- 不追求 token 级流式；step 级 SSE 已经能支撑产品体验。
- 一上来不做记忆/RAG/多智能体；先把单轮跑稳。

## 10. 最先会咬人的五个问题

1. **没有准入控制**：几个并发 Run 就能打满上游配额与内存，故障从"慢"直接变"全挂"。
2. **没有持久状态**：发布一次就丢失所有进行中的任务，且无法解释"刚才发生了什么"。
3. **进程级绑定**：第二个调用方进来时才发现 root/预算/工具集无法隔离，返工面覆盖全部构造路径。
4. **没有重试与解析修复**：单步失败率在 8 步循环里被乘性放大（98%^8 ≈ 85%），且失败直接终止。
5. **没有结构化遥测**：无法回答"为什么失败"，排障退化成人肉读日志。

这五项都不大，但都在关键路径上，建议按此顺序处理。