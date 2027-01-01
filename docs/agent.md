# Agent 能力与扩展

wzai 的 Agent 能力集中在统一运行时中：默认由 **Human Agent 插件**接入 wzai Bot，也可以通过 `bin/wzai core run` 直接运行内嵌的 **wzai Agent 核心**。

## 内置 Agent 能力

- **人格与对话**：`bot_config.toml` 中的人格、回复风格、上下文窗口；
- **长期记忆与笔记**：A_Memorix、会话历史、笔记工具（`note_*`），支持跨会话检索；
- **技能系统**：内置/插件技能索引与渐进式披露；
- **工具调用**：内置工具、电脑沙盒工具（`run_command`、`read_file`、`write_file`、`list_dir` 等，默认关闭）、MCP 工具、子代理；
- **回合中交互队列**：运行中收到的私聊/群聊提及消息或宿主补充输入会在下一次 planner 调用前以普通 `user` 消息注入，支持撤销与未消费消息回收；系统提示带隐藏 canary，正文或 reasoning 泄露时中止回合并仅返回兜底回复；工具重复卡死后执行一次无工具收尾回答；
- **WebUI 控制**：审批、任务队列、权限、配置可视化；
- **ACP 外接 Agent**：通过 `wzai/internal/agent` 与外部 ACP 协议 Agent 通信，支持多会话、权限策略、WebUI 审批、进程树清理；
- **实验性外接 Planner**：将指定聊天流的 Planner 请求转发给外部 ACP Agent，工具仍由本地运行时执行，上下文按增量持久化同步。

## Human Agent 插件

`human` 是 wzai 的原生常驻核心插件：默认随 `bin/wzai` 启动，与宿主共享同一部署目录、配置目录与生命周期。

```yaml
plugins:
  - system
  - help
  - human
plugin_configs:
  human:
    instance_dir: "."            # 默认即部署目录根
    disable_webui: false
    operators: ["stdin:stdin"]   # 或 onebotv11:<QQ号>
```

- `human` 不可通过 `enabled: false` 关闭，也不能热禁用、卸载或重载（这些操作会返回错误）；需要纯核心模式时使用 `bin/wzai core run`。仅在显式设置 `allow_headless: true` 时才允许跳过 human 启动。
- 宿主启动后会校验 human 服务处于运行状态，失败会直接退出并返回非 0。
- `instance_dir: "."` 表示 Human Agent 与内嵌核心共用部署目录根：配置在 `config/`，数据在 `data/`，日志在 `logs/`。旧 bot 布局的 `instance_dir: human` 仍兼容。
- `/api/health` 会聚合返回 `human`、`adapters`、`webui` 等运行状态；`human` 健康摘要中的 `agents` 字段汇报多 Agent 在线/路由/bot 在线状态。
- 修改 human 插件配置后需重启进程生效。

### 多 Agent 同时在线

同一进程可同时路由多个控制面 Agent（`agent_bots` 绑定不同 bot 到不同 Agent）。会话历史/记忆/笔记/触发器通过 `session_id` 的 `agent:<id>` 命名空间隔离；群级覆盖、群级模型与沙盒目标按事件解析出的 `AgentID` 生效；操作员权限按 Agent 隔离；SSH 沙盒目标按 Agent 分别维护目标表与默认目标。无 `AgentID` 的旧单 Agent 会话哈希保持兼容。边界与配置键详见 `docs/guide/configuration.md`。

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