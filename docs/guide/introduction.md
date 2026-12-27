# 项目简介

**wzai-next** 是一个集成了 **wzai Bot** 与 **Maisaka Agent** 的智能聊天/自主 Agent 项目。

- **wzai Bot**（`wzai/`）：基于 Go 的聊天机器人框架，提供插件系统、命令/权限、账号体系、内置 WebUI、OneBot v11 / stdin 适配器。
- **Human Agent 插件**：把 Maisaka Agent 内核以插件形式接入 wzai Bot，让聊天会话拥有记忆、笔记、技能、工具调用、子代理等能力。
- **Maisaka Agent 核心**（根模块镜像）：可独立运行的核心 Agent，支持模型调度、上下文压缩、工具沙盒、MCP、ACP 外接 Agent、实验性外接 Planner。
- **WebUI 前端**（`frontend/`）：Vben Admin 5 界面，已内嵌进 wzai 二进制。

## 两种运行模式

| 模式 | 适合谁 | 启动入口 | WebUI |
| --- | --- | --- | --- |
| `bot`（完整模式，默认） | 想直接接入 QQ / 控制台聊天、使用插件与管理界面 | `wzai-bot` | wzai WebUI `127.0.0.1:8080`（可关）<br>Human Agent WebUI `127.0.0.1:8010`（可关） |
| `core` | 只需要 Maisaka Agent 核心，不接入 IM | `maisaka` | Agent WebUI `127.0.0.1:8010` |

> 两种模式都可以在 `wzai init` 时选择，无需手动拼接配置文件。

## 为什么需要 CLI

此前配置分散在 `wzai.yaml`、`config/chat/*.json`、`human/config/bot_config.toml`、`model_config.toml` 多处，初学者很难知道先改哪个、怎么启动、如何确认配置是否正确。

现在统一由 `wzai` CLI 负责：

1. **`wzai init`**：开箱向导，按问题生成所有必需配置；
2. **`wzai start`**：按需自动编译 Go 二进制并启动，自动设置 `WZAI_RESOURCE_DIR` / `WZAI_INSTANCE_DIR`；
3. **`wzai doctor`**：检查环境、配置文件、资源目录、端口；
4. **`wzai config`**：查看（API Key 脱敏）、校验、编辑配置；
5. **`wzai build`**：手动编译二进制，可选构建前端。

## 下一步

- [安装与发布包](/guide/installation)
- [五分钟快速开始](/guide/quick-start)
- [配置指南](/guide/configuration)
