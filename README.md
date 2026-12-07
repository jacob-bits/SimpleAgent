# SimpleAgent

一个用 Go 实现的极简 ReAct Agent：通过可配置的轮次范围和终止条件控制执行，并使用只读 `read_file` 工具，基于文件内容回答问题。

- 语言：Go 1.26+ 可构建（下限以 `go.mod` 为准）；当前下限就是 Go 安全支持窗口内最旧的版本
- 依赖：标准库优先；外部依赖须先在清单登记并获确认，见 [docs/dependency_policy.md](docs/dependency_policy.md)
- LLM：OpenAI 兼容的 Chat Completions 接口，可按配置接入 DeepSeek
- 工具：内置只读 `read_file`
- 设计：见 [DESIGN.md](DESIGN.md) 和 [docs/](docs/)

## 快速开始

~~~bash
export OPENAI_API_KEY=...

go run ./cmd/agent \
  -config config.example.yaml \
  -verbose \
  "根据 examples/notes.txt，项目代号是什么？主要风险是什么？"
~~~

预期：

- stdout 输出最终答案。
- stderr 在 `-verbose` 时输出 step/tool/stop trace。
- 退出码 0。

也可以从 stdin 提供问题：

~~~bash
go run ./cmd/agent -config config.example.yaml < question.txt
~~~

使用本地 OpenAI 兼容服务时，修改 `config.example.yaml` 中的 `llm.base_url`、`llm.model` 或通过 flag 覆盖：

~~~bash
go run ./cmd/agent \
  -base-url http://127.0.0.1:8080/v1 \
  -model local-model \
  -allowed-root examples \
  "项目代号是什么？"
~~~

## 配置

配置文件是 YAML（`.json` 仍可读）；优先级：内置默认值 < 配置文件 < 显式 flag。完整示例见 [config.example.yaml](config.example.yaml)。API Key 只从以下位置读取：

1. `llm.api_key`（不推荐写入文件）
2. `llm.api_key_env` 指向的环境变量，默认 `OPENAI_API_KEY`

CLI 不提供 `-api-key`，不会打印 Key。Key 为空时允许启动，但会输出一次 warning；真实服务通常返回 401。

## CLI

~~~text
agent [flags] [question]
~~~

常用 flag：

| Flag | 说明 |
|---|---|
| `-config` | YAML 配置文件（JSON 兼容） |
| `-base-url` / `-model` | LLM 地址与模型 |
| `-temperature` / `-max-tokens` / `-llm-timeout` | LLM 参数 |
| `-reasoning-effort` | 推理强度；DeepSeek 可用 `none` 关闭 thinking |
| `-min-steps` / `-max-steps` | 最小/最大 ReAct 轮数 |
| `-max-repeated-actions` | 连续相同动作上限 |
| `-no-progress-threshold` / `-no-progress-min-chars` | 无进展检测 |
| `-max-history-chars` | 历史 UTF-8 字节预算 |
| `-timeout` | Agent 总超时（秒） |
| `-allowed-root` / `-max-file-bytes` | 文件工具边界 |
| `-verbose` | 输出结构化 trace 到 stderr |
| `-version` | 输出构建版本（版本号/commit/构建时间）后退出，退出码 0 |

问题来源：

1. 位置参数优先；拼接后超过 64 KiB 报 usage 错误。
2. 没有位置参数且 stdin 不是终端时，读取 stdin，trim 后最多 64 KiB。
3. 两者都没有时输出 usage 错误，退出 2。

完整 flag、退出码和 trace 格式见 [docs/cli.md](docs/cli.md)。

## HTTP 服务（Phase 1）

同一个配置文件的 `server` 段同时驱动 `cmd/server`：

~~~bash
go run ./cmd/server -config config.example.yaml
~~~

默认监听 `127.0.0.1:8080`，可用 `-addr` 覆盖。没有配置 API Key 时，服务只监听回环地址，以 **dev-local** 模式运行：注入保留租户 `local`，只放行 `tools.allowed_root`，并在启动日志里打一条 warning。此时 `server.tenants` 会被忽略。

对外提供服务需要显式配置租户根目录，再通过 `server.api_keys_env` 指向的环境变量提供 Key：

~~~yaml
server:
  addr: 0.0.0.0:8080
  tenants:
    acme:
      allowed_roots: ["/srv/acme/docs"]
~~~

~~~bash
export SIMPLEAGENT_API_KEYS="acme:secret"   # tenant:secret[,tenant:secret]
go run ./cmd/server -config config.yaml
~~~

一次调用的往返：

~~~bash
# 创建运行：202 + run id
curl -sS -H "Authorization: Bearer secret" -H "Content-Type: application/json" \
  -d '{"input":"根据 notes.txt，项目代号是什么？"}' http://127.0.0.1:8080/v1/runs

# 轮询终态（或取消）
curl -sS -H "Authorization: Bearer secret" http://127.0.0.1:8080/v1/runs/<id>
curl -sS -X POST -H "Authorization: Bearer secret" http://127.0.0.1:8080/v1/runs/<id>/cancel

# 事件流：支持 Last-Event-ID 断点续传
curl -sS -N -H "Authorization: Bearer secret" http://127.0.0.1:8080/v1/runs/<id>/events
~~~

dev-local 模式下去掉 `Authorization` 头即可。端点与字段形状见 [api/openapi.yaml](api/openapi.yaml)（由代码生成）；错误码的稳定取值仍以 [internal/api](internal/api/) 为准（规范暂未把它们做成机器 enum）。设计见 [docs/backend/phase1.md](docs/backend/phase1.md)，生成、验证与消费方式见 [docs/api.md](docs/api.md)。改动 API 后运行 `make api-spec` 更新规范，`make test` 会拒绝过期文件。退出码：`0` 干净退出、`1` 服务或停机失败、`2` flag/配置/启动失败。

三个不走 `/v1` 的端点：

| 端点 | 用途 |
|---|---|
| `GET /healthz` | 进程活着就返回 200，含当前认证模式 |
| `GET /readyz` | 500ms 内探不通 store 返回 503；停机排空期间返回 503 |
| `GET /metrics` | Prometheus 文本格式，与主 mux 同端口、**不鉴权** |

`/metrics` 由 `server.metrics_enabled` 控制（默认开；关闭时同时停止采集）。指标标签只有有界值（路由模式、状态码、关闭的枚举），不含租户或 run id。因为不鉴权，对外部署时把监听地址绑在回环或内网，不要把端口直接暴露到公网。

容器里可以用 `server -healthcheck -addr 127.0.0.1:8080` 探 `/readyz`：200 退出 0，其它/连不上退出 1；它不读配置、不需要 API Key。k8s 仍用 httpGet。

## 容器化运行

镜像发布在 GHCR（当前只有 `linux/amd64`）。部署物与依赖清单见 [docs/backend/deployment.md](docs/backend/deployment.md)。

~~~bash
cp deploy/env.example .env       # 填 SIMPLEAGENT_IMAGE、数据库密码与 API Key
docker compose up -d --wait
curl -fsS http://127.0.0.1:8080/readyz
docker compose down
~~~

compose 只消费镜像，不自带 `build:`；本地构建后用 `.env` 的 `SIMPLEAGENT_IMAGE` 指过去：

~~~bash
docker build --build-arg VERSION=dev -t ghcr.io/jacob-bits/simpleagent:dev .
~~~

Release 的 [image-digest.txt](https://github.com/jacob-bits/SimpleAgent/releases) 给出 digest，可在 `.env` 用 `@sha256:...` 固定镜像。

## 退出码

| 码 | 含义 |
|---:|---|
| 0 | 成功，或显示 help |
| 1 | 运行失败：LLM、解析、超时、取消、输出写入失败 |
| 2 | 用法或启动期失败：flag、空问题、配置、根目录、构造失败 |

`server -healthcheck` 成功（`/readyz` 200）为 0，未就绪或连不上为 1；flag 用法错误仍是 2。

## 开发

~~~bash
gofmt -l .
go vet ./...
go test ./...
go test -race ./...
go test ./internal/cli -cover
go build ./cmd/agent
go build ./cmd/server
~~~

当前测试包含：

- 配置、工具、read_file、LLM Adapter、Parser、Agent Loop 的单元测试；
- CLI 的 `httptest` 端到端测试：mock OpenAI + 临时文件，验证 `read_file` observation 和最终答案；
- 不依赖真实 LLM 或外网。

## 目录

~~~text
cmd/agent/          CLI 入口
cmd/server/         HTTP 服务入口
internal/agent/     ReAct Loop、Parser、Prompt、Observation、Trace
internal/api/       HTTP 路由、中间件、DTO、错误映射、SSE
internal/app/       CLI 与 server 共享的装配
internal/cli/       flag、配置覆盖、stdin、退出码、trace 格式化
internal/config/    YAML 加载、默认值与校验
internal/llm/       OpenAI 兼容客户端
internal/obs/       slog JSON 日志与 request/run id
internal/run/       run 标识、Principal、Spec、State
internal/runmgr/    准入、执行、事件扇出、取消、停机
internal/tool/      工具定义、Registry、Invoker
internal/tool/readfile/
docs/               详细设计
examples/           演示文本
~~~

## 已知限制

- 只支持只读工具；不做文件写入、Shell、浏览器访问。
- 不支持 token 级流式输出：HTTP 服务的 SSE 只转发步骤事件，不转发 token。
- 不支持断点恢复、上下文自动压缩；运行态全在内存，重启即丢失。
- 单步只支持一个工具调用。
- 历史预算按 UTF-8 字节计，不是精确 token 预算；token 用量只在 Agent 内累计，尚未通过 HTTP API 暴露。
- 工具超时依赖 context 协作，无法强杀忽略 context 的阻塞实现。
- 认证只有静态 Key 与 dev-local 两模式；审批与沙箱执行器仍只有注册期 fail-closed 门控。
- LLM 失败不自动重试；解析失败不自动修复。
- MCP 客户端目前只有设计文档（[MCP 客户端设计（v2）](docs/design-drafts/mcp.md)），尚未实现；当前版本仍只内置只读 `read_file`。

## 安全

漏洞上报走 GitHub 的私有通道（Security → Report a vulnerability），范围与响应预期见 [SECURITY.md](SECURITY.md)。

## 设计文档

- [总体设计](DESIGN.md)
- [后端化缺口分析](docs/backend/overview.md)
- [后端选型清单](docs/backend/stack.md)
- [后端化前置要求（基础建设检查）](docs/backend/readiness.md)
- [Phase 1 服务设计](docs/backend/phase1.md)
- [Phase 2 持久化与恢复](docs/backend/phase2.md)（已实施）
- [API 契约与消费](docs/api.md)
- [部署形态与容器化依赖清单](docs/backend/deployment.md)
- [Parser 详细设计](docs/parser.md)
- [LLM Adapter 详细设计](docs/llm_adapter.md)
- [工具定义设计](docs/tool_definition.md)
- [MCP 客户端设计（v2）](docs/design-drafts/mcp.md)（设计稿，未实现）
- [read_file 详细设计](docs/read_file.md)
- [Agent Loop 详细设计](docs/agent_loop.md)
- [CLI 详细设计](docs/cli.md)
- [依赖政策与清单](docs/dependency_policy.md)

## 贡献

分支命名、提交信息、本地门禁与评审流程见 [CONTRIBUTING.md](CONTRIBUTING.md)。提交 PR 前请先运行：

~~~bash
make check
~~~

提交方与接受方的完整约束见 [docs/pr-policy.md](docs/pr-policy.md)；维护者评审细节见 [docs/review.md](docs/review.md)。

## 许可证

[MIT](LICENSE)
