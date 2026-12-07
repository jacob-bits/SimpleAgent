# 后端选型清单

> 状态：决策已记录（2026-12-03；2026-12-04 更新 Phase 2 落地状态；未定项见正文）· 范围：高性能 / 高可用 / 持久化 / 可观测性
> 关系：[overview.md](overview.md) 负责缺口与路线图，[phase1.md](phase1.md) 负责单实例服务设计；模块版本、许可与登记状态以 [dependency_policy.md](../dependency_policy.md) 为准。本文件只回答“选什么、处于什么状态”，不复述版本与路线图细节。

## 0. 结论

- 已 `adopted` 的第三方组件：**6 个 Go 模块**（chi、viper、mapstructure、pgx、Prometheus SDK、`go.yaml.in/yaml/v3`）与 **3 个容器镜像**（golang、distroless/static、Postgres）；组件与版本的快照见 §10/§10.1，许可与登记状态见 [dependency_policy.md](../dependency_policy.md) §4。
- 已决策采用、待实施：**OpenTelemetry**（P1）、**OIDC**（Phase 3）。
- 当前不做/不引：**Redis**、**多副本**；缓存推迟到 P2，当前无候选。
- 已落地：标准库 HTTP/日志、进程内准入与限流、健康检查、优雅停机、运行态持久化（`internal/store`：memory / Postgres）、`/metrics`。

## 1. 决策记录（2026-12-03）

| # | 决策 | 阶段 | 状态 | 说明 |
|---|---|---|---|---|
| 1 | Postgres 单库，不加 Redis | Phase 2（沿用 overview） | 已实施（2026-12-04） | 驱动 pgx、schema 与迁移、`SKIP LOCKED` 队列、结算账本与保留期全部落地（[phase2.md](phase2.md) §15） |
| 2 | 指标采用 Prometheus SDK | Phase 2（沿用 phase1） | 已实施（2026-12-04） | `/metrics` 已上线，采集点见 [phase2.md](phase2.md) §15.8；取代原先“不引 SDK”的方案，指标清单不变 |
| 3 | 引入 OpenTelemetry | P1（沿用 overview） | 已定待实施 | span：run → step → llm/tool；exporter/采样待定 |
| 4 | 单实例是当前全部 | 当前 | 已定（范围） | 不做多副本/共享配额；未来重开需重新选型 |
| 5 | OIDC 在 Phase 3 实现 | Phase 3 | 已定待实施 | 2026-12-04 调整：Phase 2 先补持久化，静态 Key 与 dev-local 保留；OIDC 库待选 |
| 6 | 缓存：P2，无候选 | P2 | 未定（P2 再评估） | 当前不选 Redis/本地缓存 |
| 7 | 引入 chi 作为路由层 | Phase 2 前 | 已实施（2026-12-03） | 版本 `v5.5.0`（§10）；取代原先的「不引 Web 框架」：路由分组与中间件栈手写要覆盖同样多的边界 |
| 8 | 配置改为 YAML + viper | Phase 2 前 | 已实施（2026-12-04） | 取代 JSON + stdlib 解码；理由与边界见 [ADR-0007](../adr/0007-config-yaml-viper.md)，版本见 §10 |

## 2. 高性能

| 项 | 状态 | 选型 / 说明 |
|---|---|---|
| 运行时 | 已落地 | Go 1.26（可构建下限，见 [ADR-0006](../adr/0006-go-version-policy.md)）、单二进制、6 个直接模块依赖（§10） |
| HTTP 路由 | 已落地 | chi `v5.5.0`（决策 7、§10）：`/v1` 路由组统一挂鉴权，SSE 路由单独豁免超时；请求级中间件仍是自己的 `net/http` 实现 |
| 并发与背压 | 已落地 | 默认 4 worker、32 排队；满则 429，不无限堆积（[config.go](../../internal/config/config.go#L125)、[runmgr.go](../../internal/runmgr/runmgr.go#L141)） |
| 流式输出 | 已落地 | step 级 SSE；事件先落库再广播（`seq` 由 store 分配），订阅先挂 live 再按 `seq` 回放去重；订阅者缓冲 64，慢订阅断开（[phase1.md](phase1.md#L382)、[phase2.md](phase2.md) §15.7） |
| 工具限流/预算 | 已落地 | 按工具名 60 秒窗口；预算只预扣、不结算（[invoker.go](../../internal/tool/invoker.go#L80)） |
| LLM 客户端 | 已落地 | 单请求、context 超时、响应大小上限、不重试；默认 `http.Client` Transport（[client.go](../../internal/llm/client.go#L132)） |
| 任务队列 | 已落地 | Postgres `FOR UPDATE SKIP LOCKED`；不引 Redis（[phase2.md](phase2.md) §4） |
| 缓存 | 未定（P2） | 决策 6：P2 再评估，当前无候选；当前不选 Redis/本地缓存 |
| DB 连接池 | 已落地 | pgxpool；`store.postgres.max_conns` / `min_conns` / `connect_timeout_seconds` |
| benchmark/负载测试 | 未做 | 0 个 benchmark；负载/容量测试是 P2（[readiness.md](readiness.md#L63)） |

## 3. 高可用

| 项 | 状态 | 选型 / 说明 |
|---|---|---|
| 拓扑 | 已定（当前） | 单实例；无多副本、服务发现、负载均衡（决策 4） |
| 优雅停机 | 已落地 | signal → `/readyz` 503 → 停接入 → 排空（默认 15 秒）→ 取消剩余 → 强制关闭（[main.go](../../cmd/server/main.go#L172)） |
| 健康检查 | 已落地 | `/healthz` 返回 mode；`/readyz` 探活 store（500ms 预算，失败 503），draining 时同样 503（[handlers.go](../../internal/api/handlers.go#L113)） |
| 准入/背压 | 已落地 | 并发 + 队列双满才 429，并带 `Retry-After`（[dto.go](../../internal/api/dto.go#L116)、[phase1.md](phase1.md#L306)） |
| 超时/panic 隔离 | 已落地 | HTTP ReadHeader 10s / Read 30s / Idle 120s；非 SSE 请求 30s；Run 默认 120s；请求级 recover（[main.go](../../cmd/server/main.go#L127)） |
| 重试/熔断/降级 | 当前不做 | LLM v1 不重试；MCP 不自动重连；模型路由/降级是 P2（[llm_adapter.md](../llm_adapter.md#L392)） |
| 多副本/共享配额 | 当前不做 | 单实例是当前全部；未来做多副本需重新选型 |
| 幂等键 | 已落地 | `Idempotency-Key` 头 + 唯一约束：同 key 同请求返回原 run，不同请求 422（[phase2.md](phase2.md) §7、§15.2） |
| 认证/OIDC | 静态 Key 已落地；OIDC 顺延 Phase 3 | Phase 2 继续用静态 Key/dev-local；OIDC 库待选（决策 5） |
| 部署物 | 已落地（2026-12-07） | Dockerfile、compose、`-healthcheck` 探针、GHCR 镜像与 digest（[deployment.md](deployment.md)） |

## 4. 持久化

| 项 | 状态 | 选型 / 说明 |
|---|---|---|
| 运行态 | 已落地 | `runmgr` 只管执行；run 与事件由 `internal/store` 落库。memory 实现重启即丢，Postgres 实现重启可恢复（[phase2.md](phase2.md) §4–§6） |
| Postgres | 已落地 | 单库；自写迁移；事件与状态同事务（[phase2.md](phase2.md) §2） |
| 队列 | 已落地 | Postgres `FOR UPDATE SKIP LOCKED`；先不引 Redis（[phase2.md](phase2.md) §4） |
| 事件溯源 | 已落地 | `run_events` 只追加、`seq` 每 run 单调；`runs` 是物化状态；`Last-Event-ID` 回放（[phase2.md](phase2.md) §6、§15.7） |
| store 接口 | 已落地 | `internal/store`：memory + postgres，同一份契约测试两个实现 |
| 数据表 | 已落地（本阶段 5 张） | runs / run_events / tool_invocations / usage_ledger / idempotency_keys；messages、sessions、approvals、audit_log 留 Phase 3（[phase2.md](phase2.md) §14 决策 5） |
| 驱动/迁移工具 | 已落地 | pgx `v5.13.0` + 自写迁移（`embed` + `schema_migrations` + advisory lock） |
| Redis | 当前不引 | 决策 1：Postgres 单库，不加 Redis |
| 保留期/PII | 已落地 | `retention.days`（默认 30）清事件与正文、保留 run 头与账本；`410 RUN_EXPIRED`（[phase2.md](phase2.md) §9、§15.8） |

## 5. 可观测性

| 项 | 状态 | 选型 / 说明 |
|---|---|---|
| 日志 | 已落地 | `log/slog` JSON；request_id/tenant/run_id；不记 API Key、question/answer 正文（[obs.go](../../internal/obs/obs.go#L19)、[phase1.md](phase1.md#L332)） |
| 健康检查 | 已落地 | `/healthz`、`/readyz`；见高可用 |
| 调试 trace | 已落地（调试级） | `agent.Event` 按 200/256 rune 截断；CLI 写 stderr；不是审计、不持久（[trace.go](../../internal/agent/trace.go#L13)、[overview.md](overview.md#L39)） |
| 指标 | 已落地 | Prometheus SDK；`phase1.md` §8 的 9 项 + `store_errors_total`、`queue_oldest_seconds`；`/metrics` 与主 mux 同端口、不鉴权（[phase2.md](phase2.md) §8） |
| OpenTelemetry | 已定待实施（P1） | span：run → step → llm/tool；exporter/采样待定（决策 3） |
| pprof | 未定（P2） | 当前无（[overview.md](overview.md#L193)） |
| 审计日志 | 未实现（P1） | 要求与调试日志分离；`audit_log` 表只在设计里（[overview.md](overview.md#L192)） |
| 告警/看板 | 未做（Phase 4） | SLO、告警、看板（[overview.md](overview.md#L372)） |
| 日志聚合/错误上报 | 未定 | 当前无 Loki/ES/Sentry 等组件 |

## 6. 依赖登记状态

本文件记录的是**决策**，登记状态与理由以 [dependency_policy.md](../dependency_policy.md) §4 为准（`go.mod` 现有 6 个直接依赖）。已采纳组件的版本快照见 §10，容器镜像见 §10.1。

| 方向 | 决策 | 登记状态 | 提案待补 |
|---|---|---|---|
| Postgres | 单库（Phase 2） | 已登记 `adopted`（pgx v5.13.0） | 迁移自写：`embed` + `schema_migrations` + advisory lock |
| 指标 | Prometheus SDK（Phase 2） | 已登记 `adopted`（client_golang v1.25.0） | 直方图桶：耗时用 SDK 默认，步数自定义 `1..21` |
| 追踪 | OpenTelemetry（P1） | 未登记 | 模块组合/exporter、采样、资源属性 |
| 认证 | OIDC（Phase 2） | 未登记 | OIDC 库、claims/scope 映射 |
| 缓存 | P2 无候选 | — | 候选与场景 |
| Redis | 当前不引 | — | 若未来需要共享限流/缓存再评估 |
| HTTP 路由 | chi `v5.5.0`（决策 7） | 已登记 `adopted` | 零传递依赖、MIT；后续升级按依赖政策 §3.5 |
| 配置 | YAML + viper `v1.21.0`（决策 8） | 已登记 `adopted` | 17 个直接 require（多数测试用）；上游发布停在 2025-09，按例外条款记录理由 |
| OpenAPI YAML | `go.yaml.in/yaml/v3` | 已登记 `adopted` | 零传递依赖、纯 Go；只用于生成 `api/openapi.yaml` |
| 容器镜像 | golang、distroless/static、postgres（17） | 已登记 `adopted`（2026-12-07） | 版本与 digest 见 §10.1；部署约定见 [deployment.md](deployment.md) §5 |

## 7. 与现有文档的关系

- [phase1.md](phase1.md#L348) §8 的指标落地方式已由决策 2 改为 Prometheus SDK；Phase 1 仍不实现 `/metrics`，Phase 2 暴露 `/metrics`。
- [overview.md](overview.md#L377) §8 的存储/依赖决策已标记为“已定”，细节指向本文件。
- [dependency_policy.md](../dependency_policy.md) §4.4 只记录“已决策采用、提案待登记”；实际版本与许可以该文件 §4.1 为准。
- [readiness.md](readiness.md) §3 的“当前不建议补”是 2026-12-03 的阶段性建议，不构成对 P1 的否决；部署物已在 2026-12-07 落地。
- 组件版本只记在本文件 §10/§10.1；`dependency_policy` 负责登记状态与理由，不再重复版本，避免两处漂移。

## 8. 验证

```bash
git diff --check
grep -rn "不引 Prometheus SDK" docs/backend/phase1.md   # 期望无输出
go list -m -f '{{if and (not .Main) (not .Indirect)}}{{.Path}}{{end}}' all   # 每个直接依赖都应在 dependency_policy 找到 adopted 行
```

文档链接：README / overview / phase1 / dependency_policy 均应指向本文件。

## 9. 维护

- 决策变化：先改 §1，再同步 §2–§5 与相关文档指针；不把新决策只写进聊天或 PR 描述。
- 组件真正引入：在 `dependency_policy` 把状态改为 `adopted`，并更新本文件 §6 与 §10/§10.1。
- 版本只写在 §10，别处不复述；许可证、依赖树与构建影响仍记在 `dependency_policy` 的提案里。

## 10. 第三方组件与版本

已采纳组件的版本快照。`go.mod`、CI workflow 与文档里的版本以这里为准；新增或升级先按 [dependency_policy.md](../dependency_policy.md) §3 登记，落地时同一 PR 改本表。

| 组件 | 版本 | 类别 | 用途 | 状态 |
|---|---|---|---|---|
| Go 工具链 | `1.26` | 语言 | `go.mod` 下限；策略见 [ADR-0006](../adr/0006-go-version-policy.md) | 已生效 |
| `github.com/go-chi/chi/v5` | `v5.5.0` | 模块 | HTTP 路由与中间件（决策 7） | 已生效 |
| `github.com/spf13/viper` | `v1.21.0` | 模块 | 配置文件读取、格式识别与层级合并（决策 8） | 已生效 |
| `github.com/go-viper/mapstructure/v2` | `v2.4.0` | 模块（viper 解码器） | 结构体解码与未知键检查；关闭弱类型输入 | 已生效 |
| `github.com/jackc/pgx/v5` | `v5.13.0` | 模块 | Postgres 驱动、连接池、事务（`store/postgres`） | 已生效 |
| `github.com/prometheus/client_golang` | `v1.25.0` | 模块 | 指标注册表与 Prometheus 文本导出（`internal/metrics`、`/metrics`） | 已生效 |
| `go.yaml.in/yaml/v3` | `v3.0.5` | 模块 | OpenAPI YAML 编码（`internal/api`、`api/openapi.yaml`） | 已生效 |
| `golang.org/x/vuln/cmd/govulncheck` | `v1.10.0` | CI 工具 | 依赖与标准库漏洞扫描 | 已生效 |
| `golangci-lint` | `v2.15.0` | 开发/CI 工具 | 静态检查 | 已生效 |
| `actions/checkout` | `v7` | CI Action | 检出代码 | 已生效 |
| `actions/setup-go` | `v7` | CI Action | 安装 Go（版本读 `go.mod`） | 已生效 |
| `golangci/golangci-lint-action` | `v9` | CI Action | 运行 golangci-lint | 已生效 |

当前 `go.mod` 的直接依赖是 chi、viper、mapstructure、pgx、Prometheus SDK 与 `go.yaml.in/yaml/v3`。CI 会核对 `go.mod` 里每个模块都能在 [dependency_policy.md](../dependency_policy.md) §4 找到登记。

### 10.1 容器镜像

镜像固定到 digest；升级按 [dependency_policy.md](../dependency_policy.md) §3.5 处理，并在同一 PR 更新本表与 Dockerfile / compose。`golang` builder 与发布归档都固定在 1.26.11（与 `go.mod` 下限同 minor）；升级时同一 PR 改本表、Dockerfile 与 [release.yml](../../.github/workflows/release.yml)，不抬 `go.mod` 下限。

| 镜像 | 版本 / digest | 类别 | 用途 | 状态 |
|---|---|---|---|---|
| `golang` | `1.26.11@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62` | 容器镜像（构建） | 编译静态二进制 | 已生效 |
| `gcr.io/distroless/static-debian12` | `nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab` | 容器镜像（运行） | 只读根、非 root、CA 证书 | 已生效 |
| `postgres` | `17-alpine@sha256:f9cf3e1f0066f0eb0c48707d864f0ac5941e9ff454a072077d97a4d278d07d73` | 容器镜像（数据） | 队列、事件、账本、幂等键 | 已生效 |
