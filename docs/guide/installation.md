# 安装与发布包

## 方式一：npm 安装（推荐）

```bash
npm install -g @wzai/cli
wzai init
wzai start
```

也可以免安装直接运行：

```bash
npx @wzai/cli init
npx @wzai/cli start
```

- 只需要 **Node.js 18+**，CLI 零运行时依赖；
- npm 包装自带配置模板（`templates/`）与 prompts / locales 资源，可在任意目录执行；
- 首次 `wzai start` 会自动从 [GitHub Releases](https://github.com/wzaidev/wzai/releases) 下载与 CLI 版本匹配的预编译运行时（`wzai-bot` 与 `wzai`），缓存到 `~/.wzai/runtime/<version>/<platform>-<arch>/`，**不需要安装 Go**；
- 支持 Windows / Linux / macOS 的 amd64 与 arm64。

## 方式二：从源码使用

环境要求：

- **Node.js 18+**（运行 CLI，无需 `npm install` 额外依赖）
- **Go 1.26+**（首次 `wzai start` 会自动编译 `wzai-bot` / `wzai`）
- 可选：**pnpm**（仅重新构建 WebUI 前端时需要）

```bash
git clone https://github.com/wzaidev/wzai.git
cd wzai
node cli/bin/wzai.mjs init
node cli/bin/wzai.mjs start
```

也可以使用仓库根目录的 npm 脚本：

```bash
npm run wzai -- init
npm start
```

> CLI 本身零运行时依赖，不需要先执行 `npm install`。根 `package.json` 只是命令快捷入口。

## 方式三：GitHub Releases 发布包

每次推送 `v*` 标签，Actions 会自动构建各平台发布包、发布 npm 包并上传到 Releases：

- `wzai-<tag>-<os>-<arch>.zip` / `.tar.gz`
- 包含 `bin/wzai-bot`、`bin/wzai`、`resources/`（prompts / locales）、`templates/`、`cli/`

解压后（Windows 示例）：

```powershell
cd wzai-v1.0.0-windows-amd64
node cli\bin\wzai.mjs init --yes --provider deepseek --api-key sk-xxx
node cli\bin\wzai.mjs start
```

发布包内置预编译二进制，**不需要安装 Go**。

## 方式四：仅使用 wzai Agent 核心

如果不需要 IM 适配器，只运行核心 Agent：

```bash
wzai init --mode core --yes --provider deepseek --api-key sk-xxx
wzai start
```

核心的配置位于 `<部署目录>/config/bot_config.toml` 与 `model_config.toml`，实例数据位于 `<部署目录>/data`。

## 环境变量

| 变量 | 作用 |
| --- | --- |
| `WZAI_REPO_ROOT` | 显式指定源码仓库/发布包根目录（一般无需设置） |
| `WZAI_DEPLOY_DIR` | 默认部署目录（当前目录下 `.wzai/`） |
| `WZAI_RESOURCE_DIR` | 覆盖 prompts / locales 资源目录（CLI 启动时会自动指向正确位置） |
| `WZAI_INSTANCE_DIR` | 覆盖 Agent 实例数据目录（核心模式由 CLI 自动设置） |
| `EDITOR` / `VISUAL` | `wzai config edit` 使用的编辑器 |