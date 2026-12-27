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

向导只询问必要选项：

1. **模型服务商**：DeepSeek / OpenAI / OpenRouter / SiliconFlow / Ollama（本地）/ 自定义（自定义时再询问 Base URL 与模型名）；
2. **API Key**（Ollama 无需填写，其他服务商可留空稍后在配置文件中填写）；
3. **消息接入方式**：本地控制台 `stdin`、OneBot v11 正向 WS、反向 WS（OneBot 模式再询问管理员 QQ）。

昵称、端口、WebUI、OneBot WS 地址/令牌等全部使用默认值，可通过 `wzai init --help` 中的高级参数覆盖。

完成后会在当前目录的 `.wzai/` 生成一套统一部署目录（`wzai.yaml`、`config/bot_config.toml`、`config/model_config.toml`、`config/core/access-control.json`、`data/`、`logs/`、`plugins/`、`plugins_ext/`），并准备好运行时、初始化 SQLite 数据库 `data/wzai.db`。如果暂时跳过（`--skip-db`）或运行时尚未就绪，数据库会在首次 `wzai start` 时自动创建。

## 2. 启动

```bash
wzai start
```

- npm 安装版：首次 `init`/`start` 按需从 GitHub Releases 下载对应版本的 `bin/wzai` 到 `~/.wzai/runtime/`；
- 源码仓库：首次启动会自动执行 `go build` 编译 `wzai/cmd/wzai` 到 `bin/wzai(.exe)`（约数秒，需要 Go 1.26+）；
- 默认启动 wzai Bot + Human Agent：wzai 框架 WebUI 默认 `http://127.0.0.1:8080`，Human Agent WebUI 默认 `http://127.0.0.1:8010`；
- `stdin` 模式：直接在终端输入消息回车即可与 Bot 对话，`Ctrl+C` 退出；
- OneBot v11 模式：按向导提示先在 NapCat / Lagrange 中配置对应 WS 地址与端口。

## 3. 非交互初始化（一键脚本/CI/分享给朋友）

```bash
wzai init --yes \
  --provider deepseek \
  --api-key sk-你的Key \
  --model deepseek-chat \
  --adapter stdin \
  --nickname 小助手

wzai start
```

其他服务商示例：

```bash
# Ollama 本地模型（无需 API Key）
wzai init --yes --provider ollama --model qwen2.5:7b

# OpenAI
wzai init --yes --provider openai --api-key sk-xxx --model gpt-4o-mini
```

## 4. 检查配置

```bash
wzai doctor

# 查看当前配置（API Key 会脱敏）
wzai config show

# 校验配置
wzai config validate
```

## 5. 修改配置

- 查看并编辑模型配置：

  ```bash
  wzai config edit
  ```

  该命令会用 `$EDITOR`（Windows 默认记事本）打开 `model_config.toml`，修改 `api_key`、`base_url`、模型名称后保存，运行中的服务支持热重载。

- 重新运行完整向导：

  ```bash
  wzai config wizard
  ```

- 直接编辑文件也可以：
  - `<部署目录>/config/model_config.toml`
  - `<部署目录>/config/bot_config.toml`
  - `<部署目录>/wzai.yaml`

## 常见首次使用问题

**启动后没有回复？** 先运行 `wzai doctor`，确认 API Key 不是占位符 `your-api-key`；再查看模型服务商是否可访问。

**端口被占用？** 重新执行 `wzai init --force` 并指定 `--human-port 8011 --bot-port 8081`，或者直接编辑配置。

**控制台里管理员命令没反应？** `stdin` 模式用户 ID 固定为 `stdin`，向导已默认把 `stdin` 设为 owner；如果手动改过 `wzai.yaml`，请确认 `owners` 包含 `stdin`。

**npm 安装版首次启动下载运行时失败？** 检查 GitHub Releases 是否可以访问（或代理设置），也可以直接从 [Releases](https://github.com/wzaidev/wzai/releases) 下载对应平台压缩包使用。

更多见 [配置指南](/guide/configuration) 与 [常见问题排查](/troubleshooting)。