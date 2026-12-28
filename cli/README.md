# @wzai/cli

[wzai](https://github.com/wzaidev/wzai) 的官方开箱即用命令行工具（命令 `wzai`）：配置向导、启动器、诊断与构建助手。零运行时依赖（Node.js 18+，ESM）。

## 安装

```bash
npm install -g @wzai/cli
# 或免安装直接运行
npx @wzai/cli init
```

## 快速开始

```bash
wzai init          # 交互式向导：只问数据库 + root 账号，生成 .wzai/ 并初始化数据库
wzai start         # 校验配置并启动 wzai 运行时（Bot + Human Agent）；npm 安装版首次会下载预编译运行时
wzai doctor        # 环境 / 配置 / 端口诊断
wzai config show   # 查看配置（API Key 脱敏；显示数据库与 root 账号）
```

`init` 只询问数据库与 root 管理员账号：

- **数据库**：SQLite（默认，路径 `data/wzai.db`）或 PostgreSQL（DSN，或 host/port/user/password/dbname/sslmode 分段填写后拼成 `postgres://...` DSN）。
- **root 账号**：用户名（默认 `root`）与必填密码。非交互用 `--yes --root-password <密码>`；密码只通过 stdin 传给 `core auth bootstrap-root`，不写入配置、日志或 meta。

模型服务商、API Key、模型、接入方式（适配器）与 Agent 参数不再在向导中询问，默认生成占位 `model_config.toml`（DeepSeek + `your-api-key`）与 `adapters: {}`，启动后登录 WebUI 后台配置即可。兼容 flags（`--provider`、`--api-key`、`--model`、`--base-url`、`--adapter`、`--owner`、`--nickname`、`--bot-port`、`--human-port`、`--no-webui`、`--no-human-webui`、`--ws-*` 等）仍可用；`--api-key` 不会当作 root 密码。

数据库相关 flags：`--db sqlite|postgres`、`--sqlite-path <path>`、`--db-dsn <DSN>`、`--db-host`、`--db-port`、`--db-user`、`--db-password`、`--db-name`、`--db-sslmode`。默认 SQLite 写入 `[database] type = "sqlite"` 与 `sqlite_path`；PostgreSQL 写入 `type = "postgres"` 与转义后的 `dsn`。`--skip-db` 或环境变量 `WZAI_SKIP_DB_INIT=1` 可跳过运行时准备、`core db migrate` 与 root bootstrap（稍后运行 `wzai start` 或手动初始化）。

部署目录只包含一套配置：`wzai.yaml`（`plugin_configs.human.instance_dir: "."`，默认 `adapters: {}`）、`config/bot_config.toml`（含 `[database]`）、`config/model_config.toml`、`config/core/access-control.json`、`data/`、`logs/`、`plugins/`、`plugins_ext/`；不再生成 `human/config`、`config/chat`。`.wzai-meta.json` schema 2 只记录 `dbType`、`rootUser` 等非敏感信息，不保存 DSN / root 密码。运行时只有单个二进制 `bin/wzai`：默认启动 Bot + Human Agent，`bin/wzai core run` 可直接运行内嵌 Agent 核心；旧 bot / core 部署布局仍可被自动识别并兼容启动。`--mode` 已不再需要（传入旧参数会被忽略，仍生成统一布局）。

源码仓库用法：

```bash
node cli/bin/wzai.mjs init
node cli/bin/wzai.mjs start
```

从源码运行时首次 `init`/`start` 需要 Go 1.26+ 自动编译；npm 安装版首次 `init`/`start` 会从 GitHub Releases 下载对应平台的预编译运行时（Windows / Linux / macOS，amd64 / arm64）到 `~/.wzai/runtime/`，无需安装 Go。`init` 生成配置后会先在部署目录执行 `wzai core db migrate`，再执行 `wzai core auth bootstrap-root --username <rootUser> --password-stdin` 创建 root 账号；失败时非 0 退出但保留已生成的配置，修复后重试 `wzai start` 或 `wzai init --force` 即可。

完整参数、配置指南与常见问题见 [文档站](https://wzaidev.github.io/wzai/) 或仓库根目录 `README.md`。

## 开发

```bash
node --test cli/test/*.test.mjs
node --check cli/bin/wzai.mjs
npm pack --dry-run
```

发布前 `prepack` 会自动将仓库的 `templates/`、`wzai/prompts` 与 `wzai/locales` 打包进 npm 包，`postpack` 清理临时目录。

npm 发布配置（`cli/package.json`）：

- `name`: `@wzai/cli`（`@wzai` 组织）
- `bin`: `wzai`
- `publishConfig`: `{ "access": "public", "registry": "https://registry.npmjs.org/" }`

维护者发布：

```bash
cd cli
npm login
npm publish --access public
```

## License

[GNU AGPL v3.0 or later with Additional Terms](https://github.com/wzaidev/wzai/blob/main/LICENSE)（`SPDX-License-Identifier: AGPL-3.0-or-later`）。Copyright © 2026 wzaidev。
