<p align="center">
  <img src="docs/public/logo.svg" width="96" alt="wzai logo" />
</p>

<h1 align="center">wzai</h1>

<p align="center">
  <strong>wzai 统一运行时：开箱即用的聊天机器人（wzai Bot + Human Agent）与自主 Agent</strong>
</p>

<p align="center">
  <a href="https://github.com/wzaidev/wzai/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/wzaidev/wzai/actions/workflows/ci.yml/badge.svg" /></a>
  <a href="https://github.com/wzaidev/wzai/releases"><img alt="Release" src="https://img.shields.io/github/v/release/wzaidev/wzai?include_prereleases" /></a>
  <a href="https://www.npmjs.com/package/@wzai/cli"><img alt="npm" src="https://img.shields.io/npm/v/@wzai/cli?color=cb3837&label=npm%20@wzai%2Fcli" /></a>
  <a href="https://wzaidev.github.io/wzai/"><img alt="Docs" src="https://img.shields.io/badge/docs-VitePress-0284c7" /></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-MITNC--1.1%20(Source--Available)-22c55e" /></a>
</p>

---

## 快速开始

需要 **Node.js 18+**。npm 安装版无需 Go；从源码构建需要 **Go 1.26+**。

### 用 npm 安装（推荐）

```bash
npm install -g @wzai/cli
wzai init      # 只问模型/API Key/接入方式，生成 .wzai/ 并初始化数据库
wzai start     # 启动；首次 init/start 会自动下载预编译运行时
```

不想全局安装可以直接运行：

```bash
npx @wzai/cli init
npx @wzai/cli start
```

### 从源码运行

```bash
git clone https://github.com/wzaidev/wzai.git
cd wzai
npm run wzai -- init
npm start
```

### 非交互初始化

```bash
# DeepSeek + 本地控制台
wzai init --yes --provider deepseek --api-key sk-xxx --adapter stdin
wzai start

# 本地 Ollama，无需 API Key
wzai init --yes --provider ollama --model qwen2.5:7b
```

源码仓库中把 `wzai` 换成 `node cli/bin/wzai.mjs`（或 `npm run wzai -- ...`）。

## 统一运行时

wzai 只有一个运行时二进制 `bin/wzai`，没有独立的 bot / core 部署模式：

- **`wzai init`**：只询问模型服务商、API Key 与接入方式；昵称/端口/WebUI/OneBot 连接参数均用默认值，生成配置后初始化 SQLite 数据库 `data/wzai.db`。
- **`wzai start` / 直接运行 `bin/wzai`**：默认启动 wzai Bot + Human Agent（Agent 核心已内嵌），提供 wzai WebUI（默认 `127.0.0.1:8080`）与 Human Agent WebUI（默认 `127.0.0.1:8010`）。
- **`human` 是原生常驻核心插件**：与宿主共享部署目录、配置与生命周期，不可禁用/热卸载/热重载；`/api/health` 聚合 human、adapters、WebUI 状态。
- **`bin/wzai core run`**：高级用法，直接运行原 Agent 核心（适合只需要核心的场景）；这不是另一套部署模式，统一部署目录同样可用。
- 支持的消息接入方式：`stdin`（本地控制台）、`onebot11-ws`（正向 WS）、`onebot11-reverse`（反向 WS）。
- 支持的模型服务商：DeepSeek、OpenAI、OpenRouter、SiliconFlow、Ollama 或自定义 OpenAI 兼容接口。

`wzai init` 只生成一套统一部署目录；旧版 bot 布局（`human/config` + `wzai.yaml instance_dir: human`）与旧版 core 布局（仅根 `config/*.toml`）仍会被 CLI 自动识别并兼容启动。

## 常用命令

```bash
wzai init                   # 交互向导（默认生成 .wzai/）
wzai start                  # 校验配置并启动
wzai doctor                 # 检查环境、配置、资源和端口
wzai config show            # 查看配置（API Key 脱敏）
wzai config validate        # 校验配置
wzai config edit            # 编辑模型配置
wzai config wizard          # 重新运行向导
wzai build --rebuild        # 编译 wzai 到 bin/wzai（仅源码仓库）
wzai docs build             # 构建文档站（仅源码仓库）
```

所有命令都可加部署目录参数，例如 `wzai start ./my-bot` 或 `--dir ./my-bot`。`--help` 查看完整选项。

## 部署目录

```text
.wzai/                              # 默认部署目录（已忽略）
├─ .wzai-meta.json                  # 向导元数据（schema 2，不含密钥）
├─ wzai.yaml                        # 框架配置；plugin_configs.human.instance_dir: "."
├─ config/
│  ├─ bot_config.toml               # Human Agent / 核心配置
│  ├─ model_config.toml             # 模型与 API Key
│  └─ core/access-control.json      # 核心访问控制默认配置
├─ data/  logs/
└─ plugins/  plugins_ext/
```

API Key 只保存在本地部署目录，请勿提交到仓库。

## 仓库结构

```text
.
├─ cli/                    # 命令行工具（npm 包 @wzai/cli，零运行时依赖）
├─ docs/                   # VitePress 文档站
├─ templates/              # 统一部署目录的初始化配置模板
├─ wzai/                   # wzai Bot、Human Agent 与内嵌 Agent 核心真源（Go）
├─ internal/ pkg/ cmd/     # 根 Go 模块（由 wzai/ 同步的镜像与旧入口）
├─ frontend/               # WebUI 前端源码（Vben，pnpm）
├─ scripts/                # 同步与全量校验脚本
└─ .github/                # CI、文档部署、Release 工作流与模板
```

## 开发

```bash
# 全量门禁：同步漂移检查 + 双模块 build/vet/test
python scripts/verify_all.py --test-timeout 300s

# CLI 与文档
npm run cli:test
npm run cli:check
npm run docs:build
```

修改 Agent 核心相关文件时，只改 `wzai/`，然后运行 `python scripts/sync_agent_core.py` 同步根模块镜像；不要手改根目录镜像文件。

前端构建：

```bash
node cli/bin/wzai.mjs build --frontend
```

## 发布

推送 `v*` 标签会触发 `Release` 工作流：

```bash
git tag v1.0.0
git push origin v1.0.0
```

工作流会交叉编译 Windows / Linux / macOS（amd64 / arm64）的统一 `wzai` 运行时（打包后为 `bin/wzai` / `bin/wzai.exe`），打包平台压缩包和 CLI tarball，根据上一个 tag 到当前 tag 之间的提交生成发布说明并创建 GitHub Release。仓库配置 `NPM_TOKEN` secret 后还会同步发布 npm 包 `@wzai/cli`。

## 文档

- 在线文档：https://wzaidev.github.io/wzai/
- [安装与发布包](docs/guide/installation.md)
- [快速开始](docs/guide/quick-start.md)
- [配置指南](docs/guide/configuration.md)
- [CLI 参考](docs/cli.md)
- [常见问题](docs/troubleshooting.md)
- [开发指南](docs/development.md)

## 贡献与许可

欢迎提交 Issue 和 PR。提交信息请使用 gitmoji 风格，例如 `✨ feat(cli): add setup wizard`；详见 [CONTRIBUTING.md](CONTRIBUTING.md)。安全问题请按 [SECURITY.md](SECURITY.md) 私下报告。

本项目采用 [MIT + No Capture License (MITNC-1.1)](LICENSE)：**Source-Available License（非 OSI 开源）**，`SPDX-License-Identifier: LicenseRef-MITNC-1.1`，Copyright © 2026 wzaidev。第三方组件（如 `frontend/` 下的 Vben Admin）保留其原始许可。
