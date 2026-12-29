# 配置字段参考

## `model_config.toml`

统一部署位于 `<部署目录>/config/model_config.toml`（旧 bot 布局位于 `human/config/model_config.toml`）。

### `[[api_providers]]`

| 字段 | 说明 |
| --- | --- |
| `name` | 提供方名称（模型的 `api_provider` 要与之匹配） |
| `base_url` | OpenAI 兼容接口地址 |
| `api_key` | API Key（Ollama / `auth_type = "none"` 时可为空） |
| `client_type` | 默认 `openai` |
| `auth_type` | `bearer` / `none` 等 |
| `auth_header_name` / `auth_header_prefix` | 鉴权头（默认 `Authorization` / `Bearer`） |
| `max_retry` / `timeout` / `retry_interval` | 重试与超时 |

### `[[models]]`

| 字段 | 说明 |
| --- | --- |
| `model_type` | `llm` 等 |
| `model_identifier` | 服务商侧的模型 ID |
| `name` | 本地模型名（任务配置中引用此名称） |
| `api_provider` | 对应 `api_providers.name` |
| `context_length` | 上下文窗口（token），用于 token 级上下文压缩阈值 |
| `visual` / `extra_params` | 视觉能力与附加参数 |

### `[model_task_config.*]`

`web_search` / `replyer` / `planner` / `memory` / `utils` / `learner` / `fast_model` / `emoji` / `vlm` / `voice` / `embedding` / `image_embedding`。

每个任务包含 `model_list`、`max_tokens`、`temperature`、`selection_strategy`、`hard_timeout`。`model_list` 为空时按回退规则使用 `utils` 或所有 `llm` 模型。

## `bot_config.toml` 常用段

统一部署位于 `<部署目录>/config/bot_config.toml`（旧 bot 布局位于 `human/config/bot_config.toml`）。

| 段 | 说明 |
| --- | --- |
| `[bot]` | 昵称、平台、账号 |
| `[personality]` | 人格、行为风格、回复风格 |
| `[chat]` | 上下文窗口、回复时机、压缩摘要上限 |
| `[http]` | Human Agent WebUI 监听地址（默认 `127.0.0.1:8010`） |
| `[database]` | 数据库类型 `sqlite` / `postgres`、`dsn`、`sqlite_path` 与连接池默认值（`init` 只询问数据库与 root 账号，PostgreSQL DSN 含密码时仅保存在本地配置） |
| `[agent]` | ACP 外接 Agent / 实验性外接 Planner 配置 |
| `[computer]` | 电脑沙盒工具（默认关闭）与 allowlist |
| `[approval]` | 命令审批模式（`ask` / `yolo` / `allowlist` / `deny`） |
| `[security.tool_levels]` | 工具权限分级覆盖 |
| `[mcp]` | MCP 客户端配置 |

## `wzai.yaml`

| 字段 | 说明 |
| --- | --- |
| `prefix` | 命令前缀（`.` 表示 `.human`、`.help` 等） |
| `owners` / `admins` | 主人 / 管理员用户 ID 列表 |
| `plugins` | 启用的内置插件（`system`、`help`、`human` 等） |
| `plugins_dir` / `external_dir` | 插件与外部动态库目录 |
| `dedup` | 跨适配器/账号去重 |
| `adapters` | 适配器实例配置（内置 `stdin`、`onebotv11`，以及放置外置插件后的可选 `gooq` 等）；`init` 默认 `{}`，由后台配置或显式 `--adapter` 预置；外置 `gooq` 需配置 signer 地址与 token，详见配置指南 |
| `plugin_configs.webui` | wzai WebUI 开关与监听地址（默认 `:8080`） |
| `plugin_configs.human` | Human Agent 常驻插件配置：实例目录（默认 `"."`）、WebUI、限流/触发、管理员 operators；不可通过 `enabled: false` 关闭，也不支持热卸载/重载 |

## 环境变量

| 变量 | 说明 |
| --- | --- |
| `WZAI_INSTANCE_DIR` | Agent 实例目录（`config/data/logs`）；CLI 仅在启动旧 core 布局时注入 |
| `WZAI_RESOURCE_DIR` | prompts / locales 资源目录 |
| `WZAI_REPO_ROOT` | CLI 项目根目录 |
| `WZAI_DEPLOY_DIR` | CLI 默认部署目录 |
| `WZAI_SKIP_DB_INIT` | 设为 `1` 时 `wzai init` 跳过运行时准备、数据库迁移与 root 创建（测试用） |
| `WZAI_DB_TYPE` / `WZAI_DATABASE_URL` | 运行时覆盖 `[database]` 的 `type` / `dsn` |
| `WZAI_DEBUG` | CLI 出错时打印堆栈 |

> 更完整的历史字段与兼容说明可参考各配置文件内的注释；`wzai init` 生成的模板会随仓库一起维护。