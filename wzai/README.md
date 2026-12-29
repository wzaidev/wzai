# wzai

高性能 Go 机器人框架 — mioku (TypeScript/bun) 的 Go 移植版，并借鉴了
[koishi](https://koishi.chat) 与 [Karin](https://github.com/KarinJS/Karin) 的设计。

## 特性

- **插件系统** — 编译进主体（builtin）+ CLIProxyAPI 风格的外部 `.dll/.so/.dylib` 加载
- **命令系统** — 声明式命令、别名、优先级、正则匹配、前缀可配、`permission` 角色
- **权限模型** — master / owner / admin / member 阶梯 + 作用域访问控制（user→group→global）
- **中间件管线** — 去重 → 等待回复 → 命令 → 路由处理器，任一环节可短路
- **会话交互** — `ctx.Prompt` / `ctx.WaitFor`：等待用户下一条消息（koishi prompt / karin ctx）
- **跨适配器去重** — 同一消息经多个适配器/账号上报时只处理一次（`dedup: true`）
- **服务架构** — 可复用服务层，插件声明式依赖（ai / config / help / screenshot / webui）
- **适配器** — 内置 OneBot v11（forward WS + reverse WS）、stdin 控制台；可选外置插件 gooq（QQ PC 协议，需 gooq signer，独立 module 与独立 AGPL-3.0-only 许可）
- **AI Skill 系统** — 插件注册 Skill，包含多个 AI 工具（OpenAI-compatible）
- **配置管理** — 插件独立 JSON 配置，fsnotify 热更新；框架配置热重载
- **运维命令** — `system` 插件提供 `.adapter` / `.plugin`（list/reload/disable）/ `.log`
- **日志落盘** — 自动写入 `logs/wzai-YYYY-MM-DD.log`，支持运行时调整级别

## 快速开始

```bash
cd examples/bot
go run .
```

首次启动读取 `wzai.yaml`。编辑 `adapters.onebotv11.instances` 接入 NapCat /
Lagrange / OneBot v11 实现端。其余 19 个官方外置适配器（AstrBot 18 个协议适配器移植 + QQ PC 协议 `gooq`）
由 [wzai-official-extras](https://github.com/wzaidev/wzai-official-extras) 以动态库发布，可在 WebUI `/control/market` 插件市场一键安装到 `plugins_ext/`（默认已附带官方索引源；`gooq` 为独立 Go module、独立 AGPL-3.0-only 许可，不进入主模块依赖）。安装后在后台配置 `adapters.<id>.instances` 并批准敏感权限（`gooq` 需要可用的 gooq signer 签名服务）。

## 项目结构

```
wzai/
├── core/            # 事件/消息/总线/中间件/命令/权限/去重/等待回复/配置/存储
├── adapter/
│   ├── onebotv11/   # OneBot v11（forward + reverse WS）
│   └── stdin/       # 控制台适配器（调试用）
├── service/
│   ├── ai/          # 多 provider AI 服务（OpenAI-compatible）
│   ├── config/      # 插件配置热加载
│   ├── help/        # 帮助注册中心（合并命令目录）
│   ├── screenshot/  # chromedp 截图服务
│   └── webui/       # 内置 Web 控制台（REST + SSE 日志）
├── plugin/
│   ├── system/      # 运维命令：适配器/插件/日志
│   ├── help/        # 帮助命令
│   ├── auth/        # WebUI 登录令牌命令
│   └── chat/        # 内置 AI 聊天插件
├── pluginabi/       # 外部插件 ABI / JSON-RPC 协议常量
├── pluginhost/      # 外部插件宿主（LoadLibrary + JSON-RPC）
├── cmd/wzai/        # CLI 入口
└── examples/
    ├── bot/         # 示例 bot 应用
    └── plugins/     # 外部插件示例（C / Go c-shared）
```

## 编写内置插件

```go
var Plugin = wzai.DefinePlugin(wzai.Plugin{
    Name:    "demo",
    Version: "1.0.0",
    Manifest: &wzai.PluginManifest{ // 可选：帮助信息 + 访问钩子
        Help: &wzai.PluginHelp{
            Title: "示例",
            Commands: []wzai.HelpCommand{{Cmd: "hello", Desc: "打个招呼"}},
        },
    },
    Setup: func(ctx *wzai.Context) (func(), error) {
        // 声明式命令：自动处理前缀、别名、权限、帮助
        ctx.Command(&core.Command{
            Name:        "hello",
            Aliases:     []string{"你好"},
            Description: "打个招呼",
            Permission:  core.RoleMember,
            Handler: func(c *core.CommandContext) {
                c.Reply("world", true)
            },
        })

        // 原始事件处理器（命令未匹配时才会执行）
        ctx.Handle("message", func(e *core.Event) {
            if e.Message.Text() == "ping" {
                e.Reply("pong", false)
            }
        })
        return func() { /* cleanup */ }, nil
    },
})
```

### 交互式对话

```go
ctx.Command(&core.Command{Name: "setname", Handler: func(c *core.CommandContext) {
    name := ctx.Prompt(c.Event, "请输入新名字（60 秒内）", 60*time.Second)
    if name == "" {
        c.Reply("已超时", false)
        return
    }
    c.Reply("好的，" + name, false)
}})
```

### 权限

```go
c.Role(c.Event)          // master | owner | admin | member
c.HasRight(c.Event)      // owner/admin 以上
c.IsOwner(e.UserID)      // 配置里的 owners
ref := c.Event.SessionID()  // 会话级状态键
```

`permission` 在命令层面自动生效；被拒时**静默丢弃**（不暴露命令存在）。
额外的作用域策略放在 `config/core/access-control.json`：

```json
{
  "version": 1,
  "global": { "plugins": { "chat": "allow" } },
  "groups": { "123456789": { "plugins": { "chat": "block" } } },
  "users":  { "987654321": { "plugins": { "system": "block" } } }
}
```

解析顺序 user → group → global，同一作用域内命令规则优先于插件规则；
owner/admin 不受这些规则限制（但仍受 `permission` 角色限制）。

## 事件路由

`core.BuildRoutes` 生成完整的层级路由，**每一级**都会命中：

```
adapter=onebotv11, notice.group.poke ->
  onebotv11:notice.group.poke
  onebotv11:notice.group
  onebotv11:notice
  onebotv11
  notice.group.poke
  notice.group
  notice
```

`ctx.Handle("message")` 接收所有消息；`ctx.Handle("notice.group.poke")` 只接收戳一戳。
路由以 `!` 开头（`ctx.Handle("!message.group", …)`）可绕过跨适配器去重。

## 外部插件

### C 插件（推荐）

```bash
# 需要 mingw-w64 (scoop install mingw-winlibs)
gcc -shared -o plugins_ext/echo.dll examples/plugins/echo_c/echo.c
```

插件通过 `pluginabi` 的 JSON-RPC 协议与宿主通信，支持
`plugin.register` / `plugin.setup` / `event.dispatch` / `host.reply` 等方法。

### Go 插件（c-shared）

```bash
CGO_ENABLED=1 go build -buildmode=c-shared -o plugins_ext/echo.dll ./examples/plugins/echo/
```

**注意**: Go c-shared 插件在 Windows 上存在已知问题（第二次调用时崩溃），建议使用 C 插件。

## 配置示例

见 `examples/bot/wzai.yaml`。凭据通过环境变量或外部密钥服务注入，源码中不写死。

OneBot v11 同时支持两种传输：

```yaml
adapters:
  onebotv11:
    instances:
      - name: napcat
        protocol: ws          # 主动连接实现端
        host: 127.0.0.1
        port: 3001
        token: ""
      - name: lagrange
        protocol: ws-reverse  # 实现端反向连接
        host: 0.0.0.0
        port: 3002
        path: /onebot
```

可选外置插件 gooq（QQ PC 协议，需外部 gooq signer；未配置 signer 时登录失败；独立 module 与独立 AGPL-3.0-only 许可，不进入主模块构建/依赖）：

```bash
git clone https://github.com/wzaidev/wzai-official-extras
cd wzai-official-extras/adapters/gooq
go mod tidy && go test ./...
# 推荐使用 extras 仓库构建脚本（Windows MinGW / Linux gcc / macOS clang）
python ../../scripts/build-adapters.py --platform windows-amd64 --only gooq --out-dir ../../dist
```

或在 `adapters/gooq` 内手动 `go build -buildmode=c-shared -o gooq.dll .`；将产物放入部署目录 `plugins_ext/`，或在 WebUI 插件市场 `/control/market` 直接安装。

把生成的 `gooq.dll` / `gooq.so` / `gooq.dylib` 放入部署目录 `plugins_ext/`（或 `external_dir`），后台或 `wzai.yaml` 配置示例：

```yaml
adapters:
  gooq:
    instances:
      - name: qq-main
        uin: 123456789
        app: linux                # linux | linux-39038 | linux-46494 | linux-54395 | mac | mac-52892 | mac-52194
        sign_url: http://127.0.0.1:8080
        sign_token_env: GOOQ_SIGN_TOKEN   # 或 sign_token / sign_token_file
        sign_format: gooq-v1      # gooq-v1 | compat-v2 | legacy
        preload: false
        session_renewal: false
        reconnect: true
        # session_path 留空 = data/gooq/<name>/session.json
```

多实例使用独立 session 文件；首次登录扫码二维码 URL 会写入日志并可通过实例信息查询。插件通过 `adapter.poll` 异步上报事件，支持群/私聊消息（正确填充群角色）、撤回/戳一戳/成员变动等通知；`adapter.send` 支持文本、@、图片、回复、表情，`adapter.api` 支持 `delete_msg` / `get_login_info` / `get_status`，未知方法返回 not supported。详细字段与构建说明见 `docs/guide/configuration.md` 与 https://github.com/wzaidev/wzai-official-extras/tree/main/adapters/gooq 。

## human 插件（aperson 整体并入 + chat 合并）

`plugin/human` 现在是 wzai 的**唯一聊天引擎**。aperson（MaiBot Go 移植）的
全部源码已并入本仓库：`internal/`（agent 内核）+ `pkg/agent`（公开门面）+
`prompts/` + `locales/`，不再依赖外部 `replace` 模块；
原 `C:\Users\seewo\Documents\aperson` 仓库是历史来源，改动请在这里做。

human = 原 chat 插件的拟人化外壳 + aperson 的 agent 内核：

| 能力 | 来源 | 说明 |
|---|---|---|
| 协议端/插件/命令体系 | wzai | OneBot v11、stdin、`.human` 命令组 |
| 聊天人格/心流/对话历史 | aperson | maisaka 推理循环，模型调度/熔断 |
| 长期记忆/笔记/技能 | aperson | A_Memorix + notes + SKILL.md |
| 命令审批门/工具鉴权 | aperson | authz.Policy + approval gate |
| 子代理/触发器 | aperson | 独立上下文派活、once/interval/daily |
| 昵称触发 | 原 chat | @ / 私聊 / 昵称命中才接话 |
| 群黑白名单 | 原 chat | 黑名单优先，白名单非空取白名单 |
| 每用户限流+去重 | 原 chat | 窗口限流、同句不重回 |
| 动态延迟 | 原 chat | 群越热闹开口越慢（延迟期间不丢消息） |
| 戳一戳回应 | 原 chat | 10 分钟冷却的被动回应 |

命令（查询 member / 写入与执行 admin）：

```
.human                  查看人格与能力状态
.human task <任务>      把任务交给子代理（独立上下文，不阻塞聊天）
.human note <内容>      记一条长期笔记
.human notes [关键词]   列出/检索笔记
.human skills [关键词]  列出/检索技能
.human skill <名称>     查看技能全文
.human memory <关键词>  检索长期记忆
.human remind ...       once / interval / daily 三种触发器
.human triggers         列出定时任务
.human forget <id>      删除定时任务
.human approvals        查看待审批命令
.human approve|deny <id> [--remember]
.human yolo on|off      切换本会话自动放行
```

配置：

```yaml
plugin_configs:
  human:
    enabled: true
    instance_dir: human       # agent 实例目录（config/ data/ logs/）
    resource_dir: ""          # prompts/locales（默认进程工作目录已含）
    disable_webui: false      # agent WebUI 默认 :8010
    ignore_self: true
    fetch_images: true
    max_image_bytes: 8388608
    operators: ["onebotv11:123456789"]
    nicknames: ["小助手"]           # 触发词
    blacklist_groups: []            # 黑名单群（优先）
    whitelist_groups: []            # 白名单群（非空时生效）
    max_triggers_per_window: 5      # 每用户限流
    trigger_window_seconds: 60
    dedup_window_seconds: 30        # 同句不重回
    group_cooldown_seconds: 1       # 群回复最小间隔
    dynamic_delay_enabled: true     # 群越热闹开口越慢
    poke_cooldown_seconds: 600      # 戳一戳冷却
```

首次启动会在 `instance_dir` 下生成 `config/bot_config.toml` 与
`config/model_config.toml`，需要在后者填入模型 API Key 后聊天才会真正工作。

wzai 的 `owners` 自动映射为 agent 操作员；stdin 适配器把控制台用户
（`self_id`）登记为 wzai 管理员，本地调试即拥有全部命令。

### 多 Agent 同时在线

控制面支持同一进程内多个 Agent 同时在线（每个 bot 通过 `agent_bots` 绑定到自己的 Agent）：

- 路由按 `agent_bots(adapter/platform, bot_id)` 解析；未知 bot 回退 `default`/唯一 Agent，歧义或无效绑定 fail closed。
- 会话按 `AgentID` 命名空间隔离（`session_id` 带 `agent:<id>` scope），聊天历史/记忆/笔记/触发器/群级覆盖与模型互不串；canonical 私聊在同一 Agent 内跨平台共享、跨 Agent 隔离；无 `AgentID` 的旧单 Agent 数据保持兼容。
- 操作员权限按 Agent 隔离：A Agent 管理员不会在 B Agent 上获得操作员权限；`wzai.yaml` owners 与 `human.operators` 仍为显式全局操作员。
- SSH 沙盒目标按 Agent 维护多套目标表与默认目标，选择顺序：工具显式 `sandbox_target/target` > 群级 `sandbox_target` > 当前 Agent 默认目标 > 该 Agent 唯一启用目标 > 本地；未知/跨 Agent 目标 fail closed。
- Agent config 可设置默认 `personality`/`reply_style` 与 `model`（可含 `provider`/`base_url`/`api_key`），群级覆盖优先；`GET /api/agents` 等管理接口会显示 Agent/bot 在线与路由状态。
- 边界：底层 Human Agent 内核资源（技能库、全局审批待处理列表、部分全局后台任务）仍为进程级共享；群级模型覆盖未接入外接 ACP Planner 与 MCP sampling。详见 `docs/guide/configuration.md`。

## 测试

```bash
go test ./...
```

覆盖命令匹配/权限/优先级、访问控制、跨适配器去重、等待回复、路由层级、
中间件短路、OneBot 事件解析（数组 + CQ 字符串）、插件热重载与帮助目录。

## 设计说明（与参考框架的对应关系）

| wzai | mioku | koishi | karin |
|---|---|---|---|
| `ctx.Command` + `permission` | `ctx.command` | 命令树 | `command()` |
| `core.Role` 阶梯 | `runtime/permissions.ts` | `authority` | `hasPermission` |
| `access-control.json` | 同名 | `$filter` / permissions | 群配置黑白名单 |
| `ctx.Handle` + 路由层级 | `ctx.handle` | `ctx.on` | `accept/command` |
| `EventBus.Use` 中间件 | `bus.setFilter` | middleware `next()` | hooks + `next()` |
| `ctx.WaitFor/Prompt` | （无） | `session.prompt` | `ctx()` |
| `core.Correlator` | `event-correlator.ts` | — | — |
| `RegisterGateway/Resource` | `adapter-context.ts` | — | adapter base |
| `dedup: true` | `dedup.cross_adapter` | — | — |

刻意**未**照搬的部分：koishi 的 `isolate`/schema 表达式、mioku 的 jiti 热重载
（Go 用 `plugins_ext` 原生库替代）、karin 的 puppeteer 远程渲染协议
（wzai 用 chromedp 本地截图）。

## 已知问题

- `pluginhost` 在 Windows 上加载 `.dll` 使用 `syscall`，`go vet` 会报告
  `possible misuse of unsafe.Pointer`（这是 ABI 取函数指针的必要写法）。
- Go `c-shared` 插件在 Windows 上二次调用会崩溃，请优先使用 C 插件。

