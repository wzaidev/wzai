# 项目简介

**wzai** 是一个集成了 **wzai Bot** 与 **wzai Agent** 的统一运行时：单个二进制 `bin/wzai`，一套部署目录，开箱即用。

- **wzai Bot**（`wzai/`）：基于 Go 的聊天机器人框架，提供插件系统、命令/权限、账号体系、内置 WebUI、OneBot v11 / stdin 适配器。
- **Human Agent 插件**：把 Agent 内核以插件形式接入 wzai Bot，让聊天会话拥有记忆、笔记、技能、工具调用、子代理等能力。
- **内嵌 Agent 核心**：同一二进制内置 Agent 核心，支持模型调度、上下文压缩、工具沙盒、MCP、ACP 外接 Agent、实验性外接 Planner。
- **WebUI 前端**（`frontend/`）：Vben Admin 5 界面，已内嵌进 wzai 二进制。

## 单一运行时

| 启动方式 | 说明 | WebUI |
| --- | --- | --- |
| `wzai start`（默认） | 启动 wzai Bot + Human Agent（Agent 核心已内嵌） | wzai WebUI `127.0.0.1:8080`（可关）<br>Human Agent WebUI `127.0.0.1:8010`（可关） |
| `bin/wzai core run` | 高级用法：直接运行原 Agent 核心 | Agent WebUI `127.0.0.1:8010` |

`wzai init` 不再询问运行模式，只生成一套统一部署目录；`wzai start` 始终通过 `bin/wzai` 启动。旧版 bot / core 部署布局仍可被 CLI 自动识别并兼容启动，但不再是独立的初始化模式。

## 为什么需要 CLI

此前配置分散在 `wzai.yaml`、`config/chat/*.json`、`config/bot_config.toml`、`config/model_config.toml` 多处，初学者很难知道先改哪个、怎么启动、如何确认配置是否正确。

现在统一由 `wzai` CLI 负责：

1. **`wzai init`**：开箱向导，按问题生成统一部署目录与全部必需配置；
2. **`wzai start`**：按需自动编译 `bin/wzai` 并启动，自动设置 `WZAI_RESOURCE_DIR`；
3. **`wzai doctor`**：检查环境、配置文件、资源目录、端口；
4. **`wzai config`**：查看（API Key 脱敏）、校验、编辑配置；
5. **`wzai build`**：手动编译 `bin/wzai`，可选构建前端。

## 下一步

- [安装与发布包](/guide/installation)
- [五分钟快速开始](/guide/quick-start)
- [配置指南](/guide/configuration)