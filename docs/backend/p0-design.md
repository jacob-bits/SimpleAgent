# P0 前置设计：lint、分支保护与许可证

> 状态：设计稿，未实施
> 上游：[readiness.md](readiness.md) §3
> 范围：P0 两项（lint 门禁、LICENSE）与分支保护的收尾；不含 P1/P2

## 0. 目标与前提

readiness 的 P0 原为三项：分支保护、golangci-lint、LICENSE。修正后分支保护已由 ruleset 覆盖（见 §1），实际待做两项。本文只定"选什么、放哪、怎么验、先后顺序、不做什么"，不落配置。

前提：`go.mod` 保持 `go 1.22`。Go 版本升级是 P1 决策，不夹带进 P0。

## 1. 分支保护：已生效，只差 Lint 接入

现状（2026-12-03 核对）：ruleset `protect-main`（id 27256452，2026-11-14 创建）处于 active。

| 规则 | 参数 |
|---|---|
| `deletion` / `non_fast_forward` / `required_linear_history` | 禁删、禁强推、禁 merge commit |
| `pull_request` | 只允许 squash；0 approval；dismiss stale reviews；要求 thread resolved |
| `required_status_checks` | Test / Build (macos-latest) / Build (windows-latest)；strict（分支须基于最新 main） |

结论：不需要新建保护。Lint job 上线并绿过一次后：

1. 把 `Lint` 追加进 `required_status_checks`，context 与 job 的 `name` 完全一致；
2. 同步 [pr-policy.md](../pr-policy.md) §5.1 的规则表与示例 JSON；
3. 顺序不能反——先有 job 再加 required check，否则所有 PR 永久 pending。

验证：

~~~bash
gh api repos/jacob-bits/SimpleAgent/rulesets/27256452 \
  --jq '.rules[] | select(.type=="required_status_checks") | .parameters.required_status_checks[].context'
~~~

## 2. golangci-lint

### 2.1 版本与安装

- 基线版本：v2.15.0（v2 系列）。
- 硬约束：linter 必须能读目标工具链的 export data。实测 v2.12.2 在 Go 1.27 上加载包失败（`export data version 5` 超出其支持范围），v2.15.0 已更新 x/tools，可与本机 Go 1.27 配合。
- 本地安装：`go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0`。
- CI：`golangci/golangci-lint-action`，`version: v2.15.0`。

### 2.2 配置草案 `.golangci.yml`

~~~yaml
version: "2"

run:
  timeout: 5m

linters:
  default: standard
  enable:
    - bodyclose
    - errorlint
    - misspell
    - nilerr
    - nolintlint
    - unconvert
    - usestdlibvars

issues:
  max-issues-per-linter: 0
  max-same-issues: 0
~~~

- `standard` = errcheck / govet / ineffassign / staticcheck / unused（v2 默认集）。
- 另加 7 个与现有代码直接相关的：HTTP body 关闭、错误包装、拼写、error 误当 nil、nolint 规范、冗余转换、标准库常量。
- 不启用 gocritic / revive：规则多、风格噪声大，基线稳定后再评估。
- 落地前必须 `golangci-lint config verify`（v2 schema 以工具为准）。

### 2.3 基线策略

- 规模：约 3.6k 行非测试代码、168 个测试，先全量跑一遍。实测首跑 53 条（errcheck 28、errorlint 18、nilerr 2、staticcheck 2、unused 1、usestdlibvars 2）。
- 选择「一次修完」，不用 `issues.new-from-rev`：否则"新代码有门禁、旧代码没有"会长期并存。
- 若首跑超过 50 条，退化为 `new-from-rev` + 一个 P1 清理任务，并在 PR 描述里记录。
- 误报：`//nolint:<linter> // 理由`，由 nolintlint 强制；禁止裸 `//nolint`。

### 2.4 Makefile 与本地门禁

~~~makefile
lint:
	golangci-lint run ./...

check: fmt vet lint build test cross
~~~

- 进 `make check`：维持 CONTRIBUTING「本地与 CI 同一套命令」的承诺。
- 代价：贡献者需多装一个工具；[CONTRIBUTING.md](../../CONTRIBUTING.md) 的「开发环境」补一行安装命令。
- 缺工具时直接失败，不静默跳过——静默跳过等于门禁不存在。

### 2.5 CI

~~~yaml
lint:
  name: Lint
  runs-on: ubuntu-latest
  timeout-minutes: 10
  steps:
    - uses: actions/checkout@v7
    - uses: actions/setup-go@v7
      with:
        go-version-file: go.mod
        cache: false
    - uses: golangci/golangci-lint-action@v9
      with:
        version: v2.15.0
~~~

- 独立 job 而不是并入 Test：失败原因一眼可辨，且可单独设为 required。
- `name: Lint` 就是 required check 的 context，改名会破坏 ruleset。
- action 主版本以落地时实际发布为准，登记到 dependency_policy。

### 2.6 依赖登记

[dependency_policy.md](../dependency_policy.md) §4.2 增加两行，并改掉"开发机工具不固定版本"那句：

| 工具 | 版本 | 用途 | 状态 |
| --- | --- | --- | --- |
| `golangci-lint` | `v2.15.0` | 本地与 CI 静态检查 | `adopted` |
| `golangci/golangci-lint-action` | `v9` | CI 运行 golangci-lint | `adopted` |

### 2.7 验收

- `golangci-lint run ./...` 退出 0；
- `make check` 退出 0；
- CI `Lint` job 绿；
- ruleset 的 required checks 有 4 个 context。

四条同时成立才算 P0 第 1 项完成。

## 3. LICENSE

### 3.1 选型

| 方案 | 优点 | 代价 |
|---|---|---|
| MIT | 最短、最通用，Go 生态默认 | 无显式专利授权 |
| Apache-2.0 | 显式专利授权、商标条款 | 文本长、需要 NOTICE、与 GPLv2 不兼容 |

已定 MIT（2026-12-03）：单二进制 CLI / agent，无专利组合，采用摩擦最小。

### 3.2 版权人

已定 `Copyright (c) 2026 jacob-bits`（2026-12-03）。许可证发布后改动需所有版权人同意；本项目贡献者少，但应在首个外部贡献前定稿。

### 3.3 同步位置

- 新增 `LICENSE`（MIT 全文 + 版权行）；
- README 增加 License 一节；
- [CONTRIBUTING.md](../../CONTRIBUTING.md) §许可证 改为指向 LICENSE，删掉"尚未声明"；
- 验证：`gh api repos/jacob-bits/SimpleAgent --jq .license.spdx_id` 变为 `MIT`。

## 4. 实施顺序

1. **PR A**：`.golangci.yml` + Makefile + CI job + 依赖登记 + 修完首跑问题。
2. 合并后确认 `Lint` 至少绿一次。
3. **PR B**：ruleset 追加 `Lint` + pr-policy §5.1 同步（维护者执行 `gh api`）。
4. **PR C**：LICENSE + README + CONTRIBUTING（可与 A 合并成同一 PR）。

A 与 C 无依赖；B 必须在 A 之后。

## 5. 风险与回滚

| 风险 | 处理 |
|---|---|
| linter 误报阻塞开发 | 先小集；确认误报用带理由的 nolint；不整包关闭 |
| required check 名字写错 | 用 `gh api` 核对 context 与 job name 完全一致；写错会导致永久 pending |
| 本地与 CI 工具版本漂移 | dependency_policy 固定版本，CI 与文档同步升级 |
| 许可证选错 | 首个外部贡献前可改；改动需通知已有贡献者 |

## 6. 不做

- 不引入 gosec / CodeQL / govulncheck（P1）；
- 不设覆盖率阈值（P1）；
- 不升 Go 版本（P1 决策）；
- 不改业务代码结构、不补测试。

## 7. 决策记录

2026-12-03 已定：

1. LICENSE 采用 MIT，版权人 `jacob-bits`；
2. lint 首跑一次修完，不用 `new-from-rev`；
3. `make check` 包含 lint。

遗留：`dev` 长期分支与 CONTRIBUTING / pr-policy「不使用长期分支」的冲突，先做影响评估，再单独提策略改动。
