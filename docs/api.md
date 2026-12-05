# API 契约与消费

> 契约正文只存在于 [`api/openapi.yaml`](../api/openapi.yaml)；本文只写生成、验证、消费与边界，不复述字段。

## 1. 是什么

`api/openapi.yaml` 是 **OpenAPI 3.0.3** 的机器可读契约，由 `internal/api` 生成，不是手写文件。代码是唯一事实源：

- `internal/api/surface.go` 的路由表同时驱动 chi 注册和规范；
- `internal/api/openapi.go` 从 DTO 反射生成 schema；
- 生成文件头写明 `DO NOT EDIT`。

不要在 PR 里手改 `api/openapi.yaml`；改代码后重新生成。

## 2. 生成与验证

```bash
make api-spec                 # 改 DTO / 路由后更新规范
go test ./internal/api -run 'TestOpenAPI|TestOpenAPIContract' -v
make check                    # 完整门禁
```

`make test` 会跑 `TestOpenAPISpecUpToDate`：生成结果与提交文件不一致就失败。CI 不需要单独的规范检查 job。规范自身的结构测试还检查：

- 所有 `$ref` 指向 `components.schemas`；
- 每个操作的 `operationId` 唯一、响应非空；
- 路径占位符都有对应的 path 参数；
- 公开端点显式覆盖全局 `bearerAuth`。

`internal/api/openapi_contract_test.go` 用真实 `httptest` 响应校验规范，覆盖创建/重放、查询、取消、错误信封、SSE 事件与队列满/存储不可用等状态。

## 3. 消费方式

- 基地址：规范里的 `servers[0].url` 是默认监听地址，可用 `-addr` 覆盖；
- 认证：`bearerAuth`，密钥来自 `server.api_keys_env` 指向的环境变量；loopback 上的 **dev-local** 模式不要求 `Authorization`，这是本地例外，不是生产契约；
- 错误：统一 `ErrorResponse`，字段形状以规范为准；业务失败是 `200 + status=failed`，不是传输错误；
- 幂等：`POST /v1/runs` 支持可选 `Idempotency-Key`，重放时带 `Idempotent-Replayed: true`；
- 保留期：被清理的 run 返回 `410 RUN_EXPIRED`。

客户端 SDK 可用任意 OpenAPI 生成器从 `api/openapi.yaml` 生成，例如：

```bash
oapi-codegen -package client -generate types,client api/openapi.yaml > client.gen.go
```

本仓库不提交生成客户端，也不把生成器作为项目依赖。

## 4. SSE 的特殊性

`GET /v1/runs/{id}/events` 的响应是 `text/event-stream`。OpenAPI 3.0 不能正式建模事件流，因此：

- 响应 schema 是 `string`，只表示流式文本；
- 操作带 `x-sse-event-schema: "#/components/schemas/Event"`，指向每个 `data:` 行的 JSON schema；
- 每帧格式为 `id: <seq>`、`event: <type>`、`data: <JSON>`，15 秒一次 `: ping` 心跳；断线用 `Last-Event-ID` 续传；
- 生成器/客户端需要自行解析 SSE；契约测试会校验 `data` 行符合 `Event` schema。

`Event.type` 当前取值 `step`、`tool`、`control`、`stop`，但暂未做成机器 enum。

## 5. 版本与变更

- 路径前缀 `/v1` 是版本边界，`info.version` 是规范自身的版本（当前 `1.0.0`）；
- 向后兼容的新增字段/端点：改代码、`make api-spec`、同 PR 提交规范；
- 破坏性变更：新增 `/v2` 路径并保留 `/v1` 的兼容窗口，不在 `/v1` 内改名或删除字段；
- 规范 diff 与代码一起评审；`additionalProperties: false` 是有意的严格约束，新增响应字段必须同步 schema。

## 6. 已知限制

- 没有 `/openapi.json` 运行时端点：规范以仓库文件发布，避免新增未鉴权路由；
- 没有 `Run.status`、`Error.code` 的机器枚举；如需 SDK 枚举，先建集中 registry，避免第二份常量表；
- `/metrics` 是否注册由 `server.metrics_enabled` 决定，规范始终描述该端点；
- 生成器只支持当前 DTO 子集；遇到不支持的类型会在生成阶段失败，不会静默丢字段。

相关文档：[ADR-0009](adr/0009-openapi-generated-from-code.md)、[internal/api](../internal/api/)、[Phase 1 设计](backend/phase1.md)、[依赖政策](dependency_policy.md)。
