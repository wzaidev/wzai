# 安装与发布包

## 方式一：从源码使用（推荐）

环境要求：

- **Node.js 18+**（运行 CLI，无需 `npm install` 额外依赖）
- **Go 1.26+**（首次 `wzai start` 会自动编译 `wzai-bot` / `maisaka`）
- 可选：**pnpm**（仅重新构建 WebUI 前端时需要）

```bash
git clone https://github.com/wzaidev/wzai-next.git
cd wzai-next
node cli/bin/wzai.mjs init
node cli/bin/wzai.mjs start
```

也可以使用仓库根目录的 npm 脚本：

```bash
npm run wzai -- init
npm start
```

> CLI 本身零运行时依赖，不需要先执行 `npm install`。根 `package.json` 只是命令快捷入口。

## 方式二：GitHub Releases 发布包

每次推送 `v*` 标签，Actions 会自动构建各平台发布包并上传到 Releases：

- `wzai-next-<tag>-<os>-<arch>.zip` / `.tar.gz`
- 包含 `bin/wzai-bot`、`bin/maisaka`、`resources/`（prompts / locales）、`templates/`、`cli/`

解压后（Windows 示例）：

```powershell
cd wzai-next-v1.0.0-windows-amd64
node cli\bin\wzai.mjs init --yes --provider deepseek --api-key sk-xxx
node cli\bin\wzai.mjs start
```

发布包内置预编译二进制，**不需要安装 Go**。

## 方式三：仅使用 Maisaka Agent 核心

如果不需要 IM 适配器，只运行核心 Agent：

```bash
node cli/bin/wzai.mjs init --mode core --yes --provider deepseek --api-key sk-xxx
node cli/bin/wzai.mjs start
```

核心的配置位于 `<部署目录>/config/bot_config.toml` 与 `model_config.toml`，实例数据位于 `<部署目录>/data`。

## 环境变量

| 变量 | 作用 |
| --- | --- |
| `WZAI_REPO_ROOT` | 显式指定仓库/发布包根目录（全局安装 CLI 或从其他目录运行时使用） |
| `WZAI_DEPLOY_DIR` | 默认部署目录（默认 `<项目根>/.wzai`，交互启动后为 `./.wzai`） |
| `WZAI_RESOURCE_DIR` | 覆盖 prompts / locales 资源目录（CLI 启动时会自动指向正确位置） |
| `WZAI_INSTANCE_DIR` | 覆盖 Agent 实例数据目录（CLI 启动时自动设置） |
| `EDITOR` / `VISUAL` | `wzai config edit` 使用的编辑器 |
