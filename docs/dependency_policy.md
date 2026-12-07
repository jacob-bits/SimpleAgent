# 依赖政策与清单

> 依赖取舍的唯一正文：原则、判断标准、登记流程、当前清单。其他文档只指向这里，不复述规则。

## 1. 原则

标准库优先；"零依赖"曾经是事实，现在只是取舍的结果——每引入一个依赖都要走 §3 的登记。两条成本放在一起比：

- **自研**：实现 + 测试 + 安全审查 + 长期跟随上游。小轮子便宜；SQLite、YAML、可观测性这类轮子自研几乎必然出错，且维护期比一次实现长得多。
- **引入**：依赖树、许可、供应链、跨平台构建、升级迁移。

"避免重复造轮子"和"避免不必要依赖"是同一条成本线的两端。每次引入当场权衡，不用一条全局禁令替未来做决定。

## 2. 判断标准

倾向标准库 / 自研：

- 标准库已有等价能力，差异只是 API 手感（`flag` 对比 cobra、`net/http` 对比 Web 框架、`encoding/json` 对比第三方 JSON）。这一条在配置栈上已被显式推翻：见 [ADR-0007](adr/0007-config-yaml-viper.md)。
- 需要的是一小段逻辑：重试、退避、字符串处理、简单 CLI 解析。
- 自研规模小且测试边界清晰：几百行以内，能写表驱动和 fuzz。
- 引入会显著扩大依赖树、要求 cgo，或让 `make cross` 的交叉编译失效。
- 候选只是标准库能力的薄包装。

倾向引入：

- 标准库完全没有，且规格复杂到自研会错：SQLite 文件格式、YAML/TOML、protobuf、JSON-RPC、终端 UI。
- 兼容性是外部事实：供应商协议、OpenTelemetry 语义约定、数据库线协议。
- 需要平台特定实现且我们无法长期维护：syscall、Windows 权限、文件系统边界（FIFO/epoll）。
- 领域已有事实标准，自研版本会被审计者质疑：密码学原语、JWT 校验、数据库驱动。
- 上游活跃，且我们只消费窄接口——能用接口隔离，替换成本可控。

硬门槛，任一不满足不引入：

| 门槛 | 要求 |
| --- | --- |
| 许可 | MIT / Apache-2.0 / BSD 类；copyleft 或未知许可需维护者单独确认 |
| 维护 | 近 12 个月有发布或提交（长期稳定但不再更新的库需在清单里说明理由）；`govulncheck` 扫不出未修复的高危漏洞 |
| 依赖树 | 优先零传递依赖；不引入自带运行时（goroutine 池、全局日志、生命周期管理）的库 |
| 构建 | 默认不要求 cgo 或额外工具链；确需时在清单里给出跨平台方案 |
| 版本 | 固定到具体版本（`go get pkg@vX.Y.Z`），`go.mod` 里不放浮动版本 |

## 3. 流程：先登记，后引入

1. **提案**：在 §4 清单加一行，状态 `proposed`。必须写清：替我们造哪个轮子、为什么标准库和自研不够、依赖树与许可、构建影响、否决的替代方案。
2. **报告并等待确认**：清单本身就是给维护者的报告。**维护者确认前，不写 `go.mod`、不进代码。** 只提交清单行的 PR 是合法的提案形态。
3. **落地**：状态改 `adopted`，同一 PR 更新 `go.mod` / `go.sum`、本清单的状态列与 [backend/stack.md](backend/stack.md) §10 的版本快照；提交信息写动机，不复述 diff。
4. **移除**：状态改 `removed`，保留整行和理由，不删历史——后来的人需要知道为什么拿掉。
5. **升级**：改清单里的版本列；跨主版本或改变依赖树时按新提案处理。
6. **门禁**：`go.mod` 的每个 `require` 都必须能在清单里找到 `adopted` 行；未登记的依赖不允许合并。

## 4. 清单

### 4.1 模块依赖

当前 `go.mod` 有六个直接模块依赖：chi（零传递依赖）、viper（配置）、mapstructure（viper 的解码器类型）、pgx（Postgres 驱动）、Prometheus SDK（`/metrics`）与 `go.yaml.in/yaml/v3`（OpenAPI YAML 输出）；下表另有 MCP SDK 一项提案。

| 模块 | 状态 | 替我们造的轮子 | 否决的替代方案 |
| --- | --- | --- | --- |
| `github.com/go-chi/chi/v5` | `adopted`（2026-12-03 引入，替换 Phase 1 的 ServeMux 路由） | 路由分组、`Mount`、中间件栈、URL 参数；手写要覆盖同样多的边界 | `net/http` ServeMux（中间件逐路由包一层、分组靠前缀拼接）；gin/echo（依赖树与框架耦合更重） |
| `github.com/spf13/viper` | `adopted`（2026-12-04 引入，配置栈迁移，见 [ADR-0007](adr/0007-config-yaml-viper.md)） | YAML/JSON 读取、格式识别、默认值与文件合并、严格解码 | 只引 `gopkg.in/yaml.v3` 自写合并（首选回退）；koanf（生态较小）；继续用 stdlib JSON（无注释、每加一段手写解码） |
| `github.com/go-viper/mapstructure/v2` | `adopted`（viper 的解码器；直接引用它的 `DecoderConfig` 才能关闭弱类型输入） | 结构体解码与未知键检查 | 不直接引用、改用 viper 默认的弱类型输入（`"4"` 会被静默接收） |
| `github.com/jackc/pgx/v5` | `adopted`（2026-12-04 引入，Postgres store 的驱动） | 连接池、参数化查询、事务与行锁、`jsonb` 读写 | `lib/pq`（零依赖，但没有连接池、没有 `LISTEN/NOTIFY`、没有 batch）；`database/sql` + 手写连接池与重试（重复造轮子） |
| `github.com/prometheus/client_golang` | `adopted`（2026-12-04 引入，Phase 2 第 4 步的 `/metrics`） | 指标注册表、一致性检查、Prometheus 文本格式与 `promhttp` 导出 | 手写 exposition 文本（`# HELP`/`# TYPE`、直方图分桶、转义与浮点格式都要自己维护，错了只在 scrape 时才暴露）；OpenTelemetry metrics（Phase 3 才引入，现阶段依赖树重得多） |
| `go.yaml.in/yaml/v3` | `adopted`（2026-12-05 引入，生成 `api/openapi.yaml`） | YAML 编解码：键序、字符串引号与多行、类型解析、锚点/别名；手写 emitter 要覆盖这些边界 | 继续只出 JSON（零依赖，但项目已选择 YAML）；自写 emitter（引号、多行与类型规则复杂，易错）；`viper.WriteConfigAs`（键名小写化，会破坏 `$ref`/`operationId` 等）；`gopkg.in/yaml.v3`（旧模块路径，与 viper 已用的新路径并存会多一棵树） |
| `github.com/modelcontextprotocol/go-sdk` | `proposed`（2026-12-04，MCP 客户端设计 v2） | MCP 协议与传输：JSON-RPC、stdio、Streamable HTTP/SSE、版本协商、`Mcp-*` 头 | 手写协议层；继续用只支持 `2025-11-25` 的旧版 SDK |

Prometheus SDK 的提案细节：依赖树为 `beorn7/perks`、`cespare/xxhash/v2`、`prometheus/client_model`、`prometheus/common`、`prometheus/procfs`、`google.golang.org/protobuf`、`golang.org/x/sys`，许可全是 MIT / Apache-2.0 / BSD 类；纯 Go、无 cgo，`make cross` 与三个平台照常。状态直接记 `adopted` 而非先 `proposed`：候选在 2026-12-03 的[选型清单](backend/stack.md)决策 2 已确认，第 4 步设计评审再次确认；本行按 §3.1 补齐了提案内容，落地与 `go.mod` 在同一个 PR。

`go.yaml.in/yaml/v3` 的登记细节：用途是让 `internal/api` 把代码生成的 OpenAPI 文档稳定编码为 `api/openapi.yaml`。标准库没有 YAML 编码，自研 emitter 需要正确处理引号、多行字符串、键序与类型歧义，属于 §2 “自研几乎必然出错”的轮子；viper 的 `WriteConfigAs` 会小写化配置键，不能用于写 `$ref` / `operationId`。依赖树：该模块 `go.mod` 没有 `require`，零传递依赖；纯 Go、无 cgo，`make cross` 与三个平台照常。许可：MIT / Apache-2.0 双许可，符合 §2 硬门槛。维护：该模块当前选中版本（见 `go.mod` 与 [stack.md](backend/stack.md) §10）的模块时间戳为 2026-07-26，在 12 个月窗口内。它原先是 viper 的间接依赖（`go.mod` 标 `// indirect`），本次改为直接引用，不新增模块、不改版本、不引入 cgo。否决的替代方案见上表；首选回退是只生成 `api/openapi.json`（零依赖）。漏洞扫描：提案 PR #62 的 Vulnerability job 已通过。2026-12-05 维护者确认采用，已与直接引用、`go.mod` 和 [stack.md](backend/stack.md) §10 同步落地。

MCP SDK 提案：`v1.9.0`；要求 Go 1.25，当前下限 1.26（[ADR-0006](adr/0006-go-version-policy.md)）已满足；8 个直接依赖（JWT、JSON Schema、OAuth2、`x/time`、`x/tools` 等），许可为 Apache-2.0 / MIT / BSD 类，无 cgo；`govulncheck` 已进门禁。设计与范围见 [ADR-0008](adr/0008-mcp-client-sdk.md) 与 [MCP 客户端设计（v2）](design-drafts/mcp.md)。

状态取值：`proposed`（待确认）、`adopted`（已引入）、`removed`（已移除）、`rejected`（否决）。版本不在这里重复，见 [backend/stack.md](backend/stack.md) §10。

### 4.2 工具与 CI 依赖

工具和 CI Action 不经过 `go.mod`，但同属外部依赖：新增或换版本按 §3 登记。

| 工具 | 用途 | 状态 |
| --- | --- | --- |
| `actions/checkout` | CI 检出代码 | `adopted` |
| `actions/setup-go` | CI 安装 Go（版本读 `go.mod`） | `adopted` |
| `golangci-lint` | 本地与 CI 静态检查 | `adopted` |
| `golangci/golangci-lint-action` | CI 运行 golangci-lint | `adopted` |
| `govulncheck` | 依赖与标准库漏洞扫描（CI 的 Vulnerability job） | `adopted` |

工具与 Action 的版本记在 [backend/stack.md](backend/stack.md) §10。

`golangci-lint` 已进门禁，版本固定；本地安装需与 Go 工具链匹配（见 [backend/p0-design.md](backend/p0-design.md) §2.1）。`govulncheck` 由 CI 用 `go install golang.org/x/vuln/cmd/govulncheck@v1.10.0` 安装，不进 `go.mod`。扫描**跑在最新稳定 Go 上**，不跑在 `go.mod` 的下限上：扫的是最新标准库，下限一旦离开安全支持窗口（1.25 就是这么被抬掉的），用下限扫会长期报已修好的漏洞。窗口策略见 [ADR-0006](adr/0006-go-version-policy.md)。版本升级按 §3.5 处理。依赖更新由 `.github/dependabot.yml` 跟踪：`gomod` 与 `github-actions` 每周检查，PR 目标分支是 `dev`。

### 4.3 容器镜像

镜像不经过 `go.mod`，但同属外部依赖：新增或换版本按 §3 登记，版本与 digest 记在 [backend/stack.md](backend/stack.md) §10.1，部署形态见 [deployment.md](backend/deployment.md) §5。

| 镜像 | 用途 | 状态 |
| --- | --- | --- |
| `golang` | 构建阶段：编译静态二进制；固定在与 `go.mod` 下限相同的 1.26 minor | `adopted`（2026-12-07） |
| `gcr.io/distroless/static-debian12:nonroot` | 运行阶段：只读根、非 root、含 CA 证书 | `adopted`（2026-12-07） |
| `postgres` | 唯一有状态依赖：队列、事件、账本、幂等键 | `adopted`（2026-12-07，17 为验证口径） |

三者在 Dockerfile / compose 里都按 digest 固定，不使用 `latest`；`golang` builder 与发布归档统一固定在 1.26.11，不跟随 stable 抬到 1.27；镜像升级按 §3.5 登记并把版本/digest 更新到 stack §10.1。许可：Go 镜像 BSD-3-Clause、distroless Apache-2.0、PostgreSQL 镜像 PostgreSQL License，均为官方镜像；构建不要求 cgo。GHCR 上发布的 `simpleagent` 镜像是本仓库的发布产物，不是第三方依赖，不在此登记。

### 4.4 已决策方向（提案待登记）

Postgres（pgx）与 Prometheus SDK 已按 §4.1 登记并落地。OpenTelemetry、OIDC（Phase 2）已由 2026-12-03 的[选型清单](backend/stack.md)决策采用，但**尚未登记为提案**。具体模块、版本、许可、依赖树与构建影响在各自提案中补齐；登记并经维护者确认前，不写 `go.mod`、不进代码。

## 5. 验证

```bash
go list -m -f '{{if and (not .Main) (not .Indirect)}}{{.Path}}{{end}}' all   # 每个直接依赖都应能对应清单里的 adopted 行
govulncheck ./...             # 工具装在开发机或 CI，不写进 go.mod
```

CI 已自动核对：Test job 遍历 `go list -m` 的每个**直接依赖**（`.Indirect` 为 false），只要有一个在 §4 里找不到就失败；传递依赖记在提案的依赖树里，不逐行登记。

## 6. 决策记录

为什么从"仅标准库"改成"标准库优先 + 清单门控"：见 [ADR-0005](adr/0005-stdlib-first-with-manifest-gate.md)。
