<p align="center">
  <img src="docs/public/logo.svg" width="96" alt="wzai logo" />
</p>

<h1 align="center">wzai</h1>

<p align="center">
  <strong>wzai Bot + wzai Agent：开箱即用的聊天机器人与自主 Agent 运行时</strong>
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
wzai init      # 回答几个问题，生成 .wzai/ 配置
wzai start     # 启动；首次会自动下载预编译运行时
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

# 仅运行 wzai 核心（不接入 IM）
wzai init --yes --mode core --provider deepseek --api-key sk-xxx
```

源码仓库中把 `wzai` 换成 `node cli/bin/wzai.mjs`（或 `npm run wzai -- ...`）。

## 两种运行模式

| 模式 | 说明 | 默认 WebUI |
| --- | --- | --- |
| `bot`（默认） | wzai Bot + Human Agent：IM 适配器、插件、WebUI、人格、记忆、技能与工具 | Bot `127.0.0.1:8080`；Agent `127.0.0.1:8010` |
| `core` | 仅 wzai Agent 核心，不接入 IM | Agent `127.0.0.1:8010` |

支持的消息接入方式：`stdin`（本地控制台）、`onebot11-ws`（正向 WS）、`onebot11-reverse`（反向 WS）。配置的模型服务商：DeepSeek、OpenAI、OpenRouter、SiliconFlow、Ollama 或自定义 OpenAI 兼容接口。

## 常用命令

```bash
wzai init                   # 交互向导（默认生成 .wzai/）
wzai start                  # 校验配置并启动
wzai doctor                 # 检查环境、配置、资源和端口
wzai config show            # 查看配置（API Key 脱敏）
wzai config validate        # 校验配置
wzai config edit            # 编辑模型配置
wzai config wizard          # 重新运行向导
wzai build --rebuild        # 编译 Go 二进制（仅源码仓库）
wzai docs build             # 构建文档站（仅源码仓库）
```

所有命令都可加部署目录参数，例如 `wzai start ./my-bot` 或 `--dir ./my-bot`。`--help` 查看完整选项。

## 部署目录

```text
.wzai/                              # 默认部署目录（已忽略）
├─ .wzai-meta.json                  # 向导元数据（不含密钥）
├─ wzai.yaml                        # bot 模式框架配置
├─ config/chat/*.json               # bot 模式聊天插件默认配置
├─ config/core/access-control.json
├─ human/config/bot_config.toml     # Human Agent 配置
├─ human/config/model_config.toml   # 模型与 API Key
├─ human/data/  human/logs/
└─ data/  logs/
```

`core` 模式使用 `config/bot_config.toml`、`config/model_config.toml`、`data/` 和 `logs/`。API Key 只保存在本地部署目录，请勿提交到仓库。

## 仓库结构

```text
.
├─ cli/                    # 命令行工具（npm 包 @wzai/cli，零运行时依赖）
├─ docs/                   # VitePress 文档站
├─ templates/              # 初始化配置模板
├─ wzai/                   # wzai Bot 与 Agent 核心真源（Go）
├─ internal/ pkg/ cmd/     # 根 Go 模块（由 wzai/ 同步的镜像与独立入口）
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

工作流会交叉编译 Windows / Linux / macOS（amd64 / arm64）的 `wzai-bot` 与 `wzai`，打包平台压缩包和 CLI tarball，根据上一个 tag 到当前 tag 之间的提交生成发布说明并创建 GitHub Release。仓库配置 `NPM_TOKEN` secret 后还会同步发布 npm 包 `@wzai/cli`。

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

本项目采用 [MIT + No Capture License (MITNC-1.1)](LICENSE)：**Source-Available License（非 OSI 开源）**，`SPDX-License-Identifier: LicenseRef-MITNC-1.1`，Copyright © 2026 yeqiu6080。第三方组件（如 `frontend/` 下的 Vben Admin）保留其原始许可。
