# Changelog

本项目的所有重要变更都会记录在此文件。格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)，提交遵循 gitmoji 风格。

## [Unreleased]

### ✨ Added

- 开箱即用 CLI（`cli/`，Node.js ESM 零运行时依赖）：`init` 交互向导、`start` 自动编译与启动、`doctor` 诊断、`config show/validate/edit/path/wizard`、`build`、`docs`；
- 非交互初始化：`wzai init --yes --provider ... --api-key ... --adapter ...`；
- VitePress 文档站（`docs/`）：快速开始、配置指南、CLI 参考、Agent 能力、开发与排查文档；
- 仓库工程化：MIT License、贡献指南、行为准则、安全策略、Issue/PR 模板、Dependabot、CI / Docs / Release 工作流；
- 推送 `v*` 标签自动跨平台编译 `wzai-bot` 与 `maisaka`、打包发布包与 CLI tarball，并以 tag 间提交记录生成发布说明；
- 配置模板目录 `templates/`，内置 Agent / Human Agent / 外接 Planner / ACP 外接 Agent 等能力。

### 🔧 Changed

- 整理工作区：移除本地开发笔记、迁移脚本、运行数据库与个人示例配置；新增忽略规则避免运行数据与密钥进入仓库；
- `wzai examples` 与默认聊天配置改为中性、可直接使用的模板。

## [1.0.0] - 2026-12-27

- 🎉 初始公开版本。
