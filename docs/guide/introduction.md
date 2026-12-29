# 项目简介

**wzai** 是一个集成了 **wzai Bot** 与 **wzai Agent** 的统一运行时：单个二进制 `bin/wzai`，一套部署目录，开箱即用。

- **wzai Bot**（`wzai/`）：基于 Go 的聊天机器人框架，提供插件系统、命令/权限、账号体系、内置 WebUI、内置 OneBot v11 / stdin 适配器，以及可选的外置适配器插件（18 个 AstrBot 协议适配器移植 + gooq QQ PC 协议，由 wzaidev/wzai-official-extras 发布，可在 WebUI 插件市场一键安装；核心仓库只保留插件/适配器抽象层与 ABI）。
- **Human Agent 插件**：把 Agent 内核以插件形式接入 wzai Bot，让聊天会话拥有记忆、笔记、技能、工具调用、子代理等能力。
- **内嵌 Agent 核心**：同一二进制内置 Agent 核心，支持模型调度、上下文压缩、工具沙盒、MCP、ACP 外接 Agent、实验性外接 Planner。
- **WebUI 前端**（`frontend/`）：Vben Admin 5 界面，已内嵌进 wzai 二进制。

## 单一运行时

| 启动方式 | 说明 | WebUI |
| --- | --- | --- |
| `wzai start`（默认） | 启动 wzai Bot + Human Agent（Agent 核心已内嵌） | wzai WebUI `127.0.0.1:8080`（可关）<br>Human Agent WebUI `127.0.0.1:8010`（可关） |
| `bin/wzai core run` | 高级用法：直接运行原 Agent 核心 | Agent WebUI `127.0.0.1:8010` |

`wzai init` 只询问数据库（SQLite / PostgreSQL）与 root 管理员账号，只生成一套统一部署目录，并初始化数据库、创建 root 账号；模型服务商 / API Key / 接入方式（适配器）/ Agent 等在启动后登录 WebUI 后台配置。`wzai start` 始终通过 `bin/wzai` 启动。旧版 bot / core 部署布局仍可被 CLI 自动识别并兼容启动，但不再是独立的初始化模式。

## 为什么需要 CLI

此前配置分散在 `wzai.yaml`、`config/bot_config.toml`、`config/model_config.toml` 多处，初学者很难知道先改哪个、怎么启动、如何确认配置是否正确。

现在统一由 `wzai` CLI 负责：

1. **`wzai init`**：开箱向导，只问数据库与 root 账号，生成统一部署目录与配置，执行 `core db migrate` 与 `core auth bootstrap-root`；
2. **`wzai start`**：按需自动编译 `bin/wzai` 并启动，自动设置 `WZAI_RESOURCE_DIR`；
3. **`wzai doctor`**：检查环境、配置文件、资源目录、端口；
4. **`wzai config`**：查看（API Key 脱敏，显示数据库类型与 root 账号）、校验、编辑配置；
5. **`wzai build`**：手动编译 `bin/wzai`，可选构建前端。

## 下一步

- [安装与发布包](/guide/installation)
- [五分钟快速开始](/guide/quick-start)
- [配置指南](/guide/configuration)