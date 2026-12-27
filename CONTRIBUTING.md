# 贡献指南

感谢你愿意为 wzai 做出贡献！

## 开发环境

- Go 1.26+（`wzai/` 主模块与根模块）
- Node.js 18+（CLI 与文档，CLI 零运行时依赖）
- Python 3.10+（`scripts/verify_all.py` 与 `scripts/sync_agent_core.py`）
- 可选：pnpm（WebUI 前端构建）

```bash
git clone https://github.com/wzaidev/wzai.git
cd wzai
node cli/bin/wzai.mjs doctor
```

## 仓库结构与修改规则

- `wzai/` 是 wzai Bot 与 Agent 核心相关文件的**真源**；
- 根目录 `internal/`、`pkg/`、`prompts/`、`locales/`、`cmd/maibot/` 是同步镜像；
- 修改 Agent 核心后运行：

  ```bash
  python scripts/sync_agent_core.py
  ```

  不要直接手改根目录镜像文件；CI 的 drift-check 会检查两者一致性。
- CLI 在 `cli/`，文档站在 `docs/`，配置模板在 `templates/`。

## 提交规范（Gitmoji）

所有提交标题使用 **gitmoji** 风格：

```text
<emoji> <type>(<scope>): <subject>
```

示例：

- `✨ feat(cli): add setup wizard and launcher`
- `🐛 fix(agent): persist planner state on cancellation`
- `📝 docs: add vitepress documentation site`
- `👷 ci: add release workflow with tag commit notes`
- `♻️ refactor(core): simplify runtime configuration flow`
- `✅ test(cli): cover non-interactive initialization`
- `🔧 chore: update ignore rules`
- `⬆️ chore(deps): bump golang.org/x/text`

类型可参考 [gitmoji](https://gitmoji.dev/)：`feat` / `fix` / `docs` / `style` / `refactor` / `perf` / `test` / `build` / `ci` / `chore` / `revert`。仓库已提供 `.gitmessage`，可执行 `git config commit.template .gitmessage` 启用模板。

## 分支与 Pull Request

1. 从 `main` 创建分支：`feat/xxx`、`fix/xxx`、`docs/xxx`；
2. 保持改动聚焦，一个 PR 解决一件事；
3. 补齐行为测试（Go 用 `go test`，CLI 用 `node:test`）；
4. 更新相关文档（`docs/`、`README.md`、配置模板）；
5. 提交 PR 前确保验证通过：

   ```bash
   # CLI
   npm run cli:test
   npm run cli:check

   # 文档
   npm run docs:build

   # Go 全量门禁
   python scripts/verify_all.py --test-timeout 300s
   ```

6. 按 PR 模板填写变更说明与测试证据。

## 安全与隐私

- **不要提交** API Key、Token、Cookie、个人聊天记录、数据库文件、`.wzai/` 部署目录或构建产物；
- 提交日志/截图前先脱敏；
- 发现安全漏洞请按 [SECURITY.md](SECURITY.md) 私下报告，不要公开 Issue。

## 发布（维护者）

1. 更新 `cli/package.json` 与 `cli/src/constants.mjs` 中的版本号（必须与 tag 去掉 `v` 后一致，例如 tag `v1.0.1` 对应 `1.0.1`），并更新 `CHANGELOG.md`；
2. 在仓库 Secrets 中配置 `NPM_TOKEN`（npm 账号的 Automation 或 Granular Access Token，具有 `@wzai` 组织 / `@wzai/cli` 包发布权限）；
3. 打标签并推送：

```bash
git tag v1.0.1
git push origin v1.0.1
```

Release 工作流会自动校验版本、构建各平台发布包、生成基于 tag 间提交的发布说明并创建 GitHub Release，同时将 npm 包 `@wzai/cli` 发布到 npmjs（若该版本已存在则跳过）。

本地手动发布 npm 包：

```bash
cd cli
npm login
npm pack --dry-run   # 检查包内容
npm publish --access public
```
