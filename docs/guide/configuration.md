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