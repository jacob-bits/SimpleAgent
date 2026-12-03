# Phase 1 设计：单实例 HTTP 服务

> 状态：已实施（Phase 1，四个 PR 见 §13）· 日期：2026-12-03
> 上游：[overview.md](overview.md) §7 Phase 1、[readiness.md](readiness.md)
> 相关：[p0-design.md](p0-design.md)（P0 前置设计）
> 后续变更：路由层已于 2026-12-03 从 ServeMux 换成 chi（[stack.md](stack.md) §1 决策 7），本文的路由与中间件描述保留当时的 ServeMux 设计。

## 0. 决策摘要

| 决策 | 结论 |
|---|---|
| 路由 | 标准库 `net/http`（Go 1.22 ServeMux）；chi 留到 Phase 2 评估，Phase 1 保持零依赖 |
| 模式 | 异步：`POST` 返回 202 + `run_id`，事件走 SSE |
| 鉴权 | 两种模式：`key`（静态 Key，非回环必填）与 `dev-local`（回环 + 无 Key）。`local` 是保留的**部署模式标识**，不是租户 |
| 输入限额 | 三层：HTTP body（413）→ input 字段（413）→ 运行预算（context_budget 终止）；口径统一为 TrimSpace 后的 UTF-8 字节数 |
| 租户 | `server.tenants` 映射租户 → 多根目录；`run.Spec.AllowedRoots` 由租户策略填充 |
| 日志 | `log/slog` JSON，必做 |
| 指标 | Phase 2 实现；本文只给指标清单与埋点位置 |

## 1. 范围

**做**：`cmd/server`、异步运行编排、SSE、内存态、静态 Key、租户根目录、slog、健康检查、优雅关闭。

**不做**：chi、持久化、OIDC、配额账本、审批、沙箱、`/metrics`、成本。

## 2. 包结构

```text
cmd/server/main.go
internal/api/       路由、中间件、DTO、错误映射、SSE
internal/runmgr/    状态机、准入、执行、事件扇出、取消、关闭
internal/obs/       slog 封装与上下文字段（无依赖）
internal/app/       共享装配 BuildAgent
internal/config/    + ServerConfig / TenantConfig
internal/run/       + State
```

依赖方向：`api → runmgr → agent/run`，`app → agent/llm/tool/config`，`obs` 被 api/runmgr/server 引用。`runmgr` 独立于 `run`，避免 `run ↔ agent` 成环。

## 3. 配置

```go
type Config struct {
	LLM    LLMConfig    `json:"llm"`
	Agent  AgentConfig  `json:"agent"`
	Tools  ToolsConfig  `json:"tools"`
	Server ServerConfig `json:"server"`
}

type ServerConfig struct {
	Addr              string                  `json:"addr"`                // 默认 "127.0.0.1:8080"
	MaxConcurrentRuns int                     `json:"max_concurrent_runs"` // 默认 4
	QueueSize         int                     `json:"queue_size"`          // 默认 32
	RunTimeoutSeconds int                     `json:"run_timeout_seconds"` // 默认 120
	ShutdownSeconds   int                     `json:"shutdown_seconds"`    // 默认 15
	APIKeysEnv        string                  `json:"api_keys_env"`        // 默认 SIMPLEAGENT_API_KEYS
	Tenants           map[string]TenantConfig `json:"tenants"`
}

type TenantConfig struct {
	AllowedRoots []string `json:"allowed_roots"`
}
```

示例：

```json
"server": {
  "addr": "127.0.0.1:8080",
  "tenants": {
    "acme": { "allowed_roots": ["/srv/acme/docs"] }
  }
}
```

**校验规则**（`config.Validate`，失败退出 2）：

1. `addr` 可解析且端口非空；`max_concurrent_runs > 0`、`queue_size >= 0`、两个超时 > 0。
2. 租户名匹配 `^[a-z0-9][a-z0-9_-]{0,31}$`；每个租户至少一个 root。
3. **空 tenants**：只允许 `dev-local` 模式（回环 + 无 Key），根固定为 `[tools.allowed_root]`；`key` 模式要求显式配置 tenants。
4. 保留字：tenant id `local` 出现在 `tenants` 中时校验失败。
5. root 的存在性校验放在启动装配（`app.BuildAgent` 的 roots 参数），`config` 包不做文件系统 IO。
6. 输入上限常量 `DefaultMaxInputBytes = 64 << 10` 定义在本包，CLI 与 server 共用；配置化（`server.max_input_bytes`）留到需要时再加。

## 4. 鉴权与运行模式

服务端只有两种模式，由**监听地址 + 是否配置 Key** 在启动时决定，运行期不可切换：

| 模式 | 触发条件 | 身份来源 | tenant |
|---|---|---|---|
| `key` | 配置了 API Key | `Authorization: Bearer <key>` → Key 映射 | 来自映射，客户端不可指定 |
| `dev-local` | 未配置 Key **且** 监听回环地址 | 无（无身份） | 固定注入保留值 `local` |

`local` 是**部署模式标识，不是租户**，四条约束同时成立：

1. **只由服务端注入**：请求体或请求头里出现 `tenant` 一律 400（严格 JSON 解码本就拒绝未知字段），客户端不能自称 `local`。
2. **模式门控，不是缺省值**：只有「回环 + 无 Key」才注入；只要配置了 Key，tenant 必须来自 Key 映射，映射不到即 401。`local` 永远不会成为“忘记配 Key”的兜底。
3. **保留字**：配置里出现 tenant id `local` 时启动失败（避免与开发身份撞名，日志、指标、目录映射都会混淆）。
4. **权限最严**：`dev-local` 只拿 `[tools.allowed_root]`，不因名字放宽；`key` 模式租户只拿各自的 `allowed_roots`。

运维可见性：

- 启动 warning：`unauthenticated dev mode: tenant=local, bind=127.0.0.1:8080`；
- `/healthz` 返回 `{"status":"ok","mode":"dev-local"|"key"}`，便于确认当前形态；
- API 文档必须写明：`local` 表示“本机开发、无身份”，不携带任何授权含义。

```go
type Auth struct { /* mode, keys, ... */ }

// NewAuth 根据监听地址、密钥串与已配置租户构造认证器。
//   spec 为空 + 回环   → dev-local（tenant 固定为 local）
//   spec 为空 + 非回环 → 错误（启动失败）
//   spec 非空          → key 模式，格式 "tenant:secret[,tenant:secret]"；
//                        Key 引用的租户必须已配置，否则启动失败。
func NewAuth(addr, spec string, knownTenants map[string]struct{}) (*Auth, error)

func (a *Auth) Authenticate(r *http.Request) (run.Principal, error)
func (a *Auth) Mode() string // "key" | "dev-local"
```

实现要点：

- 回环判定：`net.SplitHostPort(addr)` 的 host 为 `127.0.0.1`、`::1`、`localhost`；**空 host（`:8080`）视为非回环**，必须配 Key。
- Key 从 `os.Getenv(cfg.Server.APIKeysEnv)` 读取，`crypto/subtle.ConstantTimeCompare` 比较；认证失败 401 + `WWW-Authenticate: Bearer`。
- 配置了 Key 但 `tenants` 为空：启动失败（不存在可映射的租户）。
- Phase 2 用 OIDC 实现同一 `Authenticator` 语义，`Principal` 增加真实 `UserID`/`Scopes`。

## 5. 对象与签名

### 5.1 internal/run

```go
type State string

const (
	StateQueued    State = "queued"
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
	StateCanceled  State = "canceled"
)

func (s State) Terminal() bool
```

### 5.2 internal/runmgr

```go
type Runner interface {
	RunWith(ctx context.Context, rc agent.RunContext, question string) (agent.Result, error)
}

type TenantPolicy struct {
	AllowedRoots []string
}

type Request struct {
	Principal run.Principal // 来自认证
	Question  string
	TenantID  string
}

type Record struct {
	ID         string
	TenantID   string
	State      run.State
	Question   string
	Principal  run.Principal
	CreatedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	Result     agent.Result // #18 合入后含 Usage/Duration
	Failure    *Failure
}

type Failure struct {
	Code    string // TIMEOUT | CANCELED | LLM_ERROR | INVALID_RESPONSE | INTERNAL
	Message string
}

type Event struct {
	Seq   int64
	Time  time.Time
	Agent agent.Event
}

type Config struct {
	MaxConcurrent int
	QueueSize     int
	RunTimeout    time.Duration
	EventBuffer   int // 默认 256
	SubBuffer     int // 默认 64
	Tenants       map[string]TenantPolicy
	Now           func() time.Time
}

func New(cfg Config, runner Runner) (*Manager, error) // 校验租户策略非空

func (m *Manager) Start(ctx context.Context, req Request) (*Record, error)
func (m *Manager) Get(tenantID, id string) (*Record, bool)
func (m *Manager) List(tenantID string, limit int, cursor string) ([]*Record, string)
func (m *Manager) Cancel(tenantID, id string) error
func (m *Manager) Subscribe(tenantID, id string, afterSeq int64) (<-chan Event, func(), error)
func (m *Manager) Close(ctx context.Context) error
func (m *Manager) Draining() bool // /readyz 用：Close 之后返回 true
```

错误：`ErrQueueFull`、`ErrNotFound`、`ErrNotCancelable`、`ErrUnknownTenant`、`ErrClosed`。

执行语义：

```go
func (m *Manager) execute(rec *Record) {
	policy := m.cfg.Tenants[rec.TenantID]
	spec := run.Spec{
		AllowedRoots: policy.AllowedRoots,
		Deadline:     m.clock().Add(m.cfg.RunTimeout),
	}
	ctx, cancel := context.WithCancel(m.baseCtx)
	rec.cancel = cancel
	res, err := m.runner.RunWith(ctx, agent.RunContext{
		Context: run.Context{RunID: rec.ID, Principal: rec.Principal, Spec: spec},
		Events:  m.sink(rec),
	}, rec.Question)
	m.finish(rec, res, err)
}
```

- 事件：`sink` 内 `Seq++`、环形缓冲、非阻塞广播；终态先写 Record，再发 `stop`，再关通道。
- 订阅在**同一把锁**下完成「重放 + 注册」，消除丢事件窗口。
- 运行 ctx 派生自 `m.baseCtx`，**不继承请求 ctx**；客户端断开不取消。
- `Start` 前校验租户存在 → `ErrUnknownTenant`（403）。

### 5.3 internal/api

```go
type Deps struct {
	Manager *runmgr.Manager
	Auth    Authenticator
	Logger  *slog.Logger
	Now     func() time.Time
}

func New(deps Deps) (*Server, error)
func (s *Server) Handler() http.Handler
```

路由（标准库，Go 1.22 模式 + `r.PathValue`）：

```go
mux.HandleFunc("POST /v1/runs", s.handleCreateRun)
mux.HandleFunc("GET /v1/runs", s.handleListRuns)
mux.HandleFunc("GET /v1/runs/{id}", s.handleGetRun)
mux.HandleFunc("GET /v1/runs/{id}/events", s.handleEvents)
mux.HandleFunc("POST /v1/runs/{id}/cancel", s.handleCancel)
mux.HandleFunc("GET /healthz", s.handleHealthz)
mux.HandleFunc("GET /readyz", s.handleReadyz)
```

中间件（自写）：全局 requestID / recover / accessLog；`/v1` 路由加 auth；除 SSE 外的业务路由加 30s 请求超时（SSE 需要活到运行结束，刻意豁免）。

DTO 与 SSE：`runDTO`、`errorInfo`、`eventDTO`、`writeSSE`；`eventDTO` 独立定义，不直接序列化 `agent.Event`（其 `Err error` 会序列化成 `{}`）。

### 5.4 internal/obs

```go
func New(level slog.Level, w io.Writer) *slog.Logger           // JSON handler
func WithRequestID(ctx context.Context, id string) context.Context
func RequestID(ctx context.Context) string
func WithRun(ctx context.Context, tenantID, runID string) context.Context
func From(ctx context.Context, base *slog.Logger) *slog.Logger // 附加 request_id/tenant/run_id
```

### 5.5 internal/app

```go
// BuildAgent 校验 roots（存在且是目录）并装配 Agent。
// CLI 传入 []string{cfg.Tools.AllowedRoot}；server 传入所有租户 root 的并集。
func BuildAgent(cfg *config.Config, roots []string, opts ...agent.Option) (*agent.Agent, error)
```

## 6. 调用逻辑

### 6.1 输入限额（三层）

| 层 | 限制 | 超限行为 |
|---|---|---|
| HTTP body | `http.MaxBytesReader`；上限 `6*MaxInputBytes + 8 KiB`（单个 JSON 字符串字段最坏 6 倍转义 + 信封余量） | 413 `REQUEST_TOO_LARGE`，不解析 JSON |
| 业务字段 | `TrimSpace(input)` 的 UTF-8 字节数 ≤ `MaxInputBytes`（64 KiB） | 413 `INPUT_TOO_LARGE` |
| 运行预算 | `agent.max_history_chars`（默认 200000 字节，含 system prompt 与历史） | 运行中 `context_budget` 终止，run 对象 `status=failed`，**不是**请求错误 |

计数口径：统一为 **`TrimSpace` 之后的 UTF-8 字节数**，三个入口一致：

- CLI stdin：读取上界 `2*MaxInputBytes` 仅作内存护栏，判定在 trim 之后；
- CLI 位置参数：join + trim 后同样判定（当前未限长，需补一行检查与测试）；
- HTTP：解码后判定。

常量：`internal/config` 定义 `DefaultMaxInputBytes = 64 << 10`，CLI 与 server 共用，避免两处各写一份漂移；配置化（`server.max_input_bytes`）留到需要时再加。

上游 400 与本地 413 必须区分：64 KiB 只是传输护栏，不代表模型上下文（约 1.6 万–6 万 token）；上游因超长返回的 400 映射为 `UPSTREAM_INVALID`，不是 `INPUT_TOO_LARGE`。

**POST /v1/runs**

1. `auth` → `Principal{TenantID}`，写入 ctx。
2. 解码 `{"input": "..."}`，按 §6.1 三层校验（body 上限 → 字段上限），超限分别返回 `REQUEST_TOO_LARGE` / `INPUT_TOO_LARGE`。
3. `run.NewID()`；`mgr.Start(ctx, Request{Principal, TenantID, Question})`。
4. 成功 → 202 `{"id": "...", "status": "queued"}`；`ErrQueueFull` → 429 + `Retry-After: 1`；`ErrUnknownTenant` → 403。
5. worker：`queued → running`，`agent.RunWith`，终态写 Record。
6. 终态失败映射：`context.DeadlineExceeded` → `TIMEOUT`；`context.Canceled` 且由 Cancel 触发 → `CANCELED`；其余按 `agent.StopReason` 映射 `LLM_ERROR`/`INVALID_RESPONSE`。

**GET /v1/runs/{id}/events**

1. `Last-Event-ID` → `afterSeq`（非法值按 0 处理）。
2. `mgr.Subscribe(tenant, id, afterSeq)`：先重放，再实时。
3. `writeSSE` + `Flush`；15s 心跳 `: ping`；终态或 ctx 结束返回。

**POST /v1/runs/{id}/cancel**：`ErrNotCancelable`(409) / `ErrNotFound`(404) / 202；终态 `canceled` + `Failure{code:"CANCELED"}`。

**关闭**：`httpSrv.Shutdown` 先停接入（SSE 连接随 ctx 关闭）→ `mgr.Close` 停止入队、等运行、超时取消。

## 7. 日志（slog）

| 事件 | 级别 | 字段 |
|---|---|---|
| `http.request` | Info | `request_id, method, path, status, duration_ms, tenant, bytes` |
| `run.rejected` | Warn | `request_id, tenant, reason` |
| `run.created` | Info | `run_id, tenant, queue_depth` |
| `run.started` | Info | `run_id, tenant` |
| `run.finished` | Info/Warn | `run_id, tenant, status, stop_reason, steps, duration_ms, prompt_tokens, completion_tokens`（#18 后） |
| `run.canceled` | Info | `run_id, tenant, by=client\|shutdown` |
| `server.start` / `server.stop` | Info | `addr` |

约束：不记录 API Key、不记录 question/answer 正文（只记 `input_bytes`）、错误只记 `code + message`；统一经 `obs.From(ctx, ...)` 附加字段。

## 8. 指标方案（Phase 2 实现）

| 指标 | 类型 | 埋点 |
|---|---|---|
| `simpleagent_runs_total{status}` | counter | `runmgr.finish` |
| `simpleagent_run_duration_seconds` | histogram | `runmgr.finish` |
| `simpleagent_run_steps` | histogram | `runmgr.finish` |
| `simpleagent_queue_depth` | gauge | `Start` / worker 取出 |
| `simpleagent_inflight_runs` | gauge | `execute` 进入/退出 |
| `simpleagent_admission_rejected_total{reason}` | counter | `Start` 拒绝分支 |
| `simpleagent_http_requests_total{route,status}` | counter | accessLog 中间件 |
| `simpleagent_http_request_duration_seconds` | histogram | accessLog 中间件 |
| `simpleagent_llm_tokens_total{kind}` | counter | Agent 汇总 Usage 后（Phase 2 包装 Completer） |

Phase 2 落地方式：采用 Prometheus SDK 暴露 `/metrics`（2026-12-03 决策，见 [stack.md](stack.md) §5）；指标清单不变，直方图桶按 SDK 配置。Phase 1 仍不实现 `/metrics`，只保留调用点或 TODO。

## 9. 现有代码修改点

| 位置 | 改动 |
|---|---|
| [internal/config/config.go](../../internal/config/config.go) | `Config` 增加 `Server`；`Default()` 填默认值；`Validate()` 增加 `validateServer`（§3 规则 1-6）；新增 `DefaultMaxInputBytes` 常量 |
| [internal/cli/cli.go](../../internal/cli/cli.go) | 内联装配改为 `app.BuildAgent(cfg, []string{cfg.Tools.AllowedRoot}, opts...)`；输入上限统一为 trim 后字节数，位置参数补检查（§6.1） |
| [internal/run/run.go](../../internal/run/run.go) | 追加 `State` 与 `Terminal()` |
| [config.example.json](../../config.example.json) | 增加 `server` 段（含 tenants 示例） |
| [README.md](../../README.md) | 服务启动与 API 摘要 |

不改：`internal/agent`、`internal/tool`、`internal/llm`、`cmd/agent/main.go`、`go.mod`（仍零依赖）。

依赖说明：PR #18（usage/duration）若尚未合入，`Record.Result` 先不含这两个字段，`runDTO.duration_ms` 用 `FinishedAt-StartedAt`；#18 合入后切换。

## 10. 错误映射

| 情形 | HTTP | code | retryable |
|---|---|---|---|
| input 为空 / JSON 非法 / 含 `tenant` 字段 | 400 | `INVALID_REQUEST` | false |
| HTTP body 超过 6×64 KiB + 8 KiB | 413 | `REQUEST_TOO_LARGE` | false |
| input 解码后 trim 字节数 > 64 KiB | 413 | `INPUT_TOO_LARGE` | false |
| 缺 Key / Key 错 | 401 | `UNAUTHENTICATED` | false |
| run 不存在或跨租户 | 404 | `RUN_NOT_FOUND` | false |
| 取消已终态 run | 409 | `RUN_TERMINAL` | false |
| 队列与并发都满 | 429 + Retry-After | `TOO_MANY_RUNS` | true |
| 运行失败 | 200 的 run 对象 `status=failed` | `LLM_ERROR`/`TIMEOUT`/`INVALID_RESPONSE`/`UPSTREAM_INVALID`/`AGENT_LIMIT` | 视 code |
| 运行超出 `max_history_chars` | 200 的 run 对象 `status=failed` | `CONTEXT_BUDGET`（与 `INPUT_TOO_LARGE` 区分） | false |
| panic | 500 | `INTERNAL` | false |

## 11. 并发与生命周期

- 准入：`sem`（并发）+ `queue`（排队）；两者都满才 429。
- 事件：每 run 环形缓冲 256，订阅者缓冲 64；慢订阅者被断开，客户端用 `Last-Event-ID` 重连补齐。
- `Record` 只通过拷贝对外；`Get/List` 在锁内复制。
- `Close`：置 draining（`/readyz` 立刻 503）→ 关队列 → 等运行至多 `shutdown_seconds` → 取消剩余 → 关闭订阅。

## 12. 测试与验收

- `runmgr`：状态迁移、准入、取消、事件 seq/重放、慢订阅者、Close 取消。
- `api`：202/400/401/403/404/409/429、`Last-Event-ID` 续传、SSE 帧格式、请求 ID。
- `auth`：模式矩阵（回环+无 Key → dev-local；非回环+无 Key → 启动失败；有 Key → tenant 仅来自映射）；请求体带 `tenant` 被拒；配置含 `local` 租户被拒。
- 输入限额：body 超限 413 且不解析、字段超限 413、运行预算终止归 `CONTEXT_BUDGET`、上游 400 归 `UPSTREAM_INVALID`；CLI 三入口（stdin/argv/HTTP）口径一致。
- `config`：tenants 校验、`local` 保留字、空 tenants 仅允许 dev-local。
- 端到端：httptest + mock LLM，创建 → SSE 收 step/tool/stop → 取终态。
- `-race` 下 100 并发 run；`make check` 全绿；无新增依赖。

## 13. PR 拆分

1. `config`（含 `DefaultMaxInputBytes`）+ `run.State` + `app.BuildAgent` 抽取 + CLI 输入口径统一（唯一行为变化：位置参数超长开始报错）；
2. `runmgr`（含单测）；
3. `api` + `obs`（含 httptest/SSE 测试）；
4. `cmd/server` + `config.example.json` + README（端到端）。

## 14. 已决事项（2026-12-03）

1. `local` 作为 `dev-local` 模式的保留标识，**不是租户**；注入条件、保留字与权限边界见 §4。
2. 输入上限拆三层、统一按 TrimSpace 后的 UTF-8 字节数计数；`DefaultMaxInputBytes = 64 << 10` 由 CLI 与 server 共用，见 §6.1。
