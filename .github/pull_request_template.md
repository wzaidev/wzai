## 变更说明

<!-- 这个 PR 解决了什么问题？做了什么改动？ -->

- 关联 Issue：Closes #

## 变更类型

- [ ] ✨ feat：新功能
- [ ] 🐛 fix：缺陷修复
- [ ] ♻️ refactor：重构（不改变行为）
- [ ] 📝 docs：文档
- [ ] ✅ test：测试
- [ ] 👷 ci / 🔧 chore：构建、CI、杂项

## 验证

<!-- 请附上实际运行的命令与结果；不要只写“已测试” -->

- [ ] `npm run cli:test`（涉及 CLI 时）
- [ ] `npm run docs:build`（涉及文档时）
- [ ] `npm run verify` 或 `python scripts/verify_all.py --test-timeout 300s`（涉及 Go 时）
- [ ] 若修改了 `wzai/` 中 Agent 核心真源，已执行 `python scripts/sync_agent_core.py` 同步根模块镜像

```text
（粘贴关键测试输出）
```

## 检查清单

- [ ] 提交标题遵循 gitmoji 风格（例如 `✨ feat(cli): add setup wizard`）
- [ ] 没有提交密钥、Token、本地运行数据（`.wzai/`、`data/`、`*.db`）或构建产物
- [ ] 已同步更新相关文档 / 配置模板
- [ ] 变更向后兼容，或在说明中明确写出破坏性变更
