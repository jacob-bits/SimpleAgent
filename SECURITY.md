# 安全政策

> 这份文件只说"怎么报告、我们承诺什么"；安全边界本身写在 [DESIGN.md](DESIGN.md) 与 [docs/backend/](docs/backend/) 里。

## 支持范围

| 版本 | 安全修复 |
|---|---|
| 最新 tag（当前 `v0.1.0`） | 按下面的流程处理 |
| `dev` 分支（开发中） | 接收并修复；不承诺回补旧 tag |
| 更早的 tag | 不承诺；建议升级到最新 tag |

## 怎么报告

用 GitHub 的**私有漏洞上报**：仓库页 → **Security** → **Report a vulnerability**。它开一个只有维护者可见的 Security Advisory，不需要邮箱，复现细节也不会落到公开 issue 里。

该通道已于 2026-12-04 开启，验证方式：

```bash
gh api repos/jacob-bits/SimpleAgent/private-vulnerability-reporting   # {"enabled":true}
```

请不要先开公开 issue。暂时无法使用该通道时，可以在 issue 里只写"需要私下联系"，不要贴复现细节。通知进入维护者的 GitHub 通知流，没有额外的值守邮箱。

## 我们承诺什么

- **72 小时内尽力确认收到**（best effort，不是 SLA；本项目没有 7×24 值守）。
- 确认后给出影响评估与修复计划，修复随下一次 tag 发布。
- 修复发布后致谢，除非你要求匿名。
- 细节在修复发布 **90 天后**公开（把 Security Advisory 转公开），或与你商定时间。

没有漏洞赏金计划。

## 什么算安全问题（在范围内）

- **文件边界**：`read_file` 的 `allowed_root` 逃逸、符号链接绕过、检查与打开之间的竞态、目录穿越。
- **认证与授权**：静态 API Key 的校验与租户映射（`server.api_keys_env`、dev-local 模式），跨租户读写。
- **密钥处理**：API Key 出现在日志、错误、`/healthz` 响应或命令行里；`api_key` 与 `api_key_env` 的解析。
- **协议与注入**：HTTP 请求解析、SSE 流、请求体上限绕过、日志注入。
- **持久化**（Phase 2 起）：账本与保留期的数据残留、迁移在已有库上的破坏、Postgres 凭据泄露。
- **依赖**：可达的已知漏洞。CI 的 govulncheck 已覆盖大部分，欢迎报告它漏掉的。

## 什么不算（不在范围内）

- **提示词注入导致的模型输出**：模型被文档里的指令带偏、答错、漏答——这是 LLM 的已知行为，不是本仓库的安全边界。
- **上游 LLM 提供方的行为**：模型质量、内容策略、限流、数据留存由提供方负责。
- **需要本地物理访问或已取得 shell** 的攻击。
- **纯压测 / DoS**：容量问题属于性能范畴，除非能证明单个请求就能打垮服务。
- **依赖里未被判定为可达的 CVE**：欢迎报告，按 [docs/dependency_policy.md](docs/dependency_policy.md) 评估。

## 维护者操作记录

| 时间 | 操作 | 验证 |
|---|---|---|
| 2026-12-04 | 开启 GitHub 私有漏洞上报（`PUT /repos/{owner}/{repo}/private-vulnerability-reporting`） | `GET` 同一路径返回 `{"enabled":true}`；Security 页出现 "Report a vulnerability" |
