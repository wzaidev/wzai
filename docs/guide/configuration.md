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

向导不再询问模型；默认生成一份可加载的占位配置（统一部署位于 `<部署目录>/config/model_config.toml`，旧 bot 布局兼容 `<部署目录>/human/config/model_config.toml`），DeepSeek + `api_key = "your-api-key"`，启动后登录 WebUI 后台或编辑文件填写即可。若显式传入兼容参数 `--provider/--api-key/--model/--base-url` 则按对应预设生成：

### WebUI 一站式添加供应商（推荐）

登录 WebUI 后打开控制面 **「模型与供应商」**（`/control/models`，需要 `ai` / `config` / `admin` 权限或 root），点击「添加供应商」即可按向导完成：

1. **选择预设**：内置 DeepSeek、OpenAI、Anthropic（原生协议 + prompt caching）、Google Gemini、OpenRouter、SiliconFlow、Ollama（本地无需 Key）、Moonshot/Kimi、智谱 GLM、通义千问 DashScope、Groq、Mistral、xAI Grok、自定义 OpenAI 兼容，自动填充 Base URL / `client_type` / 鉴权方式等，可随时修改；
2. **填写密钥**：支持一次粘贴多行 `api_keys`（自动 trim/去重），多 Key 会自动轮换与按 `key_cooldown` 冷却；已保存密钥只显示掩码和数量，不会回显完整 Key，掩码也不会覆盖真实 Key；编辑时可留空保留旧 Key 或勾选「清空已保存密钥」后替换；
3. **测试并拉取模型**：保存前即可调用 `POST /api/model/providers/test` 测试连通性并获取模型列表（支持复测已保存但未重新输入 Key 的供应商），显示延迟/模型数和错误信息（错误会脱敏）；
4. **选择模型并绑定角色**：勾选要添加的模型（可手动输入模型 ID），设置默认主模型并默认绑定 `planner / replyer / utils / fast_model`（可改）；页面还提供模型列表与 12 个任务角色绑定（策略、温度、`max_tokens`、`hard_timeout`、`first_token_timeout`）的独立编辑；
5. **保存即生效**：`POST /api/model/providers` 原子写入 `model_config.toml`（临时文件 + fsync + rename，权限 0600）并通过运行时桥接热重载 LLM 管理器，无需重启；也支持在页面点击「重新加载配置」重新读取磁盘文件。

控制面 API（均挂 `PermAI` 权限）：

| 方法与路径 | 说明 |
| --- | --- |
| `GET /api/model/config` | 读取当前模型配置可编辑视图（`providers` / `models` / `tasks` / `stats`，密钥仅 `has_api_key` / `key_count` / `key_masks`） |
| `GET /api/model/presets` | 内置供应商预设（供前端向导使用，不联网） |
| `POST /api/model/providers/test` | 测试连通性并拉取模型列表（不落盘；未提供新 Key 且同名已保存时复用已保存 Key） |
| `POST /api/model/providers` | 原子 upsert 供应商 + 可选模型 + 可选任务绑定（支持 `models` / `bind_tasks` / `bind_primary_model`），保存并热重载 |
| `DELETE /api/model/providers/{name}` | 删除供应商及其模型并解除任务引用（至少保留一个供应商） |
| `POST /api/model/models`、`DELETE /api/model/models/{name}` | 单个模型 upsert / 删除（删除时清理任务引用） |
| `PUT /api/model/tasks/{task}` | 更新任务绑定（`model_list` / `max_tokens` / `temperature` / `selection_strategy` / `hard_timeout` / `first_token_timeout`） |
| `POST /api/model/reload` | 重新从磁盘读取 `model_config.toml` 并热重载，返回最新配置 |

> 旧的「AI 服务」（`/system/ai`）页面管理的是插件级 AI 实例；`model_config.toml` 的供应商 / 模型 / 任务角色请使用 `/control/models`。保存时若运行时热重载失败，配置仍已写入磁盘，响应会带 `reload_error`，文件监视器或「重新加载配置」仍可使其生效。

CLI 兼容参数按对应预设生成：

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
| `anthropic`（WebUI 预设） | `https://api.anthropic.com` | `claude-sonnet-4-5` | 是（`client_type = "anthropic"`，`x-api-key`） |
| `gemini`（WebUI 预设） | `https://generativelanguage.googleapis.com/v1beta` | `gemini-2.5-flash` | 是（`client_type = "gemini"`） |

> WebUI 向导使用的完整预设列表还包含 Moonshot/Kimi、智谱 GLM、通义千问 DashScope、Groq、Mistral、xAI Grok 等，详见 `GET /api/model/presets`。

> 可选模型/任务档位（`model_task_config.*`）与原版配置保持兼容；只填一个模型时，未显式配置的任务会按回退规则复用它。

### 模型调用可靠性与协议选项

`[[api_providers]]` 支持以下可选字段（旧配置不写时保持原有行为）：

```toml
[[api_providers]]
name = "MyProvider"
base_url = "https://api.example.com"
api_key = "sk-primary"          # 兼容旧字段
api_keys = ["sk-a", "sk-b"]     # 多密钥池；与 api_key 合并去重，忽略空值；不会输出到 JSON/日志
key_cooldown = 60               # 单 key 鉴权/限流错误后的默认冷却秒数（默认 60）
client_type = "openai"          # openai | openai_responses | gemini | anthropic
max_retry = 3                   # 单模型重试次数（含首次请求，最少 1）
retry_interval = 4              # 指数退避基础秒数（默认 4）
retry_max_interval = 60         # 指数退避 / Retry-After 等待上限秒数（默认 60）
timeout = 120                   # 非流式请求总超时秒数
stream_idle_timeout = 60        # 流式响应空闲超时秒数（无新字节触发 ErrTimeout，默认 60）
force_stream_mode = false       # 提供方下模型默认走流式聚合
prompt_caching = false          # Anthropic Messages prompt caching（等价 anthropic_cache）
anthropic_cache = false
```

- **多密钥池与冷却**：Manager 为每个提供方维护互不共享的密钥池，OpenAI Chat / Responses / Gemini / Anthropic 客户端统一使用。请求层遇到 `401/402/403/429/529` 等密钥级错误时，会按 `Retry-After`（秒/HTTP-date/`Retry-After-Ms`/`x-ratelimit-reset-*`）或 `key_cooldown` 冷却当前 key 并自动换下一个可用 key（复用请求 body，最多尝试 key 数量次）；其他错误（如 `400`）不换 key。所有 key 均在冷却时返回带最早恢复 `Retry-After` 的明确错误，不会阻塞忙等。调用成功后清除该 key 的失败计数与冷却。
- **重试与退避**：Manager 对可重试错误（限流/过载/超时/服务端/网络）使用指数退避 + ±20% 抖动，等待上限为 `retry_max_interval`；服务端给出 `Retry-After` 时优先使用并受上限约束。等待通过 `ctx.Done()` 可立即取消并返回取消错误；参数错误、鉴权失败、上下文长度超限等非重试错误不会反复重试。重试耗尽或失败时按候选顺序切换下一个模型并保留最后一次错误。
- **模型健康/熔断**：`CompleteWithQuality` 会按错误类型记录冷却（速率限制使用 `Retry-After`/默认值、鉴权较长、服务端/网络较短），冷却到期后进入 half-open，仅放行一个探测请求，成功即恢复、失败重新冷却；同名但不同提供方的模型拥有独立健康状态。所有候选都在冷却时返回明确错误。可通过 `Manager.Stats()` / `Manager.KeyPoolSnapshots()` 读取统计（key 仅暴露数量/冷却状态，不含明文），旧 `Tracker.Snapshot()` 字段保持兼容。
- **OpenAI Chat 流式聚合**：模型配置 `force_stream_mode = true` 或提供方 `force_stream_mode = true` 时，OpenAI Chat 客户端发送 `stream: true` 与 `stream_options.include_usage: true`，内部聚合 SSE（文本、`reasoning_content`/`reasoning`、多个 `tool_calls` delta、`finish_reason`、usage/cached tokens、id/model）并返回与非流式一致的 `ChatResponse`；可选 `ChatRequest.OnDelta` 接收正文/推理增量。流式调用不启用 `http.Client.Timeout` 整请求截断，改用 `stream_idle_timeout` 空闲超时与上下文取消。Responses/Gemini 当前忽略 ForceStream 保持非流式；Anthropic 若被要求 ForceStream 会降级为非流式（语义一致，但不触发 OnDelta）。
- **首 token 超时**：`[model_task_config.*]` 可设置 `first_token_timeout = 5.0`（秒，默认 0 关闭）；仅对实际走 OpenAI 流式的候选生效，在首 token 到达前超时会取消当前请求并切换下一个候选，同时记录超时错误冷却。
- **Anthropic 原生协议**：`client_type = "anthropic"` 默认 BaseURL `https://api.anthropic.com`（按 `/v1/messages` 拼接，兼容 base_url 带 `/v1` 或完整 `/v1/messages`），默认 `x-api-key` 鉴权与 `anthropic-version: 2023-06-01`（可由 `default_headers` 覆盖，也支持 `auth_type`/`auth_header_name`/`auth_header_prefix`/`default_query`/`organization`）。system 消息合并为顶层 `system`；user/assistant/tool 转为 Anthropic content blocks（text、base64 image、tool_use、tool_result；远程图片 URL 会降级为文本占位）；tools 转为 `{name, description, input_schema}`，`tool_choice` 映射 `auto`/`any`/`tool`；`max_tokens` 缺省为 4096；响应解析 text/thinking/tool_use、`stop_reason`、input/output/cache usage，错误体按 `rate_limit_error`/`overloaded_error`/`authentication_error`/`invalid_request_error` 等映射错误分类，`ListModels` 调 `/v1/models`，`Embed` 明确返回不支持。历史 assistant reasoning/thinking 不回传（缺少原始 signature 会被拒绝）；开启 `prompt_caching` 或 `anthropic_cache` 时会对 system 与最后一条 user 内容加 `cache_control: {"type":"ephemeral"}`。
- **Think 标签兼容**：响应正文同时支持真实 `</think>` 与旧版 `</response>` 闭合标签，推理内容会抽取到 `Reasoning` 并从 `Content` 剥离。

### MCP 服务器配置与 URL 简写

`[mcp]` 开启后可配置多个 MCP 服务器（`transport` 支持 `stdio` / `streamable_http` / `sse`）：

```toml
[mcp]
enable = true

[[mcp.servers]]
name = "git"
enabled = true
transport = "stdio"
command = "uvx"
args = ["mcp-server-git"]

[[mcp.servers]]
name = "legacy-sse"
enabled = true
url = "sse://user:pass@example.com:8443/mcp"

[[mcp.servers]]
name = "streamable"
enabled = true
url = "streamable+https://user:pass@mcp.example.com/mcp"
```

- **URL 简写**：`url` 支持 `stdio://["cmd","arg1",...]`（解析为 stdio 命令与参数）、`sse://host/path`（等价 `sse+http://host/path`）、`streamable://host/path`（等价 `streamable+http://host/path`）以及 `sse+https://...` / `streamable+https://...`；简写会覆盖 `transport` 字段。
- **自动推断**：未填写 `transport`（或填 `auto`）且提供 `http(s)://` URL 时，路径以 `/sse` 结尾按 `sse`，其余按 `streamable_http`。
- **Basic Auth**：URL 中的 `user:pass@` 会从 URL 剥离，转换为 `Authorization: Basic ...` 请求头，避免凭据出现在状态/日志中；显式 `headers.Authorization` 或 `authorization.mode = "bearer"` 优先。
- 仍支持显式 `command`/`args`/`env`、`headers`、`authorization`（`none`/`bearer`）、`http_timeout_seconds`、`read_timeout_seconds` 与 `tool_filter`（`include`/`exclude`）。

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

### 接入 gooq（可选外置 QQ PC 协议插件）

`gooq` 适配器**不再内置**在主模块中，而是 [wzai-official-extras](https://github.com/wzaidev/wzai-official-extras) 仓库 `adapters/gooq/` 下的**可选外置插件**：它是独立 Go module（`github.com/wzaidev/wzai-gooq-adapter`），依赖 [`github.com/wzaidev/gooq`](https://github.com/wzaidev/gooq) 并采用独立的 **AGPL-3.0-only** 许可（见该目录 `LICENSE`/`README.md`），不进入 wzai 主模块的构建与发布包依赖。主模块默认只内置 `stdin` 与 `onebot11` 适配器。

推荐直接在 WebUI `/control/market`（插件市场）从官方源 `https://raw.githubusercontent.com/wzaidev/wzai-official-extras/main/index.json` 一键安装（自动选择平台、校验 SHA-256 并写入 `plugins_ext/`）。

构建与放置（需要 Go 1.26+ 与 C 编译器、`CGO_ENABLED=1`，使用 Go `-buildmode=c-shared`）：

```bash
git clone https://github.com/wzaidev/wzai-official-extras
cd wzai-official-extras/adapters/gooq
go mod tidy && go test ./...
# 在 extras 仓库根目录用脚本构建到 dist/（Windows 需 MinGW gcc，Linux gcc，macOS clang）
python scripts/build-adapters.py --platform windows-amd64 --only gooq --out-dir dist
```

也可手动在 `adapters/gooq` 目录执行 `go build -buildmode=c-shared -o gooq.dll .`（Linux `.so` / macOS `.dylib`），再把产物放入部署目录 `plugins_ext/`。

把生成的 `gooq.dll` / `gooq.so` / `gooq.dylib` 放入部署目录的 `plugins_ext/`（或 `wzai.yaml` 中 `external_dir` 指定的目录），启动时宿主自动加载该外置适配器；无需重新编译 wzai 主程序。删除该动态库或在插件市场卸载即可移除适配器。

插件在 wzai 进程内直接登录 QQ PC 协议，不依赖 QQ 客户端进程；仍需外部 **gooq signer 签名服务**，签名是 fail-closed 的，未配置 `sign_url` 或缺少 token 时启动/登录会直接失败，不会回退到无签名请求。插件只声明 `adapter` / `log` / `events` 基础权限，不需要敏感权限。

```yaml
adapters:
  gooq:
    instances:
      - name: "qq-main"
        uin: 123456789
        app: "linux"                    # linux | linux-39038 | linux-46494 | linux-54395 | mac | mac-52892 | mac-52194
        session_path: ""                # 留空 = data/gooq/<name>/session.json；相对路径基于部署 data/ 目录
        device_name: ""                 # 仅首次新建 session 时使用
        sign_url: "http://127.0.0.1:8080"
        sign_token: ""                  # 建议留空，改用环境变量或文件
        sign_token_file: ""             # 例如 .wzai/secrets/gooq.token
        sign_token_env: "GOOQ_SIGN_TOKEN"
        sign_format: "gooq-v1"          # gooq-v1 | compat-v2 | legacy
        preload: false                  # 登录后预加载好友/群/成员
        session_renewal: false          # opt-in：凭证续期与异常设备验证
        reconnect: true
        reconnect_interval_seconds: 3
```

字段说明：

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `name` | 是 | 实例唯一名称（不能含路径分隔符），也是默认 session 目录名 |
| `uin` | 是 | 机器人 QQ 号；已有 session 时必须与 session 内账号一致 |
| `app` | 否 | PC 协议 profile，默认 `linux`（即 `linux-39038`） |
| `session_path` | 否 | 默认 `<部署目录>/data/gooq/<name>/session.json`；相对路径相对 `<部署目录>/data/`，也可用绝对路径；不允许 `..` 逃逸 |
| `device_name` | 否 | 仅新建 session 时写入，已有 session 不会被改名 |
| `sign_url` | 是 | gooq signer HTTP(S) 地址，必须为 `http://` 或 `https://` |
| `sign_token` / `sign_token_file` / `sign_token_env` | 视格式 | 优先级 `sign_token` > `sign_token_file` > 环境变量；`gooq-v1` 与 `legacy` 必须提供 token，`compat-v2` 可留空；token 文件超过 4096 字节会被拒绝 |
| `sign_format` | 否 | `gooq-v1`（默认）/ `compat-v2` / `legacy` |
| `preload` | 否 | 登录后预加载联系人；默认 `false` |
| `session_renewal` | 否 | 默认 `false`；开启后可配合 `renewal_interval_seconds` / `renewal_jitter_seconds` / `renewal_drain_timeout_seconds` / `renewal_timeout_seconds` / `verification_timeout_seconds` |
| `reconnect` / `reconnect_interval_seconds` | 否 | 登录/连接结束后的重试策略，默认开启、间隔 3 秒 |

多个实例可为不同 QQ 号并行运行，各自使用独立的 session 文件（同时保存 `<session>.appinfo.json` sidecar 记录协议身份）和锁。首次登录没有有效 session 时，gooq 会输出二维码 URL：日志会打印该 URL，WebUI 适配器实例信息 / `bot.status` 的 `qr_url` / `LastQRCode` 也可查询，用手机 QQ 扫码确认后 session 才会落盘。

**后台/WebUI 配置方式**：在 wzai WebUI 的适配器页面选择/添加 `gooq`（schema 由外置插件通过 `plugin.register` 提供），在 `instances` 表单中添加上表字段（`sign_token` 为密文字段，`app` / `sign_format` 为下拉选项），保存后运行时会校验配置并热重启该适配器；也可直接编辑 `wzai.yaml` 后由配置监听热重载。注意主模块（`cmd/wzai`）不再导入或内置 gooq，后台配置仅在已放置 `plugins_ext/gooq.*` 时生效。

能力与限制（外置适配器协议）：

- 事件：群聊/私聊消息（文本、@、图片、回复、表情、语音/视频/文件/转发/卡片等元数据），并正确上报群成员角色 `owner` / `admin` / `member`；撤回、戳一戳、群成员增减、管理员变更、群解散/改名、表情回应、好友/入群请求会转换为 `notice.*` / `request.*` 事件。最终事件时间为秒级 Unix。后台 goroutine 通过有界线程安全队列与 `adapter.poll` 向宿主上报 `adapter.emit`（`bot_connected` / `bot_disconnected` / `event` / `log`），不依赖宿主同步回调。
- 发送：`adapter.send` 支持文本、@（含 @全体）、图片（`Attachment.Data`、本地文件或 http(s) URL，格式 png/jpeg/gif/bmp/webp/tiff）、回复、表情；语音/视频/转发等未实现的段会返回明确的 `not supported` 错误。回复按 gooq 消息 `Sequence` 映射。
- API：`adapter.api` 支持 `delete_msg`（撤回，需 `group_id` 或 `user_id`，或对最近收发过的消息 ID 自动查目标）、`get_login_info`、`get_status`；未知 action 返回 `not supported`。`adapter.instances` 返回实例状态（含等待扫码时的二维码 URL）。
- 入站图片目前只上报 gooq 的 `FileID` 元数据，不直接提供下载 URL；出站图片才支持从字节/文件/URL 上传。
- 未在真实 QQ 账号与真实签名服务上验证登录、收发消息，请先按 gooq 文档部署 signer 并用测试账号验证。

### 外置插件 Bundle（多适配器合一动态库）

多个外置适配器可以合并编译进同一个动态库共享 Go 运行时，`plugin.register` 返回 `"kind": "bundle"` 与 `"adapters": [{name, version, description, permissions, schema}, ...]`。宿主为每个适配器派生独立逻辑句柄（独立权限、schema、启停、路由与 `adapter.emit` 回调），所有适配器方法统一通过动态库的 `bundle.dispatch` 转发（payload 为 `{"adapter":"<name>","method":"<method>","payload":"<原 payload 字符串>"}`），子适配器直接返回原响应信封。适配器名必须非空且唯一；禁用/权限待批准/被跳过只释放该适配器的派生句柄，最后一个派生句柄卸载后才释放底层共享库（Go c-shared 仍不 `dlclose`/`FreeLibrary`）。权限审批后 `ReloadExternalPlugins` 会复用已加载的同一 bundle 动态库。协议细节见 `wzai/examples/plugins/README.md`。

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

## 群级覆盖（group_settings）

控制面按 `agent_id + platform + group_id` 存储群级覆盖，支持：

- `sandbox_target`：可选的安全沙盒目标名（1–64 位字母/数字/`.`/`_`/`-`，空字符串表示不覆盖）。入站群消息命中该覆盖时，本次请求及工具执行 context 会携带该目标；`MultiExecutor` 选择顺序为：工具显式参数 `sandbox_target/target` > 群级 `sandbox_target` > Agent 默认 `sandbox_target` > 唯一启用目标 > 本地执行器。显式参数或群级覆盖指向不存在/已禁用的目标时 fail closed 返回明确错误，不会静默回退到本地或其他目标。
- 群级模型（Provider / BaseURL / Model / API Key）：仅保存在内存并随该群会话的请求 context 传递，不写日志、不跨群/跨会话共享。除主对话 planner 外，同一群会话触发的辅助角色也会优先使用该覆写：上下文压缩/后台预压缩、记忆自动化聊天摘要、VLM 图片描述、智能审批 judge、复盘/自我复盘、子代理（含后台子代理）以及按群学习循环。无群级覆盖时完全沿用全局模型配置。
- 同一 Agent 内多条会话的隔离由 `session_id` 保证；群级 `sandbox_target` 只绑定到对应 Agent 的对应会话，不会跨群或跨 Agent 复用。

## 多 Agent 同时在线与隔离

同一进程可同时运行多个控制面 Agent：`agent_bots` 中不同 bot 绑定到不同 Agent 时，各自消息会路由到各自 Agent，不再限制单活跃 Agent。

- **路由**：按 `agent_bots (adapter/platform, bot_id)` 解析 Agent；未知 bot 回退 `default` Agent 或唯一 Agent；多 Agent 且无默认时歧义拒绝（fail closed）。bot 同时绑定多个 Agent、绑定指向不存在/不可用 Agent 等异常也拒绝，不猜测。
- **会话与数据隔离**：入站消息携带 `AgentID`；`AgentID>0` 时 `session_id` 计算加入 `agent:<id>` 命名空间，因此聊天历史、会话记忆、笔记的会话可见域、触发器、群级覆盖/模型/sandbox 目标按 Agent 隔离；canonical IM 身份私聊在**同一 Agent 内**跨平台共享、**跨 Agent 不共享**。`AgentID==0` 保持旧单 Agent session hash 以兼容历史数据。
- **操作员权限**：控制面 Agent 管理员/群管理员在 human 运行时中只获得**该 Agent** 的操作员权限（按 `AgentID` 作用域隔离），不会在另一个 Agent 上越权；`wzai.yaml` 的 owners 与 `human.operators` 仍是显式全局操作员。
- **沙盒目标**：`SandboxManager` 同时管理所有控制面 Agent 的 `sandbox_targets` 与默认目标（Agent config 的 `sandbox_target` / `default_sandbox` / `default_sandbox_target`）；选择顺序为：工具显式参数 `sandbox_target/target` > 群级 `sandbox_target` > 当前请求 Agent 的默认目标 > 该 Agent 唯一启用目标 > 本地执行器。显式/群级目标在**当前 Agent** 下不存在或已禁用时 fail closed；不同 Agent 的同名目标互不混用。Agent 新增/删除/更新配置会在刷新周期（约 500ms）内生效。
- **Agent 级默认配置**：Agent config 可提供 `personality`（或 `persona`）、`reply_style`（或 `reply_mode`/`style`）以及模型（嵌套 `model` 对象或扁平 `provider`/`base_url`/`model`/`api_key`）。入站时这些作为默认注入，群级覆盖优先于 Agent 默认；未配置时完全沿用全局配置。
- **可观测性**：`human` 服务 `Health()` 增加 `agents` 摘要（在线数、默认 Agent、各 Agent 解析次数/bots 在线状态/路由来源）；`Status()` 保持旧字段。WebUI `GET /api/agents` 与 `GET /api/agents/{id}/bots` 增加 `runtime` 字段展示 Agent/bot 在线与路由状态。
- **边界**：同一进程内多个 Agent 共用底层 Human Agent 内核（技能库、全局审批门与部分全局工具/后台资源仍共用）；跨 Agent 共享的全局列表/管理接口需依赖控制面角色鉴权。群级模型覆盖仍未接入外接 ACP Planner（使用其自身配置）及 MCP sampling 桥接等非群级/全局后台任务；这些路径无群级上下文时继续使用全局模型配置。`bot_config.toml` 的 `[agent]` 外接 Planner/ACP 配置仍是进程级全局配置。

## WebUI 与账号

- **wzai WebUI**（`127.0.0.1:8080`）：插件、适配器、框架配置管理，以及模型 / API Key / 模型服务商、Agent 等后台配置。使用 `wzai init` 时填写的 root 用户名与密码登录（`init` 已通过 `core auth bootstrap-root` 创建该全局管理员账号；root 密码不写入任何配置文件）。
- **Human Agent WebUI**（`127.0.0.1:8010`）：Persona、记忆、技能、审批、任务队列等 Agent 可视化面板。
- 不需要 WebUI 时可在初始化时追加 `--no-webui --no-human-webui`。

## 配置校验与热重载

- `node cli/bin/wzai.mjs config validate`：检查文件是否存在、TOML 括号配对、API Key 占位符等；
- `node cli/bin/wzai.mjs doctor`：额外检查 Node/Go、资源目录、二进制、端口占用；
- 运行中的服务支持监听 `bot_config.toml` / `model_config.toml` / `wzai.yaml` 变更并热重载。

注意：`your-api-key` 是占位符，未替换时模型调用会失败，但服务可以正常启动用于进入 WebUI 修改配置。