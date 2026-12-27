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
- 首次 `wzai init` / `wzai start` 会自动从 [GitHub Releases](https://github.com/wzaidev/wzai/releases) 下载与 CLI 版本匹配的预编译运行时（单一二进制 `bin/wzai`），缓存到 `~/.wzai/runtime/<version>/<platform>-<arch>/`，**不需要安装 Go**；
- `wzai init` 只询问数据库（SQLite 默认 `data/wzai.db`，或 PostgreSQL DSN/分段连接参数）与 root 管理员账号（用户名默认 `root` + 必填密码）；模型 / API Key / 接入方式（适配器）/ Agent 在启动后登录 WebUI 后台配置。随后自动执行 `wzai core db migrate` 初始化数据库并执行 `wzai core auth bootstrap-root --username <name> --password-stdin` 创建 root 账号（`--skip-db` 或 `WZAI_SKIP_DB_INIT=1` 可跳过）；
- 支持 Windows / Linux / macOS 的 amd64 与 arm64。

## 方式二：从源码使用

环境要求：

- **Node.js 18+**（运行 CLI，无需 `npm install` 额外依赖）
- **Go 1.26+**（首次 `wzai init`/`wzai start` 会自动编译 `wzai/cmd/wzai` 到 `bin/wzai(.exe)` 并初始化数据库）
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
- 包含 `bin/wzai`（Windows 为 `bin/wzai.exe`）、`resources/`（prompts / locales）、`templates/`、`cli/`

解压后（Windows 示例）：

```powershell
cd wzai-v1.0.0-windows-amd64
node cli\bin\wzai.mjs init
# 或非交互：node cli\bin\wzai.mjs init --yes --root-password "你的root密码"
node cli\bin\wzai.mjs start
```

发布包内置预编译二进制，**不需要安装 Go**。

## 直接运行 Agent 核心

统一部署目录同时支持直接运行内嵌的 Agent 核心（不是另一套部署模式）：

```bash
# 在部署目录内，使用源码仓库或发布包根目录中的统一二进制
../wzai/bin/wzai core run
```

`wzai start` 始终默认启动 wzai Bot + Human Agent；只有旧版 core 布局（没有 `wzai.yaml`，只有根 `config/bot_config.toml` 与 `config/model_config.toml`）才会由 CLI 自动改用 `bin/wzai core run` 并注入 `WZAI_INSTANCE_DIR`。

## 环境变量

| 变量 | 作用 |
| --- | --- |
| `WZAI_REPO_ROOT` | 显式指定源码仓库/发布包根目录（一般无需设置） |
| `WZAI_DEPLOY_DIR` | 默认部署目录（当前目录下 `.wzai/`） |
| `WZAI_RESOURCE_DIR` | 覆盖 prompts / locales 资源目录（CLI 启动时会自动指向正确位置） |
| `WZAI_INSTANCE_DIR` | 覆盖 Agent 实例数据目录（仅旧 core 布局由 CLI 注入） |
| `WZAI_SKIP_DB_INIT` | 设为 `1` 时 `wzai init` 跳过运行时准备、数据库迁移与 root 创建（测试用） |
| `WZAI_DB_TYPE` / `WZAI_DATABASE_URL` | 运行时覆盖 `[database]` 的 `type` / `dsn` |
| `EDITOR` / `VISUAL` | `wzai config edit` 使用的编辑器 |