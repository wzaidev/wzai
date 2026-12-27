# Changelog

本项目的所有重要变更都会记录在此文件。格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)，提交遵循 gitmoji 风格。

## [Unreleased]

## [1.1.0] - 2026-12-27

### ✨ Added

- 统一运行时：单二进制 `bin/wzai` 默认启动 Bot + Human Agent，`wzai core run/config/db/plugin` 提供原核心子命令；
- CLI 不再区分 bot/core 模式，统一生成根布局部署目录（`wzai.yaml`、`config/`、`data/`、`logs/`），旧 bot/core 布局只读兼容；
- `human` 原生常驻插件：启动即校验运行状态，禁止禁用/热卸载/热重载，`/api/health` 聚合 human、adapters、WebUI 状态，修复 human YAML 整数配置解析，宿主支持真正重启（退出码 42），默认实例目录改为部署根 `"."`；
- Go 内部 `maisaka` 包重命名为 `wzai`（`wzai/internal/wzai`），可见日志/标题/系统提示统一为 wzai；
- npm 包升级为 `@wzai/cli@1.1.0`（命令 `wzai`），版权归 `wzaidev`；
- 清理已废弃的 `config/chat/*.json` 默认配置。

### ✨ Added（历史）

- 开箱即用 CLI（`cli/`，Node.js ESM 零运行时依赖）：`init` 交互向导、`start` 自动编译与启动、`doctor` 诊断、`config show/validate/edit/path/wizard`、`build`、`docs`；
- 非交互初始化：`wzai init --yes --provider ... --api-key ... --adapter ...`；
- VitePress 文档站（`docs/`）：快速开始、配置指南、CLI 参考、Agent 能力、开发与排查文档；
- 仓库工程化：贡献指南、行为准则、安全策略、Issue/PR 模板、Dependabot、CI / Docs / Release 工作流；
- 发布 npm 包 [`@wzai/cli`](https://www.npmjs.com/package/@wzai/cli)（命令 `wzai`）：`npm install -g @wzai/cli` 或 `npx @wzai/cli` 即可初始化与启动；npm 包自带模板/prompts/locales，首次启动自动下载对应版本预编译运行时（无需 Go）；
- 推送 `v*` 标签自动跨平台编译 `wzai-bot` 与 `wzai` 核心、打包发布包与 CLI tarball、发布 npm 包 `@wzai/cli`（配置 `NPM_TOKEN` 时），并以 tag 间提交记录生成发布说明；
- 统一品牌名称为 **wzai**（清理 `wzai-next`、`Maisaka` 等旧称），npm 包名改为 `@wzai/cli`；
- 配置模板目录 `templates/`，内置 Agent / Human Agent / 外接 Planner / ACP 外接 Agent 等能力。

### 🔧 Changed

- 仓库地址更名为 https://github.com/wzaidev/wzai ，文档站同步迁移至 https://wzaidev.github.io/wzai/ ；
- 许可证改为 **MIT + No Capture License (MITNC-1.1)**（`SPDX-License-Identifier: LicenseRef-MITNC-1.1`，Source-Available，非 OSI 开源；含 Claude-GPL 条件与 Excluded Party / Excluded Uses 限制）；
- 整理工作区：移除本地开发笔记、迁移脚本、运行数据库与个人示例配置；新增忽略规则避免运行数据与密钥进入仓库；
- `wzai examples` 与默认聊天配置改为中性、可直接使用的模板。

## [1.0.0] - 2026-12-27

- 🎉 初始公开版本。
