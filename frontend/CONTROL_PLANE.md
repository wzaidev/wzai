# WebUI 控制面前端说明（本地账号 + 多 Agent）

本文档说明 `frontend/apps/web-antd` 中新增的控制面页面、路由与构建同步方式。

## 页面 / 路由清单

核心（公开，`/auth/*`）：

| 路由 | 文件 | 说明 |
| --- | --- | --- |
| `/auth/login` | `src/views/_core/authentication/login.vue` | 账号密码登录 + 首次 `setup-root` 初始化 root；兼容机器人令牌登录 |
| `/auth/register` | `src/views/_core/authentication/register.vue` | 账号注册（邀请码 / 开放注册）、IM 自动注册、Bot 注册码；`?invite=` 自动带入邀请码；待审批时显示 pending 提示 |
| `/auth/im?token=...`（或 `/#/auth/im?token=...`） | `src/views/_core/authentication/im-landing.vue` | IM 一次性令牌落地页：`im_login` 自动登录跳转；`link_identity` / `agent_invite` 需登录后兑换；`group_admin` 提示并跳转 Agent 群配置；`reveal_secret` 提示并跳转 Agent 页面 |

控制面菜单（前端通过 `src/router/control-menu.ts` 合并进 `/api/menu/all`，按 `/api/auth/me` 的 `is_root`、`agents[].role`、`perms` 控制显隐）：

| 路由 | 文件 | 可见性 |
| --- | --- | --- |
| `/control/agents` | `src/views/control/agents/index.vue` | 所有登录用户（root 可切换查看全部 `?all=1`） |
| `/control/agents/:id` | `src/views/control/agents/detail.vue` | Agent 成员（Viewer 只读；Admin 可管理；Owner 可转移/删除） |
| `/control/audit` | `src/views/control/audit/index.vue` | root 或拥有 Owner/Admin Agent 的用户（后端按权限过滤数据） |
| `/control/users` | `src/views/control/users/index.vue` | root 或具备 `admin` 权限码的用户 |
| `/control/market` | `src/views/control/market/index.vue` | root 或具备 `plugins`/`admin` 权限码的用户（索引源、目录、安装/更新/卸载；写操作需 root/admin） |
| `/control/registration` | `src/views/control/registration/index.vue` | 仅 root（注册策略 + 邀请码管理） |
| `/control/policies` | `src/views/control/policies/index.vue` | 仅 root（`quotas` / `sandbox_policy`） |

个人中心（`/profile`）新增「IM 身份」Tab：`src/views/_core/profile/im-identity.vue`，支持 `GET/POST /api/me/im-identities`、解绑、`POST /api/me/im-identities/merge`（可直接绑定或使用绑定令牌）。

Agent 详情页 Tabs 对应组件（`src/views/control/agents/components/`）：

- `members-tab.vue`：成员列表/增删改角色、转移 Owner、创建邀请（一次性 token + 落地链接）
- `bots-tab.vue`：机器人绑定（adapter/platform/bot_id/config/enabled）
- `groups-tab.vue`：群级配置（白名单 settings JSON、群级模型 provider/base_url/model/api_key 掩码、群管理员证明 `platform_role`/`im_user_id`/`token`、verify-admin、保存后提示版本、揭示 API Key）
- `sandboxes-tab.vue`：SSH 沙盒目标（凭据掩码，编辑留空不覆盖；揭示凭据）

敏感揭示统一由 `src/components/SensitiveRevealButton.vue` 完成：输入当前账号密码 → 调用对应 `POST .../reveal` → 临时展示 JSON 并提示已审计，关闭即清除明文，不落本地存储。

## API 封装

- `src/api/core/auth.ts`：登录 / 注册 / IM 令牌兑换 / me / refresh / logout
- `src/api/control.ts`：注册策略、邀请码、用户管理、IM 身份、审计日志、策略配额、Agent / 成员 / 机器人 / 群配置 / SSH 沙盒
- `src/api/request.ts`：`requestClient`（携带 Bearer + CSRF）与 `guestRequestClient`（IM 令牌兑换等公共接口，附带 Bearer 但不触发全局 401 跳转）
- `src/store/auth.ts`：保存 `/api/auth/me`（`me`、`isRoot`、`agentRole`、`hasPerm`）驱动菜单与按钮权限

## 构建与同步

```powershell
cd frontend
corepack enable                 # 首次需要，让脚本内的 pnpm 子命令可用
corepack pnpm install
pnpm -r run --if-present stub   # 若 postinstall 因 pnpm 不在 PATH 失败，可手动执行
pnpm build:antd                 # 产物在 frontend/apps/web-antd/dist

# 同步到 Go 服务内嵌静态资源目录（清理旧 hash 资源后覆盖）
$src = Resolve-Path 'apps/web-antd/dist'
$dst = Resolve-Path '../wzai/webui_dist'
Get-ChildItem -Force $dst | Remove-Item -Recurse -Force
Copy-Item -Path (Join-Path $src '*') -Destination $dst -Recurse -Force
```

类型检查：`pnpm -F @vben/web-antd typecheck`（仓库原有若干历史 TS 报错，新增控制面文件已无报错）。