# 部署形态与容器化依赖清单

> 状态：清单 + 已落地（2026-12-05 清单；2026-12-07 容器化落地）· 范围：需要以容器运行的组件，以及明确不引入的组件
> 上游：[stack.md](stack.md) §1 决策与 §3 部署物、[overview.md](overview.md) §7 Phase 3；版本以 [stack.md](stack.md) §10 为准
> 关系：本文只回答"跑哪些进程、各自要什么"，不重复选型理由（理由见 stack.md 与 [dependency_policy.md](../dependency_policy.md)）。部署物见根目录 [Dockerfile](../../Dockerfile)、[compose.yaml](../../compose.yaml) 与 [deploy/](../../deploy/)。

## 0. 结论

- **现在必须容器化的只有两个**：`simpleagent` 服务本身与 **Postgres**；两者已在同一份 compose 里落地，`simpleagent` 镜像为 `linux/amd64`。
- **按需**（生产边界与可观测）：反向代理、Prometheus；OpenTelemetry Collector 等采纳 OTel 后再说。
- **Phase 3 之后才可能出现**：容器沙箱运行时、MCP server、对象存储。
- **明确不引**：Redis、消息队列、Elasticsearch/Loki、Vault、自建模型推理（决策见 §4）。

| 组件 | 必需性 | 代码 / 配置依据 | 镜像 | 持久化 | 健康检查 |
|---|---|---|---|---|---|
| `simpleagent` 服务 | **必需**（自建镜像） | [cmd/server](../../cmd/server/main.go)、[Dockerfile](../../Dockerfile) | `ghcr.io/jacob-bits/simpleagent:vX.Y.Z`，多阶段 → distroless/static（digest 见 stack §10.1） | 无 | liveness `/healthz`，readiness `/readyz`；compose 用 `-healthcheck` |
| Postgres | **必需** | `store.postgres`（[deploy/config.yaml](../../deploy/config.yaml)） | 官方 `postgres:17-alpine` | `PGDATA` 卷 + 备份 | `pg_isready` |
| 反向代理 / TLS | 按需（对外必配） | `/metrics` 不鉴权；SSE 需要关闭缓冲 | nginx / traefik / caddy | 证书与配置 | 自身的 `/-/ping` 或 `nginx -t` 起检 |
| Prometheus | 按需 | `/metrics` 的消费者 | 官方 `prom/prometheus` | 时序库卷 | `/-/healthy` |
| OTel Collector | 未来（P1） | [stack.md](stack.md) 决策 3，尚未实施 | 官方 `otel/opentelemetry-collector` | 无 | `:13133` health_check |
| 容器沙箱运行时 | 未来（Phase 3 若选 container executor） | [overview.md](overview.md) §7 Phase 3 | 根机安装 rootless podman 或独立 runner；**不要**把 `docker.sock` 挂给应用 | 无 | 运行时自身 |
| MCP server | 未来（Phase 3B） | [design-drafts/mcp.md](../design-drafts/mcp.md) | 每个 server 一个镜像/进程 | 按 server | 按 server |
| 对象存储（S3/MinIO） | 当前不需要 | 事件与正文都在 Postgres；仅在将来有附件/大产物时 | — | — | — |

## 1. 必需组件

### 1.1 `simpleagent` 服务

- **构建产物**：`make dist` 与 [Dockerfile](../../Dockerfile) 都用 `CGO_ENABLED=0 -trimpath` 与 ldflags 产出静态二进制，镜像里不需要工具链；Dockerfile 的 builder 固定 `golang:1.26.11`（与 `go.mod` 下限同 minor）。版本号由 tag 注入，`-version` 可查。
- **根文件系统可以只读**：迁移内嵌（`//go:embed`），配置与 `tools.allowed_root` 挂载，日志只写 stderr（slog JSON；[main.go](../../cmd/server/main.go#L91)）。
- **监听地址**：默认 `127.0.0.1:8080`（[config.go](../../internal/config/config.go)），镜像入口固定传 `-addr 0.0.0.0:8080`；否则端口映射不通。非回环地址会强制 key 模式，所以 compose 必须同时提供 `server.tenants` 与 `tenant:secret`。
- **探针**：liveness 用 `/healthz`（进程活着即 200）；readiness 用 `/readyz`（500ms 内 Ping 不通 Postgres 返回 503，排空期间同样 503）。容器内可执行 `/server -healthcheck -addr 127.0.0.1:8080`：200 退出 0，其它/连不上退出 1，不读配置。k8s 用 httpGet，不需要这个 flag。`start_period` 要覆盖迁移时间。
- **停机**：收到 `SIGTERM` 后先让 `/readyz` 转 503、停止 Claim、排空在跑的 run，最多 `server.shutdown_seconds`（默认 15s）。容器的 `stop_grace_period` 必须 ≥ 这个值；compose 取 20s。
- **环境变量**：`SIMPLEAGENT_API_KEYS`（`tenant:secret[,tenant:secret]`，格式见 [README](../../README.md#L105)），以及配置里 `dsn_env` / `password_env` 指向的变量（[deploy/config.yaml](../../deploy/config.yaml) 用 `POSTGRES_PASSWORD`）。配置里只存变量名，不存明文；compose 的模板见 [deploy/env.example](../../deploy/env.example)。
- **资源**：上限由 `server.max_concurrent_runs` × `run_timeout_seconds` 决定；内存要按并发留余量，Go 1.26 会读 cgroup 限制设置 `GOMAXPROCS`。compose 的 `mem_limit`/`cpus` 是暂定值，等 P2 benchmark 后再校准。
- **安全基线**：非 root、只读根、`cap_drop: ALL`、`no-new-privileges`、资源限制（见 §5）；[compose.yaml](../../compose.yaml) 对 `simpleagent` 全部启用。Postgres 官方镜像需要保留自身启动时的权限切换，未 `cap_drop`。

### 1.2 Postgres

- **版本**：`17-alpine`（CI 的 Integration job 验证的就是这一版）；镜像按 digest 固定，见 [stack.md](stack.md) §10.1。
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
| Elasticsearch / Loki | 日志是 stderr 的 slog JSON，由平台采集，不落盘 | [phase1.md](phase1.md) §8 |
| Vault | 密钥只从环境变量读，配置里只有变量名 | [ADR-0003](../adr/0003-api-key-not-on-command-line.md) |
| 自建模型推理 | LLM 是外部 SaaS，BaseURL 可配 | [stack.md](stack.md) §1 |

## 5. 容器化约定

- **镜像 tag 固定版本，不用 `latest`；部署时优先用 digest**。GHCR 上的 `ghcr.io/jacob-bits/simpleagent` 只推 `vX.Y.Z`，其 digest 随 Release 的 `image-digest.txt` 发布；镜像与外部 Action 一样属于外部依赖，按 [dependency_policy.md](../dependency_policy.md) §3 登记，基础镜像与 Postgres 的版本/digest 记在 [stack.md](stack.md) §10.1。
- **镜像平台**：当前只发布 `linux/amd64`（builder 用 `golang:1.26.11`，固定 `GOOS=linux GOARCH=amd64`）；arm64 需要另做多架构构建，不在本轮。
- **运行身份**：非 root、只读根文件系统、`cap_drop: ALL`、`no-new-privileges`、显式资源限制。
- **日志**：只写 stdout/stderr（slog JSON），不写容器文件系统；不记录正文与密钥（见 [phase1.md](phase1.md) §8）。
- **迁移**：随应用启动执行，向前兼容（expand → migrate → contract），回滚靠向前滚动发布，不在容器里跑 downgrade。
- **探针**：liveness `/healthz`、readiness `/readyz`；compose 用 `-healthcheck` 执行 readiness，`start_period` 覆盖迁移与冷启动。
- **停机**：`stop_grace_period` ≥ `server.shutdown_seconds`（compose 取 20s）。

## 6. 已定口径与运维注意

1. **Postgres 版本**：固定 `17-alpine`；CI 的 Integration job 已用这一版，17 是验证口径。不再保留「本地 18.6」的说法。
2. **镜像仓库与命名**：`ghcr.io/jacob-bits/simpleagent`，public；tag 为 `vX.Y.Z`，不推 `latest`。digest 写入 Release 资产 `image-digest.txt`，部署时可用 `@sha256:...` 固定。首次 push 创建的包可能仍是 private；workflow 会做匿名拉取检查并告警，需要时在包设置里改一次 Public。
3. **部署产物**：根目录 [Dockerfile](../../Dockerfile)、[compose.yaml](../../compose.yaml)、[deploy/config.yaml](../../deploy/config.yaml)、[deploy/env.example](../../deploy/env.example) 与 `cmd/server` 的 `-healthcheck` 已落地；[stack.md](stack.md) §3 的 P1「部署物」缺口关闭。镜像只构建 `linux/amd64`，builder 与发布归档都固定 Go 1.26.11（与 `go.mod` 下限同 minor）；升级要同时改 Dockerfile 与 [release.yml](../../.github/workflows/release.yml)。
4. **密钥与配置**：compose 不内置 `build:`，只消费 GHCR 镜像；`.env` 被忽略，`deploy/config.yaml` 只存变量名。Postgres 密码同时供数据库与应用的 `password_env` 使用，改动密码后需要重建 `pgdata` 或手工改库。`deploy/config.yaml` 与挂载的 `./data` 都要允许容器用户（distroless `nonroot`，UID 65532）读取；仓库里的配置文件是 644，目录默认 755 即可。

## 7. 最小部署清单

```
必需：
  simpleagent-server            # GHCR 镜像：只读根、非 root、cap_drop ALL
  postgres                      # postgres:17-alpine、PGDATA 卷、pg_isready 探针
按需：
  traefik / caddy               # TLS、/metrics 边界、SSE 关闭缓冲
  prometheus                    # 抓 /metrics
```

~~~bash
cp deploy/env.example .env       # 填 SIMPLEAGENT_IMAGE / 密码 / Key
docker compose up -d --wait
~~~

## 8. 验证

~~~bash
# 1. 起库并迁移（应用启动时自动迁移）；--wait 等两个 healthcheck 变 healthy
cp deploy/env.example .env       # 仅首次，按需改值
docker compose up -d --wait
KEY=change-me                    # demo 租户的 secret，与 .env 保持一致

# 2. 就绪探测与容器内探针
curl -fsS http://127.0.0.1:8080/readyz          # 200 {"status":"ready"}
docker compose exec server /server -healthcheck -addr 127.0.0.1:8080
echo $?                                          # 0

# 3. 杀库后探测与错误映射
docker compose stop postgres
curl -fsS http://127.0.0.1:8080/readyz          # 503 {"status":"unavailable"}
docker compose exec server /server -healthcheck -addr 127.0.0.1:8080
echo $?                                          # 1
curl -sS -X POST -H "Authorization: Bearer $KEY" -d '{"input":"x"}' \
  http://127.0.0.1:8080/v1/runs                 # 503 STORE_UNAVAILABLE（retryable）
docker compose start postgres

# 4. 指标
curl -sS http://127.0.0.1:8080/metrics | grep '^simpleagent_' | head

# 5. 停机语义：/readyz 先 503、排空、退出 0
server_id="$(docker compose ps -q server)"
docker compose stop -t 20 server
docker inspect -f '{{.State.ExitCode}}' "$server_id"   # 0
docker compose down
~~~
