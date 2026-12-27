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

交互式生成统一部署目录，只询问必要选项：模型服务商、API Key、消息接入方式（OneBot 再问管理员 QQ）；其余使用默认值。生成配置后会准备运行时并初始化 SQLite 数据库 `data/wzai.db`（可用 `--skip-db` 跳过，首次 `start` 时自动创建）：

```bash
wzai init [部署目录]
```

默认部署目录为 `.wzai/`（在仓库根）或当前目录下的 `.wzai/`。CLI 不再询问 bot / core 运行模式，只生成一套统一布局：`wzai.yaml`（`plugin_configs.human.instance_dir: "."`）、`config/bot_config.toml`、`config/model_config.toml`、`config/core/access-control.json`、`data/`、`logs/`、`plugins/`、`plugins_ext/`。

非交互模式（`--yes` 或非 TTY 环境）：

```bash
wzai init --yes --provider deepseek --api-key sk-xxx --model deepseek-chat
```

常用选项：

| 选项 | 说明 |
| --- | --- |
| `--dir <目录>` | 指定部署目录（等价于位置参数） |
| `--provider` | `deepseek` / `openai` / `openrouter` / `siliconflow` / `ollama` / `custom` |
| `--api-key <KEY>` | 模型服务 API Key（Ollama 可省略） |
| `--model <模型>` | 模型名称 |
| `--base-url <URL>` | 覆盖服务商默认 Base URL |
| `--adapter` | `stdin` / `onebot11-ws` / `onebot11-reverse` |
| `--owner <ID>` | 主人/管理员 QQ（stdin 模式固定为 `stdin`） |
| `--nickname <昵称>` | Bot 昵称 |
| `--ws-host` / `--ws-port` / `--ws-token` / `--ws-path` | OneBot v11 连接参数 |
| `--human-port <端口>` | Human Agent WebUI 端口（默认 8010） |
| `--bot-port <端口>` | wzai WebUI 端口（默认 8080） |
| `--no-webui` / `--no-human-webui` | 关闭对应 WebUI |
| `--force`, `-f` | 覆盖已有部署配置 |
| `--skip-db` | 跳过初始化数据库（首次 `start` 时自动创建） |
| `--yes`, `-y` | 全部使用默认值/给定选项，不进入交互提问 |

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
wzai config show [部署目录]       # 配置摘要（API Key 脱敏）
wzai config validate [部署目录]   # 校验配置
wzai config edit [部署目录]       # 用编辑器打开 model_config.toml
wzai config path [部署目录]       # 输出 model_config.toml 路径
wzai config wizard [部署目录]     # 重新运行配置向导
```

`config` 会自动识别统一布局与旧 bot / core 布局，读取对应的 `config/` 或 `human/config/` 文件。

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