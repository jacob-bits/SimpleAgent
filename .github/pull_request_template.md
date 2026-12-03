## 动机

<!-- 为什么改：对应 issue、用户可见问题，或 DESIGN.md 的哪一节 -->

Closes #

## 方案

<!-- 关键取舍；被否决的替代方案 -->

## 影响面

- [ ] 行为变化（已同步 DESIGN.md / docs/）
- [ ] 配置或 CLI 变化（已同步 config.example.json / README.md）
- [ ] 仅内部重构，无对外行为变化
- [ ] 新增或更换外部依赖（已在 [docs/dependency_policy.md](docs/dependency_policy.md) 登记并获确认）

## 验证

<!-- 贴命令和关键输出；CI 会执行同一套检查 -->

```bash
make check
```

## 风险与回滚

<!-- 最坏情况是什么；如何 revert；是否需要配置迁移 -->

## 自查清单

- [ ] 标题符合 Conventional Commits（合并后即最终提交信息）
- [ ] 单一目的，净改动不超过 400 行（超出已在“方案”中说明）
- [ ] 新增或修改的逻辑有对应测试，`make check` 全绿
- [ ] 文档已同步
- [ ] 未提交密钥、本地配置、调试输出
- [ ] 已自查 `gh pr diff`
