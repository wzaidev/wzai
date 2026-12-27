<p align="center">
  <img src="docs/public/logo.svg" width="96" alt="wzai logo" />
</p>

<h1 align="center">wzai</h1>

<p align="center">
  <strong>wzai Bot × wzai Agent · 开箱即用的智能聊天与自主 Agent 运行时</strong>
</p>

<p align="center">
  <a href="https://github.com/wzaidev/wzai/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/wzaidev/wzai/actions/workflows/ci.yml/badge.svg" /></a>
  <a href="https://github.com/wzaidev/wzai/releases"><img alt="Release" src="https://img.shields.io/github/v/release/wzaidev/wzai?include_prereleases" /></a>
  <a href="https://www.npmjs.com/package/@wzai/cli"><img alt="npm" src="https://img.shields.io/npm/v/@wzai/cli?color=cb3837&label=npm%20@wzai%2Fcli" /></a>
  <a href="https://wzaidev.github.io/wzai/"><img alt="Docs" src="https://img.shields.io/badge/docs-VitePress-0284c7" /></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-MITNC--1.1%20(Source--Available)-22c55e" /></a>
</p>

---

## 为什么是 wzai

以前你需要同时弄懂 `wzai.yaml`、`config/chat/*.json`、`human/config/bot_config.toml`、`model_config.toml`、Go 编译、资源目录和多个启动命令。

现在只需要 **一个 CLI（npm 包名 `@wzai/cli`，命令 `wzai`）+ 一个开箱向导**：

```bash
npm install -g @wzai/cli    # 或免安装使用 npx @wzai/cli ...
wzai init              # 回答几个问题，自动生成 .wzai/ 全部配置
wzai start             # 按需下载预编译运行时并启动（完整模式 / 核心模式）
```

从源码仓库启动时等价命令为：

```bash
npm run wzai -- init
npm start
```

> 只需要 Node.js 18+。npm 安装版首次 `start` 会自动从 GitHub Releases 下载对应版本的预编译运行时，无需安装 Go；源码仓库启动首次会自动调用 Go 1.26+ 编译；GitHub Releases 发布包已自带各平台预编译二进制。

完整文档：**https://wzaidev.github.io/wzai/**

## 功能特性

- **双运行时**：`wzai Bot`（IM 适配器、插件、WebUI）+ `Human Agent`（人格、记忆、笔记、技能、工具、子代理）
- **wzai Agent 核心**：模型调度、上下文压缩、工具沙盒、MCP、ACP 外接 Agent、实验性外接 Planner
- **开箱向导**：运行模式、模型服务商（DeepSeek / OpenAI / OpenRouter / SiliconFlow / Ollama / 自定义）、接入方式（本地控制台 / OneBot v11 正反向 WS）一站式配置
- **统一 CLI**：`init` / `start` / `doctor` / `config` / `build` / `docs`；自动编译、资源目录/实例目录自动接线、配置脱敏展示与校验
- **本地优先安全默认**：WebUI 默认绑定 `127.0.0.1`，API Key 只保存在本地部署目录，运行时数据与仓库分离
- **自动化发布**：推送 `v*` 标签触发 GitHub Actions 跨平台编译、打包、生成基于提交记录的发布说明并发布 Release

## 五分钟开始

### 0. npm 安装（最快，无需克隆仓库和 Go）

```bash
npm install -g @wzai/cli
# 或者不全局安装：
# npx @wzai/cli init
# npx @wzai/cli start

wzai init
wzai start
```

`wzai` 首次启动会从 GitHub Releases 下载当前版本的预编译运行时到 `~/.wzai/runtime/`（支持 Windows / Linux / macOS 的 amd64 / arm64）。

### 1. 交互式向导（从源码）

```bash
git clone https://github.com/wzaidev/wzai.git
cd wzai

npm run wzai -- init
npm start
```

向导会在仓库根目录生成 `.wzai/`（也可 `--dir <路径>` 指定任意位置），并依次询问：

1. 运行模式：完整模式（wzai Bot + Human Agent）或仅 wzai 核心；
2. 模型服务商、API Key、模型名称；
3. 消息接入方式（完整模式）：控制台 `stdin` / OneBot v11 正向 WS / 反向 WS；
4. Bot 昵称、管理员、是否启用 WebUI。

### 2. 非交互一行初始化

```bash
# 安装 npm 包后（源码仓库把 wzai 换成 node cli/bin/wzai.mjs）
wzai init --yes \
  --provider deepseek --api-key sk-你的Key --model deepseek-chat \
  --adapter stdin --nickname 小助手

wzai start
```

其他示例：

```bash
# 本地 Ollama（无需 API Key）
wzai init --yes --provider ollama --model qwen2.5:7b

# OneBot v11 正向 WS（NapCat / Lagrange）
wzai init --yes --provider deepseek --api-key sk-xxx \
  --adapter onebot11-ws --owner 123456789 --ws-host 127.0.0.1 --ws-port 3001

# 仅 wzai 核心
wzai init --yes --mode core --provider deepseek --api-key sk-xxx
```

### 3. 检查与修改配置

```bash
wzai doctor          # 检查 Node/Go、配置文件、资源目录、端口
wzai config show     # 查看配置摘要（API Key 脱敏）
wzai config validate # 校验配置
wzai config edit     # 用编辑器打开 model_config.toml
wzai config wizard   # 重新运行向导
```

### 4. 发布包（无需 Go 与 npm 全局安装）

从 [Releases](https://github.com/wzaidev/wzai/releases) 下载对应平台压缩包并解压后：

```bash
node cli/bin/wzai.mjs init --yes --provider deepseek --api-key sk-xxx
node cli/bin/wzai.mjs start
```

发布包内含 `bin/wzai-bot(.exe)`、`bin/wzai(.exe)`、`resources/`（prompts / locales）、`templates/` 与 `cli/`。也可以从源码直接执行 `node cli/bin/wzai.mjs ...` 或 `npm run wzai -- ...`。

## CLI 命令速览

| 命令 | 说明 |
| --- | --- |
| `wzai init [目录]` | 开箱向导，生成部署目录（`--yes` 非交互） |
| `wzai start [目录]` | 校验配置、按需编译并启动；未初始化时交互终端自动进入向导 |
| `wzai doctor [目录]` | 环境 / 配置 / 资源 / 端口诊断 |
| `wzai config show\|validate\|edit\|path\|wizard` | 配置管理与校验 |
| `wzai build [--rebuild] [--frontend]` | 编译 Go 二进制（可选构建并同步 WebUI 前端） |
| `wzai docs [dev\|build\|preview]` | VitePress 文档开发 / 构建 / 预览 |
| `wzai version \| help` | 版本与帮助 |

npm 安装用户可直接运行 `wzai <命令>` 或 `npx @wzai/cli <命令>`（包名 `@wzai/cli`，零运行时依赖）；源码仓库也可用根目录 npm 脚本：`npm run wzai -- <命令>`、`npm start`、`npm run doctor`、`npm run cli:test`、`npm run docs:dev`、`npm run docs:build`、`npm run verify`。

## 部署目录结构

```text
.wzai/                              # 默认部署目录（已 gitignore）
├─ .wzai-meta.json                  # 向导元数据（不含密钥）
├─ wzai.yaml                        # 完整模式框架配置（owners/adapters/plugins）
├─ config/chat/*.json               # 完整模式聊天插件默认配置
├─ config/core/access-control.json
├─ human/config/bot_config.toml     # Human Agent 人格/WebUI/Agent 配置
├─ human/config/model_config.toml   # 模型与 API Key
├─ human/data/ human/logs/
└─ data/ logs/
```

核心模式只有 `config/bot_config.toml`、`config/model_config.toml`、`data/`、`logs/`。

默认 WebUI：

- 完整模式：wzai WebUI `http://127.0.0.1:8080`；Human Agent WebUI `http://127.0.0.1:8010`
- 核心模式：Agent WebUI `http://127.0.0.1:8010`

可用 `--no-webui --no-human-webui` 关闭，或 `--bot-port / --human-port` 修改端口。

## 仓库结构

```text
.
├─ cli/                      # Node.js CLI（零运行时依赖，含 node:test 测试）
├─ docs/                     # VitePress 文档站
├─ templates/                # 配置模板（供向导/手动部署使用）
├─ wzai/                     # wzai Bot 主模块（Go 真源：适配器/插件/WebUI/内置 Agent 核心）
├─ internal/ pkg/ cmd/maibot/  # wzai 核心镜像（由 scripts/sync_agent_core.py 从 wzai/ 同步）
├─ frontend/                 # Vben WebUI 前端源码（pnpm）
├─ scripts/                  # sync_agent_core.py / verify_all.py
├─ .github/                  # Issue/PR 模板、CI、Release、Docs 工作流
└─ package.json              # 根快捷脚本
```

### 开发与校验

```bash
# 全量门禁：同步漂移检查 + 双模块 build/vet/test
npm run verify
# 或
python scripts/verify_all.py --test-timeout 300s

# CLI 测试与检查
npm run cli:test
npm run cli:check

# 文档构建
npm run docs:build
```

**源码修改规则**：Agent 核心相关文件只改 `wzai/`，再运行 `python scripts/sync_agent_core.py` 同步根模块镜像；不要手改根目录镜像文件。详见 [CONTRIBUTING.md](CONTRIBUTING.md) 与文档站。

### WebUI 前端构建

```bash
node cli/bin/wzai.mjs build --frontend
# 或手动：
cd frontend && pnpm install && pnpm build:antd
```

## 发布与版本

推送标签即可自动发布：

```bash
git tag v1.0.0
git push origin v1.0.0
```

`Release` 工作流会：

1. 交叉编译 Windows / Linux / macOS（amd64 / arm64）的 `wzai-bot` 与 `wzai`；
2. 打包发布包（二进制 + `resources/` + `templates/` + `cli/`）与 CLI npm tarball；
3. 以**上一个 tag 到当前 tag 之间的提交记录**生成发布说明；
4. 创建 GitHub Release 并上传全部产物。

## 文档

- 在线文档：https://wzaidev.github.io/wzai/
- 快速开始：`docs/guide/quick-start.md`
- 配置指南：`docs/guide/configuration.md`
- CLI 参考：`docs/cli.md`
- 常见问题：`docs/troubleshooting.md`
- 开发指南：`docs/development.md`

## 参与贡献

欢迎提交 Issue 与 PR。提交信息请遵循 **gitmoji** 风格，例如 `✨ feat(cli): add setup wizard`、`🐛 fix(agent): ...`。详见 [CONTRIBUTING.md](CONTRIBUTING.md) 与 [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md)。

安全问题请按 [SECURITY.md](SECURITY.md) 私下报告。

## License

[MIT + No Capture License (MITNC-1.1)](LICENSE) — **Source-Available License (Not OSI Open Source)**

`SPDX-License-Identifier: LicenseRef-MITNC-1.1` · Copyright © 2026 The Shop

本项目基于 MIT 许可，并附加 Claude-GPL 条件与 No Capture License (MITNC-1.1) 条款；完整条款以 [LICENSE](LICENSE) 为准。使用、分发或训练前请阅读其中的 Excluded Party / Excluded Uses 等限制。第三方组件（如 `frontend/` 下的 Vben Admin）保留其各自原始许可。
