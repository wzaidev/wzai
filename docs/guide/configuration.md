# 配置指南

## 部署目录结构

`wzai init` 默认在当前目录生成 `.wzai/`（也可以 `--dir <路径>` 指定任意位置）。无论是否使用 IM 适配器，都只生成这一套统一布局：

```text
.wzai/
├─ .wzai-meta.json              # 向导元数据（schema 2，mode: "wzai"，仅 dbType/rootUser 等非敏感信息）
├─ wzai.yaml                    # 框架配置（owners/adapters/plugins）；human.instance_dir: "."
├─ config/
│  ├─ bot_config.toml           # Human Agent / Agent 核心配置 + [database] 段
│  ├─ model_config.toml         # API Key / 模型（默认占位配置）
│  └─ core/
│     └─ access-control.json    # 核心访问控制默认配置
├─ data/
├─ logs/
├─ plugins/
└─ plugins_ext/
```

> 部署目录已经被 `.gitignore` 忽略，不要把它提交到仓库。初始化不再生成 `human/config` 或 `config/chat`。`.wzai-meta.json` 不保存 DSN、数据库密码、API Key 或 root 密码。

### 数据库配置（`[database]`）

`wzai init` 交互只询问数据库与 root 账号。SQLite 为默认（相对部署目录 `data/wzai.db`），PostgreSQL 可用 `--db postgres` 搭配 `--db-dsn` 或分段字段 `--db-host/--db-port/--db-user/--db-password/--db-name/--db-sslmode`（自动拼成 `postgres://...` DSN）。`config/bot_config.toml` 会写入：

```toml
# SQLite（默认）
[database]
type = "sqlite"
dsn = ""
sqlite_path = "data/wzai.db"

# 或 PostgreSQL
[database]
type = "postgres"
dsn = "postgres://user:pass@host:5432/wzai?sslmode=disable"
```

生成配置后，`init` 会在部署目录执行 `wzai core db migrate`，再执行 `wzai core auth bootstrap-root --username <rootUser> --password-stdin` 创建 root 账号（密码仅通过 stdin 传入）。任一步失败会以非 0 退出并保留已生成配置，修复后重试 `wzai start` 或 `wzai init --force`。`--skip-db` 或 `WZAI_SKIP_DB_INIT=1` 可跳过这些步骤，稍后运行 `wzai start` 或手动初始化。

兼容说明：旧版 bot 布局（`human/config/*.toml`、`human/data/`，`wzai.yaml` 中 `instance_dir: human`）与旧版 core 布局（没有 `wzai.yaml`，只有根 `config/bot_config.toml` 与 `config/model_config.toml`）仍可被 CLI 识别，`config show/validate/path/doctor/start` 均会按对应路径工作，不会破坏已有数据。

## 模型配置（model_config.toml）

向导不再询问模型；默认生成一份可加载的占位配置（统一部署位于 `<部署目录>/config/model_config.toml`），DeepSeek + `api_key = "your-api-key"`，启动后登录 WebUI 后台或编辑文件填写即可。若显式传入兼容参数 `--provider/--api-key/--model/--base-url` 则按对应预设生成：

```toml
[[api_providers]]
name = "DeepSeek"
base_url = "https://api.deepseek.com"
api_key = "your-api-key"
client_type = "openai"
auth_type = "bearer"
# ...

[[models]]
model_type = "llm"
model_identifier = "deepseek-chat"
name = "deepseek-chat"
api_provider = "DeepSeek"

[model_task_config.planner]
model_list = ["deepseek-chat"]
# ...
```

支持的预设：

| `--provider` | Base URL | 默认模型 | 是否需要 Key |
| --- | --- | --- | --- |
| `deepseek` | `https://api.deepseek.com` | `deepseek-chat` | 是 |
| `openai` | `https://api.openai.com/v1` | `gpt-4o-mini` | 是 |
| `openrouter` | `https://openrouter.ai/api/v1` | `openai/gpt-4o-mini` | 是 |
| `siliconflow` | `https://api.siliconflow.cn/v1` | `deepseek-ai/DeepSeek-V3` | 是 |
| `ollama` | `http://127.0.0.1:11434/v1` | `qwen2.5:7b` | 否（`auth_type = "none"`） |
| `custom` | 自定义 | 自定义 | 是 |

> 可选模型/任务档位（`model_task_config.*`）与原版配置保持兼容；只填一个模型时，未显式配置的任务会按回退规则复用它。

## wzai.yaml

向导默认生成的 `wzai.yaml` 示例（接入方式留空，`adapters: {}`，启动后后台配置）：

```yaml
prefix: "."
owners: []
admins: []
plugins:
  - system
  - help
  - human
plugins_dir: plugins
external_dir: plugins_ext
log_level: info
dedup: true
adapters: {}
plugin_configs:
  webui:
    enabled: true
    addr: "127.0.0.1:8080"
  human:
    enabled: true
    instance_dir: "."
    disable_webui: false
    ignore_self: true
    fetch_images: true
    operators: []
```

`instance_dir: "."` 表示 Human Agent 与内嵌核心的实例目录就是部署目录根：配置在 `config/`，数据在 `data/`，日志在 `logs/`。

兼容脚本仍可显式传 `--adapter stdin|onebot11-ws|onebot11-reverse` 按旧逻辑预置适配器，例如 `--adapter stdin` 会写入 `adapters: { stdin: {} }` 并把 `stdin` 设为 owner/operator；也可在 WebUI 后台添加适配器。

> `human` 是常驻核心插件：`enabled: false` 不再静默跳过而是启动报错，也不能热禁用/卸载/重载；纯核心模式请使用 `bin/wzai core run`。

接入 OneBot v11（正向 WS，wzai 连接 NapCat / Lagrange 等实现）：

```yaml
adapters:
  onebotv11:
    instances:
      - name: "main"
        protocol: "ws"
        host: "127.0.0.1"
        port: 3001
        token: ""
        reconnect: true
        reconnect_interval: 3000
```

反向 WS 时把 `protocol` 改为 `ws-reverse`，并配置 `path: "/onebot"`；然后在 OneBot 实现中填写对应的反向 WS 地址与 token。

## bot_config.toml（Human Agent / 核心）

常用字段：

| 字段 | 说明 |
| --- | --- |
| `[bot] nickname` | Bot 昵称 |
| `[bot] platform / qq_account` | 平台与账号标识（默认留空；显式 `--adapter` 时按接入方式填写） |
| `[http] host / port` | Human Agent WebUI 监听地址，默认 `127.0.0.1:8010` |
| `[database] type / dsn / sqlite_path` | 数据库后端（SQLite 默认 / PostgreSQL）与连接信息 |
| `[agent] ...` | 外接 ACP Agent / 实验性外接 Planner 配置 |
| `[security.tool_levels]` | 工具权限等级（`open` / `operator` / `admin`） |
| `[computer]` | 电脑沙盒工具开关与 allowlist（默认关闭） |

## WebUI 与账号

- **wzai WebUI**（`127.0.0.1:8080`）：插件、适配器、框架配置管理，以及模型 / API Key / 模型服务商、Agent 等后台配置。使用 `wzai init` 时填写的 root 用户名与密码登录（`init` 已通过 `core auth bootstrap-root` 创建该全局管理员账号；root 密码不写入任何配置文件）。
- **Human Agent WebUI**（`127.0.0.1:8010`）：Persona、记忆、技能、审批、任务队列等 Agent 可视化面板。
- 不需要 WebUI 时可在初始化时追加 `--no-webui --no-human-webui`。

## 配置校验与热重载

- `node cli/bin/wzai.mjs config validate`：检查文件是否存在、TOML 括号配对、API Key 占位符等；
- `node cli/bin/wzai.mjs doctor`：额外检查 Node/Go、资源目录、二进制、端口占用；
- 运行中的服务支持监听 `bot_config.toml` / `model_config.toml` / `wzai.yaml` 变更并热重载。

注意：`your-api-key` 是占位符，未替换时模型调用会失败，但服务可以正常启动用于进入 WebUI 修改配置。