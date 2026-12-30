# 五分钟快速开始

目标：不写一行配置，从零到能在控制台和 AI 对话。

> 下面默认使用 npm 全局安装的 `wzai` 命令。源码仓库用户请把 `wzai` 换成 `node cli/bin/wzai.mjs`（或使用根目录 `npm run wzai -- ...`）。

## 0. 安装

```bash
npm install -g @wzai/cli
# 或者免安装直接运行：
# npx @wzai/cli init
```

只需要 Node.js 18+。npm 安装版首次启动会自动下载预编译运行时，无需安装 Go。

## 1. 运行开箱向导

```bash
wzai init
```

向导只询问两项：

1. **数据库**：SQLite（默认，路径 `data/wzai.db`，可直接回车）或 PostgreSQL（输入 DSN，或逐项填写 host/port/user/password/dbname/sslmode 后自动拼成 `postgres://...` DSN）；
2. **root 管理员账号**：用户名（默认 `root`）与必填密码。密码不会写入配置、日志或 meta，只通过 stdin 传给 `core auth bootstrap-root` 创建账号。

模型服务商、API Key、模型、消息接入方式（适配器）、Agent 参数、昵称、端口、WebUI、OneBot 连接参数都不再询问，统一使用默认值，启动后登录 WebUI 后台配置即可。兼容 flags（`--provider`、`--api-key`、`--adapter` 等）仍可用，详见 `wzai init --help`。

完成后会在当前目录的 `.wzai/` 生成一套统一部署目录（`wzai.yaml`、`config/bot_config.toml`、含 `[database]` 段、`config/model_config.toml` 占位配置、`config/core/access-control.json`、`data/`、`logs/`、`plugins/`、`plugins_ext/`），不再生成 `human/config` 或 `config/chat`。随后会自动准备运行时、执行 `wzai core db migrate` 初始化数据库，并执行 `wzai core auth bootstrap-root --username <用户名> --password-stdin` 创建 root 账号。如果使用 `--skip-db` 或环境变量 `WZAI_SKIP_DB_INIT=1`，会跳过数据库与 root 初始化，稍后运行 `wzai start` 或手动执行上述命令即可；初始化失败时已生成的配置会保留，修复后重试 `wzai start` 或 `wzai init --force`。

## 2. 启动

```bash
wzai start
```

- npm 安装版：首次 `init`/`start` 按需从 GitHub Releases 下载对应版本的 `bin/wzai` 到 `~/.wzai/runtime/`；
- 源码仓库：首次启动会自动执行 `go build` 编译 `wzai/cmd/wzai` 到 `bin/wzai(.exe)`（约数秒，需要 Go 1.26+）；
- 默认启动 wzai Bot + Human Agent：wzai 框架 WebUI 默认 `http://127.0.0.1:8080`，Human Agent WebUI 默认 `http://127.0.0.1:8010`；
- 使用 `init` 中填写的 root 用户名与密码登录 wzai WebUI 后台，在 **模型与供应商**（`/control/models`）通过向导选择预设 → 粘贴 API Key → 测试并拉取模型 → 选择模型 → 绑定角色 → 保存即热生效；再配置消息接入方式与适配器、Agent 等；
- 若显式使用 `--adapter stdin` 预置了控制台接入，可直接在终端输入消息回车与 Bot 对话，`Ctrl+C` 退出；
- 若显式使用 `--adapter onebot11-ws|onebot11-reverse`，按提示在 NapCat / Lagrange 中配置对应 WS 地址与端口；默认 `adapters: {}` 时在后台添加适配器。

## 3. 非交互初始化（一键脚本/CI/分享给朋友）

```bash
# 默认 SQLite + root 账号（root 密码必填，仅通过参数/stdin 传递）
wzai init --yes --root-user root --root-password '你的root密码'

# PostgreSQL：分段参数拼出 DSN
wzai init --yes --db postgres \
  --db-host 127.0.0.1 --db-port 5432 --db-user wzai \
  --db-password '数据库密码' --db-name wzai --db-sslmode disable \
  --root-password '你的root密码'

# 也可以直接传 DSN
wzai init --yes \
  --db-dsn 'postgres://wzai:数据库密码@127.0.0.1:5432/wzai?sslmode=disable' \
  --root-password '你的root密码'

wzai start
```

> `--api-key` 是模型占位配置的兼容参数，不会当作 root 密码。`--skip-db` 或 `WZAI_SKIP_DB_INIT=1` 可跳过数据库迁移与 root 创建（测试用，稍后运行 `wzai start`）。

## 4. 检查配置

```bash
wzai doctor

# 查看当前配置（API Key 会脱敏）
wzai config show

# 校验配置
wzai config validate
```

## 5. 修改配置

- **推荐：WebUI「模型与供应商」**（`/control/models`）：点击「添加供应商」，从预设（DeepSeek / OpenAI / Anthropic / Gemini / OpenRouter / SiliconFlow / Ollama / Moonshot / 智谱 / 通义 / Groq / Mistral / xAI / 自定义）中选择或手动填写，粘贴一个或多个 API Key（每行一个），点击「测试并获取模型」拉取模型列表，勾选模型并绑定 `planner / replyer / utils / fast_model` 等角色，保存后原子写入 `model_config.toml` 并立即热重载。密钥只写不读，页面仅显示掩码和数量；也可在同一页面管理模型列表、12 个任务角色绑定，或点击「重新加载配置」。

- 或用 CLI 编辑模型配置：

  ```bash
  wzai config edit
  ```

  该命令会用 `$EDITOR`（Windows 默认记事本）打开 `model_config.toml`，修改 `api_key`、`base_url`、模型名称后保存，运行中的服务支持热重载。

- 重新运行初始化向导（只问数据库 + root 账号）：

  ```bash
  wzai config wizard
  ```

- 直接编辑文件也可以：
  - `<部署目录>/config/model_config.toml`
  - `<部署目录>/config/bot_config.toml`
  - `<部署目录>/wzai.yaml`

## 常见首次使用问题

**启动后没有回复？** 先运行 `wzai doctor`，确认已登录后台填写模型与 API Key（默认 `model_config.toml` 的 API Key 是占位符 `your-api-key`）；再查看模型服务商是否可访问。

**登录后台失败 / 无法登录？** 确认 `init` 时已填写 root 用户名与密码，且数据库初始化成功；若当时用了 `--skip-db`，请重新运行 `wzai start` 或在部署目录执行 `bin/wzai core db migrate` 与 `bin/wzai core auth bootstrap-root --username <root> --password-stdin`。

**端口被占用？** 重新执行 `wzai init --force --root-password '...'` 并指定 `--human-port 8011 --bot-port 8081`，或者直接编辑配置。

**控制台里管理员命令没反应？** 显式使用 `--adapter stdin` 时用户 ID 固定为 `stdin`，向导会把 `stdin` 设为 owner 与 operator；如果手动改过 `wzai.yaml`，请确认 `owners` 包含 `stdin`。

**npm 安装版首次启动下载运行时失败？** 检查 GitHub Releases 是否可以访问（或代理设置），也可以直接从 [Releases](https://github.com/wzaidev/wzai/releases) 下载对应平台压缩包使用。

更多见 [配置指南](/guide/configuration) 与 [常见问题排查](/troubleshooting)。