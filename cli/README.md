# wzai

[wzai-next](https://github.com/wzaidev/wzai) 的开箱即用命令行工具：配置向导、启动器、诊断与构建助手。零运行时依赖（Node.js 18+，ESM）。

## 安装

```bash
npm install -g wzai
# 或免安装直接运行
npx wzai init
```

## 快速开始

```bash
wzai init          # 交互式向导，生成 .wzai/ 部署目录
wzai start         # 校验配置并启动；npm 安装版首次会下载预编译运行时
wzai doctor        # 环境 / 配置 / 端口诊断
wzai config show   # 查看配置（API Key 脱敏）
```

源码仓库用法：

```bash
node cli/bin/wzai.mjs init
node cli/bin/wzai.mjs start
```

从源码运行时首次 `start` 需要 Go 1.26+ 自动编译；npm 安装版首次 `start` 会从 GitHub Releases 下载对应平台的预编译运行时（Windows / Linux / macOS，amd64 / arm64）到 `~/.wzai/runtime/`，无需安装 Go。

完整参数、配置指南与常见问题见 [文档站](https://wzaidev.github.io/wzai/) 或仓库根目录 `README.md`。

## 开发

```bash
node --test cli/test/*.test.mjs
node --check cli/bin/wzai.mjs
npm pack --dry-run
```

发布前 `prepack` 会自动将仓库的 `templates/`、`wzai/prompts` 与 `wzai/locales` 打包进 npm 包，`postpack` 清理临时目录。

## License

[MIT + No Capture License (MITNC-1.1)](https://github.com/wzaidev/wzai/blob/main/LICENSE) — Source-Available License (Not OSI Open Source)。Copyright © 2026 The Shop。
