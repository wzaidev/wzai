# Changelog

本项目的所有重要变更都会记录在此文件。格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)，提交遵循 gitmoji 风格。

## [Unreleased]

### ✨ Added

- **核心仓库只保留适配器/插件抽象层**：将内置 `gooq` 适配器移出主模块（移除 `wzai/adapter/gooq`、blank import 与 `github.com/wzaidev/gooq` 依赖），主模块默认只内置 `stdin` 与 `onebot11` 基础适配器；`gooq` 作为独立 Go module 的可选外置插件发布在 [wzaidev/wzai-official-extras](https://github.com/wzaidev/wzai-official-extras)，保持独立 AGPL-3.0-only 许可，不进入核心构建/依赖/发布包。
- **官方外置适配器仓库 `wzai-official-extras`**：移植 AstrBot 的 18 个协议适配器（Telegram、Discord、Slack、Mattermost、Misskey、KOOK、Satori、LINE、WebChat、aiocqhttp/OneBot v11、QQ 官方 WebSocket/Webhook、钉钉、飞书、企业微信、企业微信智能机器人、个人微信 OpenClaw/iLink、微信公众号）+ `gooq`，共 19 个独立 Go module，以 `go build -buildmode=c-shared` 动态库发布，提供共享 SDK、模板、索引生成脚本、CI/Release 工作流与 `index.json`（schema 1）。
- **WebUI 插件市场 `/control/market`**：支持添加/删除/刷新插件索引源（首次初始化默认附带官方源）、浏览目录（来源/平台可用性/权限徽章/版本）、按当前平台下载并校验 SHA-256 后一键安装/更新/卸载到 `plugins_ext/`、原子写入与回滚、审计记录、权限待批准提示；提供 `/api/plugins/market/{sources,catalog,installed,install,update,uninstall}` API。
- **外置适配器异步事件轮询协议 `adapter.poll`**：插件后台 goroutine 通过有界线程安全队列收集 `adapter.emit`（`bot_connected`/`bot_disconnected`/`event`/`log`），宿主周期轮询排空，兼容 `CGO_ENABLED=0` 宿主无回调指针的场景；串行化原生插件调用避免并发重入；完善事件字段映射（`sender.role` owner/admin/member、`card`、`group_*`、秒/毫秒时间归一化、`at`/`mentioned`/`IsToMe`、`QuoteID`、图片附件、`notice_*`/`request_*`），`bot_id` 缺失不再误用首个 bot。
- **多 Agent 同时在线**：解除单活跃 Agent 限制，按 bot 绑定把消息并发路由到对应 Agent（歧义 fail closed）；会话/私聊 canonical 会话按 agent 命名空间隔离，操作员权限按 Agent 作用域隔离；Agent 级人格/回复风格/模型/sandbox_target 作为默认配置，群级覆盖优先；`/api/agents` 与 health 增加在线/路由状态。
- **群级沙盒目标与辅助任务群级模型**：`group_settings.sandbox_target` 下传到工具执行 context，MultiExecutor 优先级为显式参数 > 群级 > Agent 默认 > 唯一目标 > 本地，未知目标 fail closed；压缩摘要、记忆自动化、VLM、智能审批 judge、review、子代理与学习循环等辅助 LLM 调用通过 context 捕获并复用当前群的模型覆盖，不跨群泄漏。
- **Bundle 外置插件 ABI**：一个动态库可通过 `plugin.register` 声明 `kind: "bundle"` 与多个适配器，宿主按适配器独立注册/权限审批/schema/启停；方法经 `bundle.dispatch` 路由，共享底层库引用计数与调用串行锁；支持重扫复用父库与独立释放。
- **Alpine/musl 插件市场支持**：市场识别 musl libc 平台（`linux-musl-amd64`/`linux-musl-arm64`）并允许 `kind: "bundle"`。
- **LLM 调用可靠性与协议增强**：提供方支持多密钥池（`api_keys` 合并去重、按 `Retry-After`/`key_cooldown` 冷却轮换，OpenAI Chat/Responses/Gemini/Anthropic 共用，全冷却时明确报错不忙等）；`llm.Error` 增加 `RetryAfter` 并解析 `Retry-After`/`Retry-After-Ms`/`x-ratelimit-reset-*`，新增 `ErrOverloaded`（529）；Manager 改为指数退避 + 抖动 + `retry_max_interval` 上限，等待可被 ctx 立即取消，非重试错误不重试，保留最后一次候选错误；Tracker 按错误类型冷却并支持 half-open 单探测恢复，修复同名不同提供方模型健康冲突与全部候选跳过时返回 nil 错误的问题；OpenAI Chat 支持 `force_stream_mode` SSE 流式聚合（文本/推理/多 tool_calls/usage、空闲超时、`OnDelta`）与 `first_token_timeout` 候选切换；新增 Anthropic Messages 原生客户端（system/tools/tool_use/tool_result/image、prompt caching、usage/错误分类、`/v1/models`、`ListModels`）；think 标签同时兼容 `</think>` 与旧 `</response>`；新增 Manager/Tracker 可观测统计（不含密钥明文）。
- **模型配置文档补充**：`docs/guide/configuration.md` 增加多密钥池、key 冷却、重试/退避、流式/强制流式、首 token/流空闲超时、prompt caching、故障切换与 Anthropic 协议字段说明。
- **WebUI 模型与供应商一站式向导 `/control/models`**：预设（DeepSeek/OpenAI/Anthropic/Gemini/OpenRouter/SiliconFlow/Ollama/Moonshot/智谱/通义/Groq/Mistral/xAI/自定义）→ 粘贴 Key（多行多 Key 去重、只显示掩码与数量）→ 测试并拉取模型 → 选择模型/默认主模型 → 绑定角色（默认 `planner/replyer/utils/fast_model`，可改）→ 原子保存并热重载；页面还支持供应商测试/编辑/删除、单模型 upsert/删除、12 个任务角色绑定编辑与重新加载配置，只读用户不发写请求。新增 `GET /api/model/config`、`GET /api/model/presets`、`POST /api/model/providers/test`、`POST /api/model/providers`、`DELETE /api/model/providers/{name}`、`POST/DELETE /api/model/models`、`PUT /api/model/tasks/{task}`、`POST /api/model/reload`（均挂 `PermAI`）；新增 `config.LoadModelConfigFile` / `SaveModelConfigAt`（临时文件 + fsync + rename，0600）/ `NormalizeModelConfig`；`System` / `agent.Runtime` / human `Service` / webui `RuntimeBridge` 增加 `ReloadModelConfig` 热重载链路，保存后立即重建 LLM 客户端与密钥池，热重载失败以 `reload_error` 提示但配置已落盘。新增后端 `model_providers_test.go` 覆盖密钥安全、追加/清空/掩码、测试接口多协议路由、模型与任务绑定、删除清理、磁盘重载、权限 401/403 与并发写。
- **回合中交互队列（Interaction Inbox）**：回合运行期间收到的私聊/群聊提及消息或宿主 `OfferInteraction` 输入进入有界 FIFO 队列，在下一个安全点（下一次 planner 调用前，通常是工具轮次之间）以普通 `user` 消息注入上下文，来源元数据不进入 provider payload；支持 `RevokeInteraction`（`revoked`/`not_found`/`too_late`）与未消费 IM 消息回收到正常消息队列，回合结束自动回收并重新调度。
- **系统提示 canary 泄漏防护与工具循环收尾**：每个 Runtime 生成随机 canary 注入系统提示 `<HIDDEN>` 标签，同时扫描模型正文与 reasoning，命中即清空响应、中止回合并仅发送通用兜底回复（不把泄漏内容写入历史/记忆）；`ToolLoopGuard` 判定重复卡死后注入 give-up 提示并执行一次无工具 planner 收尾回答，与预算耗尽宽限收尾共用 `finalAnswerWithoutTools`。
- **MCP URL 简写与 userinfo Basic Auth**：`BuildServerRuntimeConfig` 支持 `stdio://["cmd","arg1",...]`、`sse://host/path`（等价 `sse+http://`）、`streamable://host/path`（等价 `streamable+http://`）、`sse+https://` / `streamable+https://`，未指定 transport 时按 URL 路径（`/sse` 与其他）推断；URL 中的 `user:pass@` 会被剥离并转换为 `Authorization: Basic ...` 请求头（显式 Authorization 头或 bearer 配置优先）。


## [1.2.0] - 2026-12-28

### ✨ Added

- **gooq QQ 协议适配器**：内置 `gooq` adapter，支持多实例、PC app profiles、session + appinfo sidecar 持久化、signer 配置（gooq-v1/compat-v2/legacy）、扫码登录二维码、离线/重连、群/私聊消息收发、群成员角色上报、撤回与基础能力；移除旧的 icqq/lcgq 依赖与不可移植 replace；
- **外置插件权限模型**：插件在 `plugin.register` 声明权限，`terminal` / `network` / `filesystem` 为敏感权限，需 wzai 显式批准后加载/启动；授权记录与审计写入 `data/plugin_permissions.json`，文件损坏 fail closed；宿主 API `host.exec` / `host.http` / `host.readFile/writeFile` 强制校验，`host.call` 校验 slot 归属；
- **外置插件 WebUI 管理**：`/control/plugins` 页面与外置插件状态/批准/撤销/重载 API；
- **运行时控制面接线**：默认 Agent 幂等引导与 bot → Agent 路由；群级覆盖（门控/关键词/人格/风格/群记忆开关）与群级模型覆盖（加密 API Key，仅本群生效）；`sandbox_targets` 接入 MultiExecutor/SSH 工具执行；IM 身份 canonical 解析用于跨平台权限与同 Agent 内私聊会话/记忆归属；
- **Unix 外置插件加载器**：实现 `dlsym` 符号解析、允许 `callFn==0` 的 Go c-shared 插件、导出 `plugin_shutdown`；插件 reload 精确路径匹配；
- **SSH 沙盒执行层**：`internal/computer` Executor 抽象与纯 Go SSHExecutor（主机密钥校验/known_hosts/指纹、路径限制与符号链接防护、命令/网络/只读策略、大小限制、超时取消），控制面新增 `host_key_fingerprint` / `known_hosts_path` 字段。

### 🔧 Changed

- 许可证改为 **GNU AGPL v3.0 or later with Additional Terms**（`SPDX-License-Identifier: AGPL-3.0-or-later`）：基础许可替换为 AGPL-3.0-or-later，原 Claude-GPL Condition 与 No Capture Restrictions 作为 Exhibit A 附加条款保留（若附加条款不可执行以 AGPL 基础许可为准）；
- Release 工作流：Linux amd64/arm64 使用 `CGO_ENABLED=1` 构建以支持 native 外置插件，Windows 保持纯 Go + syscall 加载，macOS 发布包使用纯 Go 构建（原生插件需本地 cgo 构建）；
- 依赖更新：gin 1.12.0、go-toml/v2 2.4.3、x/image 0.49.0、x/sys 0.51.0、x/text 0.45.0；Actions setup-go@v7、upload-artifact@v7、download-artifact@v8、upload-pages-artifact@v5、deploy-pages@v5；
- npm 包 `@wzai/cli` 升级至 1.2.0，首次运行时下载新增系统代理回退（PowerShell / fetch / curl / gh）与 `WZAI_RUNTIME_URL` 覆盖；
- `/api/auth/status` 公开注册策略信息。

### 🐛 Fixed

- 修复内嵌 core WebUI 阻塞 human 插件初始化、宿主实例目录与账号 DB 路径不一致等问题；
- 修复 `v1.1.0`/`v1.1.1` 跨平台构建（非 Windows `resumeProcess` 空实现、Linux/macOS 构建矩阵）；
- 公开认证状态、插件权限审计、群级模型覆盖与多目标 SSH 执行器安全边界测试。

## [1.1.1] - 2026-12-27

### 🐛 Fixed

- 修复 `wzai` npm 安装版首次下载预编译运行时在 Windows 系统代理环境下失败的问题：优先使用 PowerShell（读取 WinINET 系统代理），并依次回退 Node fetch、curl、`gh release download`；支持 `WZAI_RUNTIME_URL` 指向镜像/本地地址，延长慢速网络下载超时。

### 🐛 Fixed（1.1.0）

- 修复 `v1.1.0` 跨平台构建：非 Windows 平台补充 `resumeProcess` 空实现，Linux/macOS/Windows amd64+arm64 均可编译；
- `/api/auth/status` 公开注册策略（mode/审批/default group），登录注册页可读取当前策略。

## [1.1.0] - 2026-12-27

### ✨ Added

- 统一运行时：单二进制 `bin/wzai` 默认启动 Bot + Human Agent，`wzai core run/config/db/auth/plugin` 提供核心子命令；
- CLI `init` 精简为只询问数据库（SQLite/PostgreSQL）与 root 账号，模型、API Key、接入方式与 Agent 都在登录 WebUI 后台后配置；初始化自动创建数据库 schema 与 root 账号；
- 数据库支持 SQLite 与 PostgreSQL 双后端（`[database]` 配置、`WZAI_DB_TYPE` / `WZAI_DATABASE_URL` 覆盖、连接池、PG 纯 Go 驱动）；
- 本地账号与多 Agent 控制面：root 全局管理员、注册策略（关闭/邀请码/开放/IM 自动创建 + 审批）、账号禁用/启用/重置密码、Owner/Admin/Viewer 成员权限、Agent 与机器人绑定、IM 身份绑定/合并、审计日志、策略与配额、敏感项二次验证；
- 群主/管理员可通过 `.group manage` 获取群级配置入口（登录 wzai 账号后配置群级人格/触发/关键词/群记忆与自带加密的群级模型）；`.auth login/register/bind/unbind/status` 支持一次性 IM 登录链接（`/auth/im?token=...`）；
- SSH 沙盒：每个 Agent 可管理多个 SSH 目标，凭据 AES-GCM 加密存储；`internal/computer` 新增 Executor 抽象与纯 Go SSHExecutor（主机密钥校验、路径限制/符号链接防护、命令/网络/只读策略、大小限制）；
- 外置插件/外置适配器补齐：`adapter.start/stop/send/api/instances` 的 host 回调与协议错误处理、`host.call` 兜底、`plugin.shutdown` 必达、`external.*.enabled` 缺省启用与 `priority` 生效、跨平台 C 示例与行为测试；
- WebUI 控制面页面：数据库账号登录/注册/IM 落地页、个人 IM 身份绑定、用户/注册/邀请码/策略配额/审计、Agent 成员/机器人/群配置/SSH 沙盒与敏感揭示，Vben 前端重新构建并同步 `wzai/webui_dist`；
- `human` 原生常驻插件：启动即校验运行状态，禁止禁用/热卸载/热重载，`/api/health` 聚合 human、adapters、WebUI 状态，修复 human YAML 整数配置解析，宿主支持真正重启（退出码 42），默认实例目录改为部署根 `"."`；修复内嵌 core WebUI 阻塞 human 启动的问题；
- Go 内部 `maisaka` 包重命名为 `wzai`（`wzai/internal/wzai`），可见日志/标题/系统提示统一为 wzai；
- npm 包升级为 `@wzai/cli@1.1.0`（命令 `wzai`），版权归 `wzaidev`；
- 清理已废弃的 `config/chat/*.json` 默认配置。

### ✨ Added（历史）

- 开箱即用 CLI（`cli/`，Node.js ESM 零运行时依赖）：`init` 交互向导、`start` 自动编译与启动、`doctor` 诊断、`config show/validate/edit/path/wizard`、`build`、`docs`；
- VitePress 文档站（`docs/`）：快速开始、配置指南、CLI 参考、Agent 能力、开发与排查文档；
- 仓库工程化：贡献指南、行为准则、安全策略、Issue/PR 模板、Dependabot、CI / Docs / Release 工作流；
- 发布 npm 包 [`@wzai/cli`](https://www.npmjs.com/package/@wzai/cli)（命令 `wzai`）：`npm install -g @wzai/cli` 或 `npx @wzai/cli` 即可初始化与启动；npm 包自带模板/prompts/locales，首次 init/start 自动下载对应版本预编译运行时（无需 Go）；
- 推送 `v*` 标签自动跨平台编译统一 `wzai`、打包发布包与 CLI tarball、发布 npm 包 `@wzai/cli`（配置 `NPM_TOKEN` 时），并以 tag 间提交记录生成发布说明；
- 统一品牌名称为 **wzai**（清理 `wzai-next`、`Maisaka` 等旧称），npm 包名改为 `@wzai/cli`；
- 配置模板目录 `templates/`，内置 Agent / Human Agent / 外接 Planner / ACP 外接 Agent 等能力。

### 🔧 Changed

- 仓库地址更名为 https://github.com/wzaidev/wzai ，文档站同步迁移至 https://wzaidev.github.io/wzai/ ；
- 许可证改为 **MIT + No Capture License (MITNC-1.1)**（`SPDX-License-Identifier: LicenseRef-MITNC-1.1`，Source-Available，非 OSI 开源；含 Claude-GPL 条件与 Excluded Party / Excluded Uses 限制）；
- 整理工作区：移除本地开发笔记、迁移脚本、运行数据库与个人示例配置；新增忽略规则避免运行数据与密钥进入仓库；
- `wzai examples` 与默认聊天配置改为中性、可直接使用的模板。

## [1.0.0] - 2026-12-27

- 🎉 初始公开版本。
