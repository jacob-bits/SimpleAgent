# OpenAPI 规范由代码生成，代码仍是契约唯一来源

`api/openapi.yaml` 是生成物：`internal/api/surface.go` 定义路由与响应元数据，`internal/api/openapi.go` 从同一张表与 DTO 反射生成 OpenAPI 3.0.3 文档；`make api-spec` 更新，`make test` 的 golden 测试拒绝过期规范。代码仍是契约的唯一事实源，规范不手写。

**为什么**：外部 SDK/前端需要机器可读契约，而手写文档已经证明会漂移——[overview](../backend/overview.md#L284-L292) 草案写 `POST /v1/runs` 返回 `{run_id, status}`，实际返回完整 `Run`；[phase1](../backend/phase1.md#L248-L260) 的路由示例仍停留在 `mux.HandleFunc`。把规范做成代码的生成物，路径、字段、必填性与响应形状都跟着代码走；CI 只跑 `make test`，不需要新增 job。

**为什么不是 spec-first**：引入 `oapi-codegen` 等生成器要改 handler/DTO、给 SSE 单独绕开生成代码，还要按 [依赖政策](../dependency_policy.md) §3 登记工具；当前只有 8 个端点，收益不足以抵消重构面与生成代码的覆盖率成本。等 API 变大、需要严格请求校验或生成客户端 SDK 时再重访。

**为什么不是手写规范**：手写 `openapi.yaml` 是第二份契约，需要人工同步，和文档复述的漂移风险相同。若将来确实需要“规范先行”，应连同代码生成一起立项，而不是把规范当文档维护。

**代价**：

- 生成器要维护反射子集：只支持当前 DTO 的字段类型，遇到 `map`、`interface{}`、匿名 struct 或未登记 struct 直接报错；
- 状态码与响应 schema 是 `apiOperations` 里的手工元数据，生成器只保证形状与代码一致，不证明每个状态码都会被触发；
- SSE 不是 OpenAPI 标准能力，用 `x-sse-event-schema` 扩展 + 契约测试兜底；
- 规范是 YAML 生成物，diff 可能较大；`additionalProperties: false` 让新增字段必须同步规范；
- `Run.status`、`Error.code` 暂时是 string，没有机器枚举，避免维护第二份常量表。

**流程**：改 DTO/路由后运行 `make api-spec`，提交 `api/openapi.yaml`；`make test` 中的 `TestOpenAPISpecUpToDate` 会失败直到规范重新生成。规范层用真实 `httptest` 响应做契约校验（`internal/api/openapi_contract_test.go`），覆盖成功、错误、SSE 与重试头。

## Considered options

- **spec-first + `oapi-codegen`**：规范驱动生成类型/服务端接口，防漂移最强。否决原因：要重构现有 handler/DTO，SSE 需要单独路由，生成 Go 代码还会计入 90% 覆盖率门槛；当前 API 规模不划算。
- **手写 `api/openapi.yaml` + 契约测试**：实现最快。否决原因：仍是两份契约，字段同步靠人；与“契约指向代码”的治理规则冲突。
- **只出 JSON**：零 YAML 依赖。否决原因：评审和前端消费明确要求 YAML；`go.yaml.in/yaml/v3` 已是 viper 的间接依赖，直接引用不新增模块树。
- **`huma` 等运行时从 Go 类型生成 OpenAPI**：省掉生成步骤。否决原因：要替换 handler 签名与响应写入方式，改动面远大于当前收益。

## Consequences

- `api/openapi.yaml` 与 `internal/api` 必须同 PR 更新；规范变更随代码评审。
- 新增字段/路由时，先改代码，再 `make api-spec`，最后跑 `make check`。
- 规范版本固定为 OpenAPI 3.0.3；升级到 3.1、生成 SDK、增加枚举，都按新决策处理。
- 依赖版本只记在 [backend/stack.md](../backend/stack.md) §10；登记状态与理由以 [dependency_policy.md](../dependency_policy.md) §4 为准。
