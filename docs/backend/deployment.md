# 部署形态与容器化依赖清单

> 状态：清单（2026-12-05）· 范围：需要以容器运行的组件，以及明确不引入的组件
> 上游：[stack.md](stack.md) §1 决策与 §3 部署物、[overview.md](overview.md) §7 Phase 3；版本以 [stack.md](stack.md) §10 为准
> 关系：本文只回答"跑哪些进程、各自要什么"，不重复选型理由（理由见 stack.md 与 [dependency_policy.md](../dependency_policy.md)）。

## 0. 结论

- **现在必须容器化的只有两个**：`simpleagent` 服务本身与 **Postgres**。
- **按需**（生产边界与可观测）：反向代理、Prometheus；OpenTelemetry Collector 等采纳 OTel 后再说。
- **Phase 3 之后才可能出现**：容器沙箱运行时、MCP server、对象存储。
- **明确不引**：Redis、消息队列、Elasticsearch/Loki、Vault、自建模型推理（决策见 §4）。

| 组件 | 必需性 | 代码 / 配置依据 | 镜像建议 | 持久化 | 健康检查 |
|---|---|---|---|---|---|
| `simpleagent` 服务 | **必需**（自建镜像） | [cmd/server](../../cmd/server/main.go) | 多阶段构建 → `distroless/static` 或 `scratch` + ca-certificates；tag 固定版本 | 无 | liveness `/healthz`，readiness `/readyz` |
| Postgres | **必需** | `store.postgres`（[config.example.yaml](../../config.example.yaml)） | 官方 `postgres`；版本口径见 §6 | `PGDATA` 卷 + 备份 | `pg_isready` |
| 反向代理 / TLS | 按需（对外必配） | `/metrics` 不鉴权；SSE 需要关闭缓冲 | nginx / traefik / caddy | 证书与配置 | 自身的 `/-/ping` 或 `nginx -t` 起检 |
| Prometheus | 按需 | `/metrics` 的消费者 | 官方 `prom/prometheus` | 时序库卷 | `/-/healthy` |
| OTel Collector | 未来（P1） | [stack.md](stack.md) 决策 3，尚未实施 | 官方 `otel/opentelemetry-collector` | 无 | `:13133` health_check |
| 容器沙箱运行时 | 未来（Phase 3 若选 container executor） | [overview.md](overview.md) §7 Phase 3 | 根机安装 rootless podman 或独立 runner；**不要**把 `docker.sock` 挂给应用 | 无 | 运行时自身 |
| MCP server | 未来（Phase 3B） | [design-drafts/mcp.md](../design-drafts/mcp.md) | 每个 server 一个镜像/进程 | 按 server | 按 server |
| 对象存储（S3/MinIO） | 当前不需要 | 事件与正文都在 Postgres；仅在将来有附件/大产物时 | — | — | — |

## 1. 必需组件

### 1.1 `simpleagent` 服务

- **构建产物**：`make dist` 已用 `CGO_ENABLED=0 -trimpath` 与 ldflags 产出静态二进制，镜像里不需要工具链；版本号由 tag 注入，`-version` 可查。
- **根文件系统可以只读**：迁移内嵌（`//go:embed`），配置与 `tools.allowed_root` 挂载，日志只写 stdout。
- **监听地址**：默认 `127.0.0.1:8080`（[config.go](../../internal/config/config.go)），容器内需改成 `0.0.0.0:8080`（`server.addr` 或 `-addr`），否则端口映射不通。
- **探针**：liveness 用 `/healthz`（进程活着即 200）；readiness 用 `/readyz`（500ms 内 Ping 不通 Postgres 返回 503，排空期间同样 503）。`start_period` 要覆盖迁移时间。
- **停机**：收到 `SIGTERM` 后先让 `/readyz` 转 503、停止 Claim、排空在跑的 run，最多 `server.shutdown_seconds`（默认 15s）。容器的 `stop_grace_period` 必须 ≥ 这个值，否则排空被打断、run 只能等下一次启动的 reaper 标 `interrupted`。
- **环境变量**：`SIMPLEAGENT_API_KEYS`（静态 Key）、`SIMPLEAGENT_DATABASE_URL` 或 `SIMPLEAGENT_DB_PASSWORD`；配置里只存变量名，不存明文。
- **资源**：上限由 `server.max_concurrent_runs` × `run_timeout_seconds` 决定；内存要按并发留余量，Go 1.26 会读 cgroup 限制设置 `GOMAXPROCS`。
- **安全基线**：非 root、只读根、`cap_drop: ALL`、`no-new-privileges`、资源限制（见 §5）。

### 1.2 Postgres

- **唯一有状态依赖**：队列（`SKIP LOCKED`）、事件、账本、幂等键、保留期都在库里。
- **迁移**：应用启动时执行 `Migrate`，`pg_advisory_lock` 串行化，多副本安全；镜像与库无需额外的迁移容器。
- **账号**：应用账号需要建表权限（迁移）与日常 DML，不要用超级用户；`store.postgres.max_conns` 要与库的 `max_connections` 和容器内存一起算。
- **保留期**：清理在应用侧的 sweeper（`retention.days`），不需要 `pg_cron`；账本不清理，run 头保留。
- **备份**：至少每日基础备份 + WAL 归档；`usage_ledger` 与 `idempotency_keys` 不能靠重建恢复。

## 2. 按需：生产边界与可观测

### 2.1 反向代理 / TLS 终止

- `/metrics` **不鉴权**，必须由边界决定谁能访问；应用侧不做访问控制。
- SSE（`/v1/runs/{id}/events`）：关闭代理缓冲（nginx `proxy_buffering off`），`proxy_read_timeout` 至少覆盖 `run_timeout_seconds` 加余量，否则长流会被代理截断。
- 请求体上限：代理的上限要与应用内部 `maxBodyBytes` 对齐，否则错误码会从 `413 REQUEST_TOO_LARGE` 变成代理的 413。

### 2.2 Prometheus

- 抓取 `/metrics`；同样受 §2.1 的边界约束。
- 指标标签只有有界值（路由模式、状态码、关闭的枚举），不含租户或 run id，基数可控。
- 应用不依赖 Prometheus 启动；scrape 失败不影响服务。

### 2.3 OpenTelemetry Collector

- 仅在采纳 [stack.md](stack.md) 决策 3（OTel）之后需要；当前没有埋点，**现在不要加**。

## 3. Phase 3 之后才出现的组件

| 组件 | 触发条件 | 部署要点 |
|---|---|---|
| 容器沙箱运行时 | Phase 3 的 Executor 选了 `container`（当前设计建议先只做 `subprocess`） | 把 `docker.sock` 挂进应用等于给它 root；用 rootless podman 或独立 runner，通过受限 API 提交任务 |
| MCP server | Phase 3B 实现 MCP 客户端后 | stdio 传输需与 agent 同 Pod/sidecar；HTTP 传输可独立部署，按 server 做网络与凭据隔离 |
| 对象存储 | 只有引入附件或大产物持久化时 | 当前事件与正文都在 Postgres，不需要 |

## 4. 明确不引（已有决策）

| 组件 | 为什么不引 | 决策出处 |
|---|---|---|
| Redis | 队列用 Postgres `FOR UPDATE SKIP LOCKED`，单库；缓存推迟到 P2 且当前无候选 | [stack.md](stack.md) §1 决策 1、6 |
| Kafka / NATS 等消息队列 | 入队与状态迁移在同一个事务里，没有跨服务事件流 | [stack.md](stack.md) §1 决策 1 |
| Elasticsearch / Loki | 日志是 stdout 的 slog JSON，由平台采集，不落盘 | [phase1.md](phase1.md) §8 |
| Vault | 密钥只从环境变量读，配置里只有变量名 | [ADR-0003](../adr/0003-api-key-not-on-command-line.md) |
| 自建模型推理 | LLM 是外部 SaaS，BaseURL 可配 | [stack.md](stack.md) §1 |

## 5. 容器化约定

- **镜像 tag 固定版本，不用 `latest`**；镜像与外部 Action 一样属于外部依赖，按 [dependency_policy.md](../dependency_policy.md) §3 登记版本与来源。
- **运行身份**：非 root、只读根文件系统、`cap_drop: ALL`、`no-new-privileges`、显式资源限制。
- **日志**：只写 stdout/stderr（slog JSON），不写容器文件系统；不记录正文与密钥（见 [phase1.md](phase1.md) §8）。
- **迁移**：随应用启动执行，向前兼容（expand → migrate → contract），回滚靠向前滚动发布，不在容器里跑 downgrade。
- **探针**：liveness `/healthz`、readiness `/readyz`；`start_period` 覆盖迁移与冷启动。
- **停机**：`stop_grace_period` ≥ `server.shutdown_seconds`。

## 6. 待定口径

1. **Postgres 版本**：CI 的 Integration job 用 `postgres:17-alpine`，本地联调用过 18.6。schema 只用基础 DDL，两版都能跑。建议统一到 18（`ci.yml` 改一行），否则要在文档里写明"17 是验证下限"。
2. **镜像仓库与命名**：未定（GHCR 还是其它）。
3. **部署产物本身**：`Dockerfile`、`compose.yaml`、探针示例仍未提交，属于 [stack.md](stack.md) §3 的 P1「部署物」缺口；本清单是它的输入，不是它的替代。

## 7. 最小部署清单

```
必需：
  simpleagent-server            # 自建镜像：只读根、非 root、cap_drop ALL
  postgres                      # PGDATA 卷、pg_isready 探针
按需：
  traefik / caddy               # TLS、/metrics 边界、SSE 关闭缓冲
  prometheus                    # 抓 /metrics
```

## 8. 验证

```bash
# 1. 起库并迁移（应用启动时自动迁移）
# 2. 就绪探测
curl -fsS http://127.0.0.1:8080/readyz          # 200 {"status":"ready"}
# 3. 杀库后探测与错误映射
curl -fsS http://127.0.0.1:8080/readyz          # 503 {"status":"unavailable"}
curl -sS -X POST -H "Authorization: Bearer $KEY" -d '{"input":"x"}' \
  http://127.0.0.1:8080/v1/runs                 # 503 STORE_UNAVAILABLE（retryable）
# 4. 指标
curl -sS http://127.0.0.1:8080/metrics | grep '^simpleagent_' | head
# 5. 停机语义
docker stop -t 20 <container>                   # /readyz 先 503、排空、退出 0
```
