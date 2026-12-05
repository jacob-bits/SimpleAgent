# MCP 客户端采用官方 Go SDK，只做 L1 只读工具子集

SimpleAgent 的 MCP 客户端（v1）直接使用 `github.com/modelcontextprotocol/go-sdk` v1.9.0，不再手写 JSON-RPC、stdio、Streamable HTTP 与 SSE。范围锁定为 L1 工具型客户端：只消费 `tools`、只注册只读工具、只支持 `2026-07-28` 与 `2025-11-25` 两个协议版本、只使用静态请求头；不做 resources/prompts/tasks/OAuth/Registry/MCP Server 模式。

**为什么**：SDK v1.9.0 已覆盖 `2026-07-28` 无状态核心与 `2025-11-25`/更早的遗留握手，包含 `server/discover` 回退、`_meta`、`Mcp-*` 头、`x-mcp-header`、分页、取消与 `resultType`。这些正是旧设计稿里最长、最容易随规范漂移的部分；依赖政策也明确把“JSON-RPC、供应商协议”列为倾向引入的类别。继续手写会把维护成本放在协议跟踪上，而不是本项目真正的差异：只读策略、命名、限额、Run 边界与失败语义。

**Go 版本**：SDK v1.9.0 的 `go.mod` 要求 Go 1.25；项目下限已是 Go 1.26（[ADR-0006](0006-go-version-policy.md)），无需为 MCP 再抬版本。ADR-0006 曾把“预留 MCP SDK”列为抬到 1.25 的理由之一，现在这个前提已经满足。

**代价**：引入 8 个直接依赖及若干传递依赖，依赖树、许可、`govulncheck` 和二进制体积都要重新评估；项目已有 chi、viper、mapstructure、pgx、Prometheus SDK 五个直接依赖，SDK 会让模块图继续变大。升级 SDK 需要跟随上游 API。SDK 还有几处不覆盖的边界（客户端不能限制支持的协议版本、stdio 子进程组不回收、结果大小不限制、默认声明 roots/允许同源重定向/HTTP 重连 5 次），这些由 `internal/mcp` 的包装层兜底，不能假装 SDK 已经处理。

**流程**：按 [依赖政策](../dependency_policy.md) §3 在清单登记 `proposed`，维护者确认后才能改 `go.mod`。版本快照在依赖登记、正式引入后写入 [backend/stack.md](../backend/stack.md) §10；本 ADR 记录方向，不替代那一步。

## Considered options

- **手写协议层**：不新增协议层依赖（项目已有 chi/viper/pgx）。否决原因：双 Era、`server/discover` 回退、HTTP 头/SSE/分页/取消要长期跟随规范；旧设计稿 1700 余行对应 0 行实现，已经证明这个成本不低。
- **继续用旧版 SDK**：v1.6.1 及更早只覆盖 `2025-11-25`，不满足 `2026-07-28` 的无状态核心。否决。
- **不做 MCP**：维持 `read_file` 单工具。否决原因：工具复用是明确需求，且 SDK 已把协议成本降到可接受范围。

## Consequences

- 设计稿只描述 SDK 之上的策略与边界；协议细节以 SDK 文档和固定版本为准，不再抄进本仓库。
- 升级 SDK 视为依赖升级：改清单状态/版本、读 changelog、跑验收；跨主版本按新提案处理。
- 如果 SDK 后续提供客户端版本白名单、进程组回收或结果流限额，删掉对应包装层，不保留重复实现。
