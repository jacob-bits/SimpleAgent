# AGENTS.md

给 AI 编码 agent 的常驻指令。与按需加载的 skill 冲突时，以本文件为准。

## 红线

1. **先出方案再动手**：改代码或文档前给出方案（改哪些文件、怎么验证、明确不做什么），等确认。
2. **只做要求的事**：范围外的问题写进报告，不改；不顺手重构、不顺手改格式。
3. **提交前确认**：提交、推送、开 PR 前先问；`main` 不直接提交，不 force push；提交后回报提交信息。
4. **文档先问位置**：新增或移动文档前问放哪；唯一性与复述规则见「文档治理」。

## 什么时候读什么

| 时机 | 读 |
| --- | --- |
| 接任务、开工 | 本文件；涉及 Agent、工具或 LLM 行为时读对应模块文档 |
| 提交、建分支、开 PR | [CONTRIBUTING.md](CONTRIBUTING.md)、[docs/pr-policy.md](docs/pr-policy.md)；身份与凭据见 [docs/agent-identity.md](docs/agent-identity.md) |
| 改文档、新建文档 | 「文档治理」与 [docs/agents/domain.md](docs/agents/domain.md) |
| 找 issue、报 issue | [docs/agents/issue-tracker.md](docs/agents/issue-tracker.md) |
| 评审、自审 | [docs/review.md](docs/review.md) |
| 定术语、记否决方案 | [GLOSSARY.md](GLOSSARY.md)、[docs/adr/](docs/adr/) |
| 新增或更换依赖 | [docs/dependency_policy.md](docs/dependency_policy.md) |

## 先找已有抽象，再动手

改代码前按四类检索，结论写进方案：

1. **接口**：[internal/tool/tool.go](internal/tool/tool.go) 的 `Tool`、[registry.go](internal/tool/registry.go) 的 `Registry`、[internal/agent/agent.go](internal/agent/agent.go) 的 `Completer`。新增工具或 LLM 客户端优先实现既有接口。
2. **既有通道**：工具调用只走 [invoker.go](internal/tool/invoker.go) 的 `Invoker`（校验、默认值、限流、预算、超时都在那里），不要绕开它直接 `Execute`。
3. **可复用实现**：`internal/tool` 的参数校验、[observation.go](internal/agent/observation.go) 的 JSON 包装、测试替身 `scriptedCompleter` 与 `fakeTool`。
4. **同类实现**：同包测试和相邻包（`readfile` 的路径安全、`parser` 的容错）就是骨架；仿照时命名、错误处理、测试布局向它对齐。

找到后先判断是否仍然合理，再复用或仿照；不合理就报告原因，不静默另写一套。扩展点与已知限制见 [DESIGN.md](DESIGN.md) §12.1。

## 报告问题之前

1. **验证**：用代码、文档和技术原理交叉验证；证据不足写「疑似」，不把推测写成结论。
2. **追根因**：判断是表象还是根因，必要时给出从表象到根因的链条，不只列现象。

## Go 任务

开工前先加载 `golang-how-to` 路由 skill；本仓库至少覆盖 `golang-code-style`、`golang-error-handling`、`golang-naming`、`golang-safety`、`golang-testing`、`golang-project-layout`。会话未提供这些 skill 时，按本文件与 [CONTRIBUTING.md](CONTRIBUTING.md) 行事。

## 依赖

新增或更换外部依赖（Go 模块、CI Action、开发工具）之前：读 [docs/dependency_policy.md](docs/dependency_policy.md)，先把候选登记进清单并向维护者报告；确认前不改 `go.mod`。

## 文档治理

**单一事实源**：每个语义只有一处正文，其余地方只放指针。复述即漂移——两处都在描述同一件事的那天，就是它开始分叉的那天。

- **代码行为**只写在模块文档：`docs/` 下与 `internal/` 包对应的那篇（重构目标见 [ADR-0004](docs/adr/0004-docs-boundary-follows-packages.md)）；总体架构只写跨模块关系，不重述模块内部。
- **契约**（字段、flag、退出码、JSON 形状）不抄进文档，指向代码；文档只写代码不会自己说的：边界与不变量、为什么、坑、验证命令。
- **词义**以 [GLOSSARY.md](GLOSSARY.md) 为准，**被否决的方案**以 [docs/adr/](docs/adr/) 为准。发现文档与代码不一致时，改文档或开 issue 记录设计意图，不让两种说法并存。
