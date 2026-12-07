# 后端化前置要求：基础建设检查

> 日期：2026-12-03 · 最近重跑：2026-12-04（Phase 2 落地后，含三轮修复）· 状态：检查结论，仅改文档
> 口径：`golang-how-to` 的 project-layout / lint / testing / continuous-integration 检查表，逐项对照实际文件与本机实测
> 上游：[后端化缺口分析](overview.md)

## 0. 结论

P0 与 P1 的欠债已经清零：lint、LICENSE、覆盖率门槛、漏洞扫描、依赖清单门禁、版本号与发布流水线都已落地，集成测试分层随 Phase 2 的 Postgres store 补齐。剩下的 3 项缺失全在 P2 计划里（goleak、benchmark、nightly fuzz）；另有 2 项部分达标（模块路径、`t.Parallel`）。

59 项检查：**54 项达标 / 2 项部分达标 / 3 项缺失**。

## 1. 与后端化的关系

- **P0 是 [overview.md](overview.md) Phase 0 的进入条件**。lint 缺位时，RunContext 这类跨包改型没有静态检查兜底；当时 `main` 已有 required checks 但 Lint 不在其中，新门禁必须同步进 ruleset（现已补入，见 E9）。
- **P1 与 Phase 1 并行**。覆盖率阈值、漏洞扫描、版本号在引入 HTTP 服务之前补齐，成本最低。
- **P2 随 Phase 2/3 落地**。集成测试分层已在 Phase 2 完成；并发泄漏检测、基准、定时 fuzz 留到 Phase 3 前后。

## 2. 检查结果

### 2.1 项目骨架（8 项：7 ✅ / 1 ⚠️）

| # | 条目 | 结论 | 依据 / 差距 |
|---|---|---|---|
| A1 | `cmd/` + `internal/` 布局 | ✅ | [cmd/agent](../../cmd/agent/main.go) 与 [cmd/server](../../cmd/server/main.go) 只做组装；分包与 [DESIGN.md](../../DESIGN.md) §3 一致 |
| A2 | 模块路径 | ⚠️ | [go.mod](../../go.mod) 是 `module simpleagent`，不是仓库 URL；`go install` 不可用 |
| A3 | Makefile | ✅ | check / fmt / fix / vet / build / test / cross，与 CI 命令同源 |
| A4 | .gitignore | ✅ | 覆盖 `*.out`、`.env`、`.agent/`、`.scratch/`、`/dist/`，以及本地配置 `config.json` / `config.yaml` / `config.yml`；示例文件 `config.example.yaml` 仍可提交 |
| A5 | .golangci.yml | ✅ | 根目录配置在；linter 集合与版本见 [dependency_policy](../dependency_policy.md) §4.2 |
| A6 | .editorconfig | ✅ | 根目录：UTF-8、LF、结尾换行、去尾随空白；Go 与 Makefile 用 tab，YAML/JSON/MD 用 2 空格 |
| A7 | LICENSE | ✅ | MIT，见 [LICENSE](../../LICENSE) |
| A8 | 版本号 / 变更记录可追溯 | ✅ | `-version` + ldflags + release workflow；`v0.1.0` 已打（tag 指向 `62b488f`）。变更记录由 GitHub Release 的 `--generate-notes` 生成，不再维护第二份 CHANGELOG；输入是 PR 标题，标题由 CI 的 `PR title` job 校验（已进 ruleset） |

### 2.2 工具链（3 项：3 ✅）

| # | 条目 | 结论 | 依据 / 差距 |
|---|---|---|---|
| B1 | go.mod 版本声明 | ✅ | `go 1.26.0`，与 README 的 "Go 1.26+" 一致；下限公式见 [ADR-0006](../adr/0006-go-version-policy.md) |
| B2 | 本地与 CI 工具链一致 | ✅ | 下限由 `go.mod` 决定，CI 的 `Test` job 按它安装；本地任意 ≥ 下限的 Go 都可，CI 两端都有覆盖 |
| B3 | 新版本兼容性验证 | ✅ | CI 双档：`Test` 跑下限，`Test (stable)` 跑最新稳定版 |

### 2.3 代码质量门禁（4 项：4 ✅）

| # | 条目 | 结论 | 依据 / 差距 |
|---|---|---|---|
| C1 | gofmt | ✅ | Makefile + CI；实测 `gofmt -l .` 为空 |
| C2 | go vet | ✅ | Makefile + CI（含 mac/win）；实测通过 |
| C3 | golangci-lint | ✅ | `make lint` + CI 的 Lint job，版本固定 v2.15.0 |
| C4 | 安全 / 额外静态分析 | ✅ | govulncheck（E7）、`staticcheck`（`standard` 集）、gosec（v2.15 内置）三层；gosec 基线 14 条逐条处理：修 8 条（G115 ×3、G301/G306 ×5），6 条带理由的 `//nolint:gosec`（G304 ×3、G101 ×3），无整类排除；`nolintlint` 已强制理由与具体 linter。CodeQL 未启用：public 仓库不消耗 Actions 分钟，真实成本是 default setup 的首次全量扫描与额外 check，当前收益低于 gosec |

### 2.4 测试（13 项：9 ✅ / 1 ⚠️ / 3 ❌）

| # | 条目 | 结论 | 依据 / 差距 |
|---|---|---|---|
| D1 | 单元测试覆盖 | ✅ | 279 个 Test、43 个测试文件；总语句覆盖 90.20% |
| D2 | 表驱动 + 命名子测试 | ✅ | 79 处 `t.Run` |
| D3 | 竞态检测 | ✅ | `-race` 已进门禁，实测通过 |
| D4 | 随机顺序 | ✅ | `-shuffle=on` |
| D5 | 覆盖率统计 | ✅ | 总 90.20%；agent 95.2 / api 86.1 / app 82.4 / cli 95.5 / config 95.3 / llm 94.8 / metrics 97.4 / obs 94.4 / run 87.5 / runmgr 85.7 / store 89.8 / store/memory 90.8 / tool 91.3 / readfile 89.9 / server 75.5 / version 100 / cmd/agent 0% |
| D6 | 覆盖率阈值 | ✅ | `make cover`：总覆盖率 ≥ 90%、readfile ≥ 85%，CI 的 Test job 调用 |
| D7 | fuzz 用例 | ✅ | [FuzzParseStep](../../internal/agent/parser_test.go) |
| D8 | fuzz 进 CI | ❌ | 只跑 seed corpus，无 `-fuzz`、无定时任务 |
| D9 | benchmark | ❌ | 0 个 |
| D10 | goroutine 泄漏检测 | ❌ | 无 goleak，全仓库无 `TestMain` |
| D11 | `t.Parallel()` | ⚠️ | 0 处；纯内存单测尚可，并发测试阶段会需要 |
| D12 | 显式 `-timeout` | ✅ | `make test` 用 `-timeout=120s`，`make test-integration` 用 `-timeout=300s`；CI 的 Test job 改调 `make test`（本地与 CI 同源），stable 档显式 `-timeout=120s` |
| D13 | 集成测试分层 | ✅ | `//go:build integration` + `TEST_DATABASE_URL`；CI 的 Integration job 起 `postgres:17-alpine`，`make test-integration` 跑 store 契约与 server 用例 |

### 2.5 CI/CD（13 项：13 ✅）

| # | 条目 | 结论 | 依据 / 差距 |
|---|---|---|---|
| E1 | 触发方式 | ✅ | push `main` 与 `dev` / 所有 PR / 手动 |
| E2 | 最小权限 | ✅ | `permissions: contents: read` |
| E3 | 并发取消 | ✅ | 同分支只跑最新 |
| E4 | job 超时 | ✅ | 10 分钟 |
| E5 | 跨平台验证 | ✅ | linux 测试 + macos/windows build+vet |
| E6 | lint job | ✅ | CI 的 Lint job（golangci-lint-action v9 + golangci-lint v2.15.0） |
| E7 | 安全 job | ✅ | CI 的 Vulnerability job 跑 govulncheck v1.10.0；CodeQL / gosec 仍未接入 |
| E8 | 覆盖率门槛或上报 | ✅ | 同 D6：`make cover` 进 CI，低于门槛直接失败 |
| E9 | 分支保护 / required checks | ✅ | `protect-main` 与 `protect-dev` 都生效：禁删/禁强推/线性历史/只允许 squash，要求 7 项检查（Test / Test (stable) / Integration / Lint / Vulnerability / Build macos / Build windows） |
| E10 | 发布流水线 | ✅ | [release.yml](../../.github/workflows/release.yml)：tag `v*` 触发，6 平台归档 + checksums + GHCR 镜像（`vX.Y.Z` + digest）+ GitHub Release；不额外安装工具（`make dist` + `docker` + `gh`） |
| E11 | Actions 版本更新 | ✅ | `.github/dependabot.yml` 管 `gomod` 与 `github-actions`，每周检查、目标分支 `dev` |
| E12 | 依赖缓存 | ✅ | 5 个 job 用 `cache: true` 按 go.sum 缓存模块（Test / Integration / Lint / Build ×2）；Test (stable) 与 Vulnerability 每次冷装，属于有意选择 |
| E13 | `go mod tidy` 校验 | ✅ | Test job 跑 `go mod tidy` 后比对 `go.mod` / `go.sum`，有漂移即失败 |

补检：classic protection API（`/branches/main/protection`）不反映 ruleset，必须查 `/rulesets`。`required_status_checks` 只认 job 名，新增 job（如 Lint）必须同步写进 ruleset；`strict_required_status_checks_policy` 要求分支基于最新 `main`。

### 2.6 依赖与供应链（6 项：6 ✅）

| # | 条目 | 结论 | 依据 / 差距 |
|---|---|---|---|
| F1 | 外部依赖受控 | ✅ | 5 个直接模块依赖（chi / viper / mapstructure / pgx / Prometheus SDK），全部走清单门禁；版本见 [stack.md](stack.md) §10 |
| F2 | 依赖政策与清单 | ✅ | [dependency_policy.md](../dependency_policy.md) + ADR-0005，先登记后引入 |
| F3 | 清单门禁自动化 | ✅ | Test job 的 Dependency manifest check：非主模块未在 §4 登记即失败 |
| F4 | govulncheck | ✅ | v1.10.0 进 CI，跑在最新稳定 Go 上；抬到 1.26 的触发点就是它在 1.25 上报的可达漏洞 |
| F5 | 密钥扫描 | ✅ | GitHub 侧 secret scanning + push protection 均 enabled（non-provider patterns 与 validity checks 关闭，当前够用） |
| F6 | Dependabot 安全更新 | ✅ | `automated-security-fixes` 已开启，配合 `.github/dependabot.yml` |

### 2.7 文档与协作（12 项：12 ✅）

| # | 条目 | 结论 | 依据 / 差距 |
|---|---|---|---|
| G1 | README | ✅ | 快速开始、配置、flag、退出码、限制齐全 |
| G2 | 总体设计 | ✅ | [DESIGN.md](../../DESIGN.md)，含目标与非目标、扩展点 |
| G3 | 模块文档 | ✅ | parser / llm_adapter / tool_definition / read_file / agent_loop / cli / mcp / backend/phase1 / backend/phase2 |
| G4 | ADR | ✅ | 7 篇，覆盖协议、安全边界、密钥、文档边界、依赖政策、Go 版本窗口、配置栈 |
| G5 | GLOSSARY | ✅ | 术语单一事实源 |
| G6 | CONTRIBUTING | ✅ | 分支、提交、门禁、PR、评审 |
| G7 | PR 模板 | ✅ | 动机、方案、影响面、验证、自查 |
| G8 | CODEOWNERS | ✅ | 核心路径点名到维护者 |
| G9 | 评审流程 | ✅ | 分诊、门禁、评论规范、合并决策 |
| G10 | AGENTS.md | ✅ | 红线、检索顺序、文档治理 |
| G11 | SECURITY.md | ✅ | 根目录 [SECURITY.md](../../SECURITY.md)：支持范围、GitHub 私有上报（PVR 已开启并有验证命令）、72 小时尽力确认、在/不在范围内的边界清单 |
| G12 | 文档索引一致性 | ✅ | README 设计文档列表已包含 `design-drafts/mcp.md`、`backend/overview.md`、`backend/phase1.md`、`backend/phase2.md` 与本报告 |

## 3. 优先级

### P2：随 Phase 2/3

1. goleak、benchmark、nightly fuzz。

### 当前不建议补

部署物（Dockerfile、compose、`-healthcheck`、GHCR 镜像）已于 2026-12-07 落地，不再是缺口。OpenTelemetry 仍是 [stack.md](stack.md) §5 记录的 P1 缺口，按 [overview.md](overview.md) 的 Phase 3 顺序评估，不因为 Phase 2 结束而自动纳入。

## 4. 复现与检查环境

检查环境：`go1.27.3 linux/amd64`（下限 1.26.0，CI 跑两档）、`golangci-lint 2.15.0`、`gh` 已登录 `jacob-bits`。

~~~bash
make check                     # fmt / vet / lint / build / test / cover / cross

# 集成测试：需要 TEST_DATABASE_URL 指向可清空的 Postgres
TEST_DATABASE_URL=postgres://... make test-integration

go list -m all                 # 非主模块必须能在 dependency_policy §4 找到

# 分支保护：查 ruleset（classic protection 端点不反映 ruleset）
gh api repos/jacob-bits/SimpleAgent/rulesets --jq '.[] | {name, enforcement}'
~~~

## 5. 维护

- 本文件是基础建设结论的唯一正文；[overview.md](overview.md) 与 README 只放链接，不复述条目。
- 触发重跑的情况：接入第一个外部依赖、启用分支保护、CI 增加 job、Go 版本变更、引入 lint 配置。
- 重跑后更新日期、各表结论与 §0 的统计数字；已修复项保留在表中改标 ✅，并删除对应优先级条目。
- 更正记录：2026-12-03 修正 E9。此前用 classic protection API 查询，ruleset 保护不体现在该端点，误判为未受保护；同时同步 G3/G12、统计数字与 P0 列表。
- 更正记录：2026-12-04 重跑。P0/P1 全部完成（lint、LICENSE、覆盖率门槛、govulncheck、Dependabot、版本号、发布流水线、Go 版本策略、chi 与依赖清单门禁），统计从 33/6/20 变为 48/6/5；同步 A1/A5/A7/C3/C4/D5/E6、各节小计、§3 与 §4。
- 更正记录：2026-12-04 第四次重跑。A4 补 `config.yaml` / `config.yml` 忽略规则 ⚠️→✅；G11 落地 `SECURITY.md` ❌→✅，同时打开 GitHub 私有漏洞上报（仓库设置，不在 diff 里，`SECURITY.md` 的维护者操作记录留有验证命令）。统计 52/3/4 → 54/2/3。
- 更正记录：2026-12-04 第三次重跑（关闭低成本项）。A6 加 `.editorconfig` ❌→✅；D12 显式 `-timeout` ⚠️→✅（`make test` 120s、集成 300s，CI 的 Test job 改调 `make test`）；C4 启用 gosec ⚠️→✅（14 条基线逐条处理：修 8、带理由 nolint 6，无整类排除；`nolintlint` 强制理由与具体 linter）；A8 改为「版本号 / 变更记录可追溯」并 ⚠️→✅——变更记录由 GitHub Release 自动生成，前提是 PR 标题合规，新增 CI 的 `PR title` job 校验并进 ruleset。统计 48/6/5 → 52/3/4。
- 更正记录：2026-12-04 第二次重跑（Phase 2 落地后）。D13 集成测试分层 ⚠️→✅；E9 补上 Integration（本表此前只列 6 项，ruleset 实际要求 7 项）；A8 记录 `v0.1.0` 已打；A4 新发现 `config.yaml` 未忽略（⚠️）；C4 更正 staticcheck 已由 `standard` 集覆盖；D1/D2/D5 换成当前实测（279 Test / 43 文件 / 79 `t.Run` / 总覆盖 90.20%）；E1 补 `dev` 触发；F5 补两项关闭的安全增强；G3/G12 补 phase1/phase2。总计仍为 48/6/5（A4 ✅→⚠️ 与 D13 ⚠️→✅ 相互抵消）。
- 更正记录：2026-12-07 部署物落地。新增 Dockerfile、compose、`-healthcheck`、GHCR 镜像发布（`vX.Y.Z` + digest）；E10 补镜像发布，§3 移除 Docker 缺口，统计不变（仍 54/2/3）。
