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
wzai init          # 交互式向导，生成统一的 .wzai/ 部署目录
wzai start         # 校验配置并启动 wzai 运行时（Bot + Human Agent）；npm 安装版首次会下载预编译运行时
wzai doctor        # 环境 / 配置 / 端口诊断
wzai config show   # 查看配置（API Key 脱敏）
```

`init` 只询问必要选项（模型服务商、API Key、接入方式；OneBot 再问管理员 QQ），其余使用默认值，并自动准备运行时、初始化 SQLite 数据库 `data/wzai.db`（`--skip-db` 可跳过）。

部署目录只包含一套配置：`wzai.yaml`（`plugin_configs.human.instance_dir: "."`）、`config/bot_config.toml`、`config/model_config.toml`、`config/core/access-control.json`、`data/`、`logs/`、`plugins/`、`plugins_ext/`。运行时只有单个二进制 `bin/wzai`：默认启动 Bot + Human Agent，`bin/wzai core run` 可直接运行内嵌 Agent 核心；旧 bot / core 部署布局仍可被自动识别并兼容启动。`--mode` 已不再需要（传入旧参数会被忽略，仍生成统一布局）。

源码仓库用法：

```bash
node cli/bin/wzai.mjs init
node cli/bin/wzai.mjs start
```

从源码运行时首次 `init`/`start` 需要 Go 1.26+ 自动编译；npm 安装版首次 `init`/`start` 会从 GitHub Releases 下载对应平台的预编译运行时（Windows / Linux / macOS，amd64 / arm64）到 `~/.wzai/runtime/`，无需安装 Go。`init` 会同时执行 `wzai core db migrate` 初始化 SQLite 数据库；可用 `--skip-db` 跳过。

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

[MIT + No Capture License (MITNC-1.1)](https://github.com/wzaidev/wzai/blob/main/LICENSE) — Source-Available License (Not OSI Open Source)。Copyright © 2026 wzaidev。
