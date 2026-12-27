---
layout: home
hero:
  name: wzai-next
  text: 开箱即用的智能聊天与自主 Agent 运行时
  tagline: wzai Bot × Maisaka Agent · 一条命令完成配置、启动和诊断
  image:
    src: /logo.svg
    alt: wzai-next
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
    details: 交互式选择运行模式、模型服务商、接入方式，自动生成可运行配置，不再手写一长串 TOML/YAML。
  - icon: 🤖
    title: 双运行时
    details: 完整模式包含 wzai Bot + Human Agent；也可以只用 Maisaka Agent 核心。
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
# npm 包名：wzai，零运行时依赖
npm install -g wzai

# 交互向导：生成 .wzai/ 全部配置
wzai init

# 启动（首次自动下载对应版本的预编译运行时，无需 Go）
wzai start
```

```bash [非交互一行初始化]
wzai init --yes \
  --provider deepseek --api-key sk-你的Key \
  --adapter stdin --nickname 小助手

wzai start
```

```bash [从源码仓库]
# 向导会询问几个问题并生成 .wzai/
npm run wzai -- init

# 启动（首次自动编译 Go 二进制，需要 Go 1.26+）
npm start
```

:::

> 需要 Node.js 18+；npm 安装版与 GitHub 发布包无需 Go。源码仓库从 `wzai start`/`wzai build` 需要 Go 1.26+。

## 仓库包含什么

| 目录 | 说明 |
| --- | --- |
| `wzai/` | wzai Bot 主模块：IM 适配器、插件、WebUI、Human Agent 插件 |
| `internal/`、`pkg/`、`cmd/maibot/` | Maisaka Agent 核心模块（与 `wzai/internal` 同步的镜像） |
| `frontend/` | Vben WebUI 前端源码 |
| `cli/` | 开箱即用 CLI（npm 包 `wzai`，Node.js / ESM，零运行时依赖） |
| `templates/` | 各模式默认配置模板 |
| `docs/` | 你正在阅读的 VitePress 文档站 |

详细说明见 [项目简介](/guide/introduction) 与 [仓库结构与开发](/development)。
