# wzai CLI 命令参考

CLI 位于 `cli/bin/wzai.mjs`（源码），通过 npm 包 [`@wzai/cli`](https://www.npmjs.com/package/@wzai/cli) 发布，零运行时依赖，可通过以下任意方式执行：

```bash
npm install -g @wzai/cli                      # 全局安装后直接使用 wzai
npx @wzai/cli <命令> [选项]                   # 免安装运行 npm 包
node cli/bin/wzai.mjs <命令> [选项]           # 源码仓库或发布包内直接运行
npm run wzai -- <命令> [选项]                 # 仓库根目录 npm scripts
npm start                                     # 等价于 wzai start（未初始化会进入向导）
```

npm 安装版首次 `wzai start` 会自动从 GitHub Releases 下载对应版本的预编译运行时（单一二进制 `bin/wzai`）到 `~/.wzai/runtime/`，无需安装 Go；源码仓库运行 `wzai build` / `wzai start` 需要 Go 1.26+。

npm 包发布在 [`@wzai/cli`](https://www.npmjs.com/package/@wzai/cli)（`@wzai` 组织），全局安装后的命令名仍为 `wzai`。

## `wzai init`（别名 `onboard`）

交互式生成统一部署目录，只询问两项：**数据库**（SQLite 默认 `data/wzai.db`，或 PostgreSQL）与 **root 管理员账号**（用户名默认 `root` + 必填密码）。模型服务商、API Key、模型、接入方式、适配器与 Agent 参数不再询问，使用占位/默认值，启动后登录 WebUI 后台配置即可。

```bash
wzai init [部署目录]
```

默认部署目录为 `.wzai/`（在仓库根）或当前目录下的 `.wzai/`。CLI 只生成一套统一布局：`wzai.yaml`（`plugin_configs.human.instance_dir: "."`，默认 `adapters: {}`）、`config/bot_config.toml`（含 `[database]` 段）、`config/model_config.toml`（默认 DeepSeek + 占位 `your-api-key`）、`config/core/access-control.json`、`data/`、`logs/`、`plugins/`、`plugins_ext/`；不再生成 `human/config`、`config/chat`。`.wzai-meta.json`（schema 2）只记录 `dbType`、`rootUser` 等非敏感信息。

生成配置后，`init` 会准备运行时并依次执行：

1. `wzai core db migrate`（在部署目录 cwd、`WZAI_INSTANCE_DIR=<部署目录>`）初始化/迁移数据库；
2. `wzai core auth bootstrap-root --username <rootUser> --password-stdin`（root 密码仅通过 stdin 传入，不写入配置/日志/meta）创建 root 账号。

任一步失败会非 0 退出并保留已生成的配置，修复后重试 `wzai start` 或 `wzai init --force`。`--skip-db` 或环境变量 `WZAI_SKIP_DB_INIT=1` 跳过运行时准备与上述两步（测试或稍后手动初始化）。

非交互模式（`--yes` 或非 TTY 环境）必须提供 `--root-password`：

```bash
# 默认 SQLite
wzai init --yes --root-user root --root-password 'your-root-password'

# PostgreSQL：分段参数拼 DSN
wzai init --yes --db postgres \
  --db-host 127.0.0.1 --db-port 5432 --db-user wzai \
  --db-password 'db-password' --db-name wzai --db-sslmode disable \
  --root-password 'your-root-password'

# 或直接传 DSN
wzai init --yes --db-dsn 'postgres://wzai:db-password@127.0.0.1:5432/wzai?sslmode=disable' \
  --root-password 'your-root-password'
```

数据库与账号选项：

| 选项 | 说明 |
| --- | --- |
| `--dir <目录>` | 指定部署目录（等价于位置参数） |
| `--db sqlite\|postgres` | 数据库类型（默认 `sqlite`） |
| `--sqlite-path <路径>` | SQLite 路径（相对部署目录，默认 `data/wzai.db`） |
| `--db-dsn <DSN>` | PostgreSQL DSN（会写入配置的 `[database].dsn`，请勿提交到仓库） |
| `--db-host` / `--db-port` / `--db-user` / `--db-password` / `--db-name` / `--db-sslmode` | PostgreSQL 分段连接参数，自动拼出 `postgres://...` DSN |
| `--root-user <名称>` | root 管理员用户名（默认 `root`） |
| `--root-password <密码>` | 非交互必填：root 管理员密码（不写入配置/日志/meta） |
| `--force`, `-f` | 覆盖已有部署配置 |
| `--skip-db` | 跳过运行时准备、数据库迁移与 root 创建（测试用，稍后运行 `wzai start` 或手动初始化） |
| `--yes`, `-y` | 非交互，使用默认值/给定选项 |

高级/兼容选项（不再询问，仍可用 flags 覆盖）：

| 选项 | 说明 |
| --- | --- |
| `--provider` | `deepseek` / `openai` / `openrouter` / `siliconflow` / `ollama` / `custom` |
| `--api-key <KEY>` | 模型服务 API Key（默认占位符 `your-api-key`；不是 root 密码） |
| `--model <模型>` | 模型名称 |
| `--base-url <URL>` | 覆盖服务商默认 Base URL |
| `--adapter` | `stdin` / `onebot11-ws` / `onebot11-reverse`；默认留空不生成适配器，由后台配置 |
| `--owner <ID>` / `--nickname <昵称>` | 主人/管理员 QQ（stdin 固定 `stdin`）/ Bot 昵称 |
| `--ws-host` / `--ws-port` / `--ws-token` / `--ws-path` | OneBot v11 连接参数（配合 `--adapter`） |
| `--human-port <端口>` / `--bot-port <端口>` | Human Agent WebUI（默认 8010）/ wzai WebUI（默认 8080） |
| `--no-webui` / `--no-human-webui` | 关闭对应 WebUI |

> 旧的 `--mode bot|core` 参数已移除；为兼容旧脚本，传入 `--mode core` 等值不会报错，但仍生成同一套统一布局。

## `wzai start`（别名 `run`）

```bash
wzai start [部署目录] [--rebuild] [--quiet]
```

行为：

1. 未初始化时：交互终端会自动进入向导；非交互环境会提示先运行 `wzai init`；
2. 校验部署配置（缺失文件会报错并退出；占位符 API Key 会给出警告）；
3. 解析可执行文件（统一只有一个 `bin/wzai(.exe)`）：
   - 源码仓库：按需编译 `wzai/cmd/wzai` 到 `bin/wzai(.exe)`；
   - GitHub 发布包：直接使用包内 `bin/wzai(.exe)`；
   - npm 安装包：首次启动自动下载对应版本的发布包到 `~/.wzai/runtime/`；
4. 按部署布局启动：
   - 统一布局 / 旧 bot 布局：以部署目录为 cwd 直接运行 `bin/wzai`（无参数，默认启动 wzai Bot + Human Agent），不注入 `WZAI_INSTANCE_DIR`；
   - 旧 core 布局：运行 `bin/wzai core run` 并注入 `WZAI_INSTANCE_DIR=<部署目录>`；
   - 自动设置 `WZAI_RESOURCE_DIR` 指向 prompts / locales；
5. `Ctrl+C` 转发给子进程并等待退出；`--rebuild` 强制重新编译（仅源码仓库）。

如需直接在部署目录运行内嵌 Agent 核心，可手动执行 `bin/wzai core run`（统一部署目录同样适用）。

## `wzai doctor`（别名 `check`）

```bash
wzai doctor [部署目录]
```

检查 Node.js 版本、Go 工具链、项目根目录、部署配置完整性（按当前布局解析）、TOML 语法、资源目录、`bin/wzai` 是否存在以及 WebUI 端口占用情况。退出码 1 表示存在阻塞问题，警告不会阻止启动。

## `wzai config`

```bash
wzai config show [部署目录]       # 配置摘要（API Key 脱敏；显示数据库类型与 root 账号）
wzai config validate [部署目录]   # 校验配置
wzai config edit [部署目录]       # 用编辑器打开 model_config.toml
wzai config path [部署目录]       # 输出 model_config.toml 路径
wzai config wizard [部署目录]     # 重新运行配置向导
```

`config` 会自动识别统一布局与旧 bot / core 布局，读取对应的 `config/` 或 `human/config/` 文件。`config show` 只展示非敏感信息（提供方、脱敏后的 API Key、数据库类型 SQLite/PostgreSQL、root 用户名），不会打印 DSN、数据库密码或 root 密码。

## `wzai build`

> 仅源码仓库或完整发布包可用（npm 安装包不包含 Go 源码）。

```bash
wzai build                 # 编译 wzai/cmd/wzai 到 bin/wzai(.exe)
wzai build --rebuild       # 强制重新编译
wzai build --frontend      # 额外用 pnpm 构建 WebUI 前端并同步到 wzai/webui_dist
wzai build --all           # 两者都做
```

## `wzai docs`

```bash
wzai docs dev              # 启动本地文档开发服务器
wzai docs build            # 构建静态文档到 docs/.vitepress/dist
wzai docs preview          # 预览构建产物
```

首次运行会自动在 `docs/` 下执行 `npm install` 安装 VitePress。

## `wzai version` / `wzai help`

查看 CLI 版本与完整帮助。