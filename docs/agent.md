# Agent 能力与扩展

wzai-next 的 Agent 能力主要集中在 **Human Agent 插件**（完整模式）与 **Maisaka Agent 核心**（`core` 模式 / 根模块）中。

## 内置 Agent 能力

- **人格与对话**：`bot_config.toml` 中的人格、回复风格、上下文窗口；
- **长期记忆与笔记**：A_Memorix、会话历史、笔记工具（`note_*`），支持跨会话检索；
- **技能系统**：内置/插件技能索引与渐进式披露；
- **工具调用**：内置工具、电脑沙盒工具（`run_command`、`read_file`、`write_file`、`list_dir` 等，默认关闭）、MCP 工具、子代理；
- **WebUI 控制**：审批、任务队列、权限、配置可视化；
- **ACP 外接 Agent**：通过 `wzai/internal/agent` 与外部 ACP 协议 Agent 通信，支持多会话、权限策略、WebUI 审批、进程树清理；
- **实验性外接 Planner**：将指定聊天流的 Planner 请求转发给外部 ACP Agent，工具仍由本地运行时执行，上下文按增量持久化同步。

## Human Agent 插件

完整模式下 `wzai.yaml` 默认启用：

```yaml
plugins:
  - system
  - help
  - human
plugin_configs:
  human:
    enabled: true
    instance_dir: human
    disable_webui: false
    operators: ["stdin:stdin"]   # 或 onebotv11:<QQ号>
```

聊天中的 `.human ...` 系列管理命令（状态、任务、笔记、技能、记忆、提醒、审批等）详见运行时 `.human` 帮助。

## 实验性外接 Planner

在 `bot_config.toml` 的 `[agent]` 段配置：

```toml
[agent]
enabled = false                      # 外接 Planner 不需要开启独立 Agent 连接
planner_enabled = true
planner_sessions = ["你的真实聊天流 session_id"]
connection = "dsh"                   # dsh / dsh_desktop / custom
acp_command = "dsh"
acp_args = []
acp_cwd = ""
acp_model = ""
acp_timeout = 60.0
acp_turn_timeout = 600.0
acp_idle_timeout = 0.0
```

只有 `planner_enabled = true` **且**当前会话 ID 在 `planner_sessions` 中时才生效；连接失败直接报错，不回退内置 Planner。

外部 Planner 返回的正文或工具调用仍由本地运行时执行；成功的请求快照（`ACPPlannerSnapshot`）会被保存，用于滚动摘要复用同一会话前缀。

## 外接 ACP Agent（独立 Agent 队列）

将 `[agent] enabled = true` 后，Agent 工具（`agent_talk`、`agent_status`、`agent_cancel`、`agent_reset_session`、`agent_chats`、`agent_recent`）会提供给聊天模型，通过队列调度外部 ACP Agent。权限策略由 `acp_permission_policy` 控制（`approval_required` / `auto_accept_edits` / `full_access`）。

## 电脑沙盒工具

出于安全默认关闭。启用与 allowlist 配置见 `bot_config.toml` 的 `[computer]` 段；涉及命令执行的工具可配置审批模式（`[approval]`）。请只对可信模型/会话开启。
