# 仓库结构与开发

## 源码组织

运行时唯一入口为 `wzai/cmd/wzai`（统一二进制 `bin/wzai`）：默认启动 wzai Bot + Human Agent，`wzai core run` 运行内嵌 Agent 核心。`wzai/cmd/maisaka` 是旧入口，不再用于构建或发布。

本仓库保留两个 Go module：

| 路径 | module | 说明 |
| --- | --- | --- |
| 根目录 | `github.com/maibot/maibot` | Agent 核心镜像（由 `wzai/` 同步），用于核心测试，不再编译发布 |
| `wzai/` | `github.com/wzai/wzai` | wzai 主模块：Bot、Human Agent 插件、内嵌 Agent 核心与统一入口 `cmd/wzai` |

**修改规则**：Agent 核心相关源码只修改 `wzai/` 下的真源，然后运行同步脚本更新根模块镜像，不要手改根目录镜像文件：

```bash
python scripts/sync_agent_core.py           # 同步 wzai -> 根模块
python scripts/sync_agent_core.py --check   # CI 漂移检查
python scripts/sync_agent_core.py --prune   # 同步并删除镜像中多余文件
```

同步范围为 `internal/`、`pkg/`、`prompts/`、`locales/`、`cmd/maisaka/`，并替换 import 前缀。

## 目录速览

```text
.
├─ cli/                      # Node.js CLI（npm 包名 @wzai/cli，零运行时依赖）
│  ├─ bin/wzai.mjs
│  ├─ scripts/               # prepack / postpack：打包模板与运行资源进 npm 包
│  ├─ src/
│  └─ test/
├─ docs/                     # VitePress 文档站
├─ templates/                # 统一部署目录的初始化模板（templates/wzai/）
├─ wzai/                     # 统一运行时真源（cmd/wzai 入口）
├─ internal/ pkg/ cmd/       # Agent 核心镜像与旧入口（由脚本同步）
├─ frontend/                 # Vben WebUI 前端（pnpm）
├─ scripts/                  # 同步与全量校验脚本
├─ .github/                  # Actions、Issue/PR 模板
└─ package.json              # 仓库根快捷脚本（CLI/docs/verify）
```

## 常用开发命令

```bash
# 全量校验（漂移检查 + 双模块 build/vet/test）
python scripts/verify_all.py --test-timeout 300s
python scripts/verify_all.py --fast

# 单模块测试
cd wzai && go test ./...
go test ./...

# CLI 检查、测试与 npm 打包检查
npm --prefix cli run check
npm --prefix cli test
cd cli && npm pack --dry-run && cd ..

# 文档本地预览 / 构建
npm run docs:dev
npm run docs:build

# 编译统一运行时到 bin/wzai(.exe)
wzai build --rebuild
```

## 前端构建

```bash
cd frontend
pnpm install
pnpm build:antd
# 将产物同步进 wzai/webui_dist
# 或使用：node cli/bin/wzai.mjs build --frontend
```

前端开发服务器：`pnpm dev:antd`（Vite，默认 5666，`/api` 代理到 `http://localhost:8080/api`）。

## 提交规范（Gitmoji）

提交信息使用 **gitmoji 风格**：`<emoji> <type>(<scope>): <subject>`

示例：

```text
✨ feat(cli): add setup wizard and launcher
📝 docs: add vitepress documentation site
👷 ci: add release workflow with tag commit notes
🐛 fix(agent): persist planner state on cancellation
♻️ refactor(core): simplify runtime configuration flow
```

常用类型：`✨ feat`、`🐛 fix`、`📝 docs`、`♻️ refactor`、`✅ test`、`👷 ci`、`🔧 chore`、`🎨 style`、`⚡ perf`、`🔒️ security`。

## 发布流程

1. 确保 `main` 分支 CI 全绿；
2. 打标签并推送：

   ```bash
   git tag v1.0.0
   git push origin v1.0.0
   ```

3. `Release` workflow 自动：
   - 校验 tag 版本与 `cli/package.json` 版本一致；
   - 交叉编译统一运行时 `wzai`（Windows / Linux / macOS，amd64 / arm64），每个平台发布包只包含一个 `bin/wzai`（Windows 为 `bin/wzai.exe`）；
   - 打包发布包 `wzai-<tag>-<os>-<arch>`（含二进制、`resources/`、`templates/`、`cli/`）与 CLI tarball；
   - 从**当前 tag 与上一个 tag 之间的提交记录**生成发布说明；
   - 创建 GitHub Release 并上传全部产物；
   - 若仓库 Secrets 中配置了 `NPM_TOKEN`，将 npm 包 `@wzai/cli` 发布到 npmjs（已存在同版本会自动跳过）。

本地发布 npm 包（`@wzai/cli`，`@wzai` 组织；`publishConfig` 已设置 public）：

```bash
cd cli
npm login
npm publish --access public
```

详见 [贡献指南](https://github.com/wzaidev/wzai/blob/main/CONTRIBUTING.md)。