---
layout: home
hero:
  name: wzai
  text: 开箱即用的智能聊天与自主 Agent 运行时
  tagline: wzai Bot + Human Agent + 内嵌 Agent 核心 · 一条命令完成配置、启动和诊断
  image:
    src: /logo.svg
    alt: wzai
  actions:
    - theme: brand
      text: 五分钟快速开始
      link: /guide/quick-start
    - theme: alt
      text: CLI 命令参考
      link: /cli
    - theme: alt
      text: GitHub 仓库
      link: https://github.com/wzaidev/wzai
features:
  - icon: 🧭
    title: 开箱即用向导
    details: 只问数据库（SQLite / PostgreSQL）与 root 管理员账号，自动生成统一部署目录并初始化数据库，不再手写一长串 TOML/YAML。
  - icon: 🤖
    title: 单一运行时
    details: 单个 wzai 二进制默认启动 wzai Bot + Human Agent，Agent 核心已内嵌；需要时也可用 wzai core run 直接运行核心。
  - icon: ⚡
    title: 统一 CLI
    details: init / start / doctor / config / build / docs，一个命令搞定配置校验、编译和启动。
  - icon: 🧩
    title: 原生 Agent 能力
    details: 记忆、笔记、技能、工具调用、子代理、ACP 外接 Agent 与实验性外接 Planner。
  - icon: 🔐
    title: 本地优先
    details: WebUI 默认绑定 127.0.0.1，API Key 保存在本地配置文件，运行数据独立放在部署目录。
  - icon: 🚀
    title: 自动发布
    details: 推送 v* 标签即触发 GitHub Actions 跨平台编译与发布，自动生成基于提交记录的发布说明。
---

## 立即开始

::: code-group

```bash [npm 安装（推荐）]
# npm 包名：@wzai/cli，零运行时依赖
npm install -g @wzai/cli

# 交互向导：只问数据库与 root 账号，生成 .wzai/、初始化数据库并创建 root
wzai init

# 启动（首次自动下载对应版本的预编译运行时，无需 Go）
# 模型 / API Key / 接入方式 / 适配器启动后登录 WebUI 后台配置
wzai start
```

```bash [非交互一行初始化]
wzai init --yes \
  --root-user root --root-password '你的root密码'

# 或 PostgreSQL
# wzai init --yes --db postgres --db-host 127.0.0.1 --db-port 5432 \
#   --db-user wzai --db-password '数据库密码' --db-name wzai --db-sslmode disable \
#   --root-password '你的root密码'

wzai start
```

```bash [从源码仓库]
# 向导会询问数据库与 root 账号并生成 .wzai/
npm run wzai -- init

# 启动（首次自动编译 wzai 到 bin/wzai，需要 Go 1.26+）
npm start
```

:::

> 需要 Node.js 18+；npm 安装版与 GitHub 发布包无需 Go。源码仓库从 `wzai start`/`wzai build` 需要 Go 1.26+。

## 仓库包含什么

| 目录 | 说明 |
| --- | --- |
| `wzai/` | wzai 主模块：IM 适配器、插件、WebUI、Human Agent 与内嵌 Agent 核心 |
| `internal/`、`pkg/`、`cmd/` | 根 Go 模块（Agent 核心镜像与旧入口，由 `wzai/` 同步） |
| `frontend/` | Vben WebUI 前端源码 |
| `cli/` | 开箱即用 CLI（npm 包 `@wzai/cli`，Node.js / ESM，零运行时依赖） |
| `templates/` | 统一部署目录的默认配置模板 |
| `docs/` | 你正在阅读的 VitePress 文档站 |

详细说明见 [项目简介](/guide/introduction) 与 [仓库结构与开发](/development)。