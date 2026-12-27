// Package pluginauth registers bot commands for dashboard authentication:
//
//	.auth login         issue a login link / one-time token to the bound account
//	.auth register      register or apply for an account per registration policy
//	.auth logout        revoke all of the caller's active webui sessions
//	.auth bind <user>   (owner) bind the caller's social identity to an account
//	.auth unbind        clear the caller's own social binding
//	.auth status        show the caller's current webui account (if bound)
package pluginauth

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	servicewebui "github.com/wzai/wzai/service/webui"
)

// Plugin is the wzai plugin entry.
var Plugin = wzai.DefinePlugin(wzai.Plugin{
	Name:        "auth",
	Version:     "1.0.0",
	Description: "Auth commands for the webui dashboard (login/register/bind/logout).",
	Setup: func(ctx *wzai.Context) (func(), error) {
		log := ctx.Logger()

		ctx.Command(&core.Command{
			Name:        "auth",
			Aliases:     []string{"认证"},
			Description: "后台账号认证（登录/注册/绑定）",
			Usage:       "auth <login|register|logout|bind|status|unbind>",
			Handler: func(c *core.CommandContext) {
				handleAuthCommand(ctx, c)
			},
		})

		log.Info("auth plugin ready", "prefix", ctx.Config().Prefix+"auth")
		return func() {}, nil
	},
})

// eventUserID resolves the sender id robustly (some adapters only fill Sender).
func eventUserID(e *core.Event) string {
	if e == nil {
		return ""
	}
	if id := strings.TrimSpace(e.UserID); id != "" {
		return id
	}
	return strings.TrimSpace(e.Sender.UserID)
}

// handleAuthCommand is the single entry point for .auth <sub>.
func handleAuthCommand(ctx *wzai.Context, c *core.CommandContext) {
	e := c.Event
	svc, ok := ctx.GetService("webui")
	if !ok {
		return // webui disabled
	}
	webSvc, ok := svc.(*servicewebui.Service)
	if !ok {
		return
	}
	// Keep one-time links aligned with plugin_configs.webui.addr.
	webSvc.SetWebBaseURL(servicewebui.WebUIBaseURLFromConfig(ctx.Config().PluginConfigs))
	auth := webSvc.AuthBots()
	if auth == nil {
		_, _ = e.Reply("认证服务未启用。", false)
		return
	}

	cmd := strings.ToLower(c.Arg(0))
	arg := c.Arg(1)
	nickname := e.Sender.Nickname
	if nickname == "" {
		nickname = eventUserID(e)
	}

	switch cmd {
	case "login", "登录", "":
		handleLogin(ctx, e, auth, nickname)
	case "register", "注册":
		handleRegister(ctx, e, auth, nickname, arg, c.Arg(2))
	case "logout", "登出", "signout":
		handleLogout(e, auth)
	case "bind", "绑定":
		handleBind(ctx, e, auth, arg, nickname)
	case "unbind", "解绑":
		handleUnbind(e, auth)
	case "status", "状态":
		handleStatus(e, auth)
	default:
		replyAuthHelp(e, ctx.Config().Prefix)
	}
}

// requirePrivateChat 拒绝在群聊里执行会吐出会话凭证的操作。
//
// 登录令牌与注册码等同于后台账号的钥匙：webui 侧的注册码接口明确要求
// “由调用方私下送达用户”，插件若在群里回显，群成员就等于拿到了账号。
func requirePrivateChat(ctx *wzai.Context, e *core.Event) bool {
	if ctx.IsPrivateMsg(e) {
		return true
	}
	replyAuthoritative(e, "该操作会返回账号凭证，请在私聊中使用。")
	return false
}

func handleLogin(ctx *wzai.Context, e *core.Event, auth *servicewebui.AuthBots, nickname string) {
	if !requirePrivateChat(ctx, e) {
		return
	}
	if auth.IsDB() {
		handleDBLogin(e, auth, nickname)
		return
	}
	grant := auth.IssueLogin(e.Adapter, eventUserID(e))
	if grant == nil {
		replyAuthoritative(e,
			"当前账号未绑定后台用户。\n"+
				"使用 `.auth register` 生成注册码，去 web 注册页完成账号创建后即可登录。")
		return
	}
	text, ok := loginGrantText(grant)
	if !ok {
		// 过期或异常的授权一律不回显令牌，避免把废凭证当成可用凭证发出去。
		replyAuthoritative(e, "登录令牌已过期或无效，请稍后重试。")
		return
	}
	replyAuthoritative(e, text)
}

// handleDBLogin implements .auth login against the database account control
// plane: bound accounts get a single-use im_login link; unbound senders get
// guidance (or automatic registration in im_auto mode) per registration policy.
func handleDBLogin(e *core.Event, auth *servicewebui.AuthBots, nickname string) {
	platform := e.Adapter
	userID := eventUserID(e)
	if info, ok := auth.LookupAccount(platform, userID); ok {
		if info.Disabled {
			replyAuthoritative(e, "绑定的 wzai 账号已被停用，请联系管理员。")
			return
		}
		switch strings.ToLower(info.Status) {
		case "pending":
			replyAuthoritative(e, fmt.Sprintf("账号 %s 正在等待管理员审批，审批通过后请重新发送 `.auth login`。", info.Username))
			return
		case "rejected":
			replyAuthoritative(e, fmt.Sprintf("账号 %s 的注册申请未通过审批，请联系管理员。", info.Username))
			return
		}
		grant := auth.IssueLogin(platform, userID)
		if grant == nil {
			replyAuthoritative(e, "无法签发登录链接，请稍后重试或联系管理员。")
			return
		}
		text, valid := loginGrantText(grant)
		if !valid {
			replyAuthoritative(e, "登录令牌已过期或无效，请稍后重试。")
			return
		}
		replyAuthoritative(e, text)
		return
	}

	policy := auth.RegistrationPolicy()
	mode := ""
	if policy != nil {
		mode = policy.Mode
	}
	switch mode {
	case "invite":
		replyAuthoritative(e,
			"当前 IM 身份尚未绑定 wzai 账号。\n"+
				"当前注册需要邀请码：请在私聊发送 `.auth register <邀请码>` 完成注册并绑定身份。")
	case "open":
		replyAuthoritative(e, fmt.Sprintf(
			"当前 IM 身份尚未绑定 wzai 账号。\n"+
				"当前开放注册：请在私聊发送 `.auth register` 创建并绑定账号，或访问 %s/auth/register 注册后绑定当前 IM 身份。",
			auth.BaseURL()))
	case "im_auto":
		res, err := auth.RegisterByIM(platform, userID, nickname, "", "")
		if err != nil {
			replyRegisterError(e, err)
			return
		}
		replyRegisterResult(e, res)
	default:
		replyAuthoritative(e,
			"当前 IM 身份未绑定 wzai 账号，且注册已关闭（closed）。\n"+
				"请联系管理员在私聊中使用 `.auth bind <用户名>` 将你的身份绑定到已有账号。")
	}
}

// loginGrantText 渲染登录授权文本。
//
// ok=false 表示授权不可用（令牌为空或已过期），调用方必须拒绝回显令牌。
func loginGrantText(grant *servicewebui.AuthGrant) (text string, ok bool) {
	if grant == nil || grant.Token == "" {
		return "", false
	}
	if !grant.ExpiresAt.After(time.Now()) {
		return "", false
	}
	secs := int(time.Until(grant.ExpiresAt).Seconds())
	if secs < 0 {
		secs = 0
	}
	if grant.OneTime || grant.Purpose == "im_login" {
		mins := (secs + 59) / 60
		if mins < 1 {
			mins = 1
		}
		link := grant.LoginURL
		if link == "" {
			link = servicewebui.BuildIMAuthURL(servicewebui.DefaultWebBaseURL, grant.Token)
		}
		return fmt.Sprintf(
			"🔑 后台登录成功\n"+
				"账号: %s\n"+
				"登录链接: %s\n"+
				"令牌: %s\n"+
				"有效期: 约 %d 分钟（一次性使用，过期或使用后失效）\n"+
				"⚠️ 请勿转发此链接或令牌；如非本人操作请忽略。\n"+
				"访问: 打开登录链接会自动完成登录；也可在 Web 后台登录页粘贴令牌手动登录。",
			grant.DisplayName, link, grant.Token, mins,
		), true
	}
	mode := "固定 7 天"
	if grant.Rotating {
		mode = fmt.Sprintf("5 分钟（每次请求自动续期，停止活动 %d 秒后过期）", secs)
	}
	return fmt.Sprintf(
		"🔑 后台登录成功\n"+
			"账号: %s\n"+
			"令牌: %s\n"+
			"有效期: %s\n"+
			"访问: Web 后台登录页选择「令牌登录」粘贴此令牌即可。",
		grant.DisplayName, grant.Token, mode,
	), true
}

func handleRegister(ctx *wzai.Context, e *core.Event, auth *servicewebui.AuthBots, nickname, inviteArg, usernameArg string) {
	if !requirePrivateChat(ctx, e) {
		return
	}
	if !auth.IsDB() {
		code := auth.IssueRegister(e.Adapter, eventUserID(e), nickname)
		replyAuthoritative(e, fmt.Sprintf(
			"📨 注册码已生成\n"+
				"注册码: %s\n"+
				"有效期: 5 分钟\n"+
				"前往 web 注册页粘贴此代码，即可完成账号创建并自动绑定当前身份。",
			code.Code,
		))
		return
	}
	policy := auth.RegistrationPolicy()
	mode := ""
	if policy != nil {
		mode = policy.Mode
	}
	invite := ""
	username := ""
	switch mode {
	case "closed":
		replyRegisterError(e, servicewebui.ErrRegistrationClosed)
		return
	case "invite":
		invite = strings.TrimSpace(inviteArg)
		username = strings.TrimSpace(usernameArg)
		if invite == "" {
			replyRegisterError(e, servicewebui.ErrInviteCodeRequired)
			return
		}
	case "open", "im_auto":
		username = strings.TrimSpace(inviteArg)
		if username == "" {
			username = strings.TrimSpace(usernameArg)
		}
	default:
		replyRegisterError(e, servicewebui.ErrRegistrationClosed)
		return
	}
	res, err := auth.RegisterByIM(e.Adapter, eventUserID(e), nickname, invite, username)
	if err != nil {
		replyRegisterError(e, err)
		return
	}
	replyRegisterResult(e, res)
}

func replyRegisterError(e *core.Event, err error) {
	switch {
	case errors.Is(err, servicewebui.ErrRegistrationClosed):
		replyAuthoritative(e,
			"当前注册已关闭（closed）。\n"+
				"请联系管理员在私聊中使用 `.auth bind <用户名>` 将你的 IM 身份绑定到已有账号。")
	case errors.Is(err, servicewebui.ErrInviteCodeRequired):
		replyAuthoritative(e, "当前注册需要邀请码：请发送 `.auth register <邀请码>`（可追加用户名）。")
	case errors.Is(err, servicewebui.ErrInviteCodeInvalid):
		replyAuthoritative(e, "邀请码无效、已过期或已用完，请向管理员获取新的邀请码后重试 `.auth register <邀请码>`。")
	case errors.Is(err, servicewebui.ErrUserExists):
		replyAuthoritative(e,
			"同名账号已存在，无法自动创建。\n"+
				"如这是你的账号，请通过 Web 登录后绑定当前 IM 身份，或联系管理员 `.auth bind <用户名>`。")
	case errors.Is(err, servicewebui.ErrAlreadyBound):
		replyAuthoritative(e, "当前 IM 身份已绑定到其他 wzai 账号，请先解绑或联系管理员处理。")
	case errors.Is(err, servicewebui.ErrRegistrationRequiresDB):
		replyAuthoritative(e, "当前认证服务未启用数据库账号模式，无法按注册策略处理。")
	default:
		replyAuthoritative(e, "注册失败: "+err.Error())
	}
}

func replyRegisterResult(e *core.Event, res *servicewebui.IMRegisterResult) {
	if res == nil {
		replyAuthoritative(e, "注册失败，请稍后重试。")
		return
	}
	if res.Pending {
		replyAuthoritative(e, fmt.Sprintf(
			"📨 注册申请已提交\n"+
				"账号: %s\n"+
				"状态: 待管理员审批\n"+
				"审批通过后请在私聊发送 `.auth login` 获取登录链接。",
			res.Username,
		))
		return
	}
	if res.Grant != nil {
		text, ok := loginGrantText(res.Grant)
		if ok {
			replyAuthoritative(e, text)
			return
		}
	}
	replyAuthoritative(e, fmt.Sprintf("账号 %s 已创建，请发送 `.auth login` 获取登录链接。", res.Username))
}

func handleLogout(e *core.Event, auth *servicewebui.AuthBots) {
	u, ok := auth.LookupByBinding(e.Adapter, eventUserID(e))
	if !ok {
		replyAuthoritative(e, "当前账号未绑定任何后台用户。")
		return
	}
	// the user-facing end of logout is userRevokeUserSessions: revoke everything
	// bound to that username.
	revoked := auth.RevokeAllSessions(u.Name)
	replyAuthoritative(e, fmt.Sprintf("已注销，共清理 %d 个活动会话。", revoked))
}

// canForceBind enforces the owner-only force-bind semantics: configured bot
// owners (legacy wzai.yaml owners) always pass; in DB mode an IM identity
// already bound to the global root account also passes. Agent owners/admins
// do not get global force-bind authority (that would allow privilege escalation).
func canForceBind(ctx *wzai.Context, auth *servicewebui.AuthBots, e *core.Event) bool {
	id := eventUserID(e)
	if ctx.IsOwner(id) {
		return true
	}
	if auth != nil && auth.IsDB() {
		if info, ok := auth.LookupAccount(e.Adapter, id); ok {
			status := strings.ToLower(strings.TrimSpace(info.Status))
			if info.IsRoot && !info.Disabled && (status == "" || status == "active") {
				return true
			}
		}
	}
	return false
}

func handleBind(ctx *wzai.Context, e *core.Event, auth *servicewebui.AuthBots, target, nickname string) {
	// Only owners can force-bind, and it's the only path when a user cannot
	// reach the web register page.
	if !canForceBind(ctx, auth, e) {
		replyAuthoritative(e, "仅 bot 主人可以使用 .auth bind <用户名>")
		return
	}
	target = strings.TrimSpace(target)
	if target == "" {
		replyAuthoritative(e, "用法: .auth bind <用户名>")
		return
	}
	if err := auth.AdminBindSocial(target, e.Adapter, eventUserID(e), nickname); err != nil {
		replyAuthoritative(e, "绑定失败: "+err.Error())
		return
	}
	replyAuthoritative(e, fmt.Sprintf("已绑定当前身份（%s:%s）到用户 %s。", e.Adapter, eventUserID(e), target))
}

func handleUnbind(e *core.Event, auth *servicewebui.AuthBots) {
	if err := auth.UnbindBySocial(e.Adapter, eventUserID(e)); err != nil {
		replyAuthoritative(e, "解绑失败: "+err.Error())
		return
	}
	replyAuthoritative(e, "已解除与后台账号的绑定。")
}

func handleStatus(e *core.Event, auth *servicewebui.AuthBots) {
	info, ok := auth.LookupAccount(e.Adapter, eventUserID(e))
	if !ok {
		replyAuthoritative(e, "当前身份未绑定任何后台用户。\n使用 `.auth register` 或 owner `.auth bind <用户名>` 完成绑定。")
		return
	}
	has := "否"
	if info.HasPassword {
		has = "是"
	}
	if !info.DB {
		replyAuthoritative(e, fmt.Sprintf(
			"绑定的后台账号: %s\n用户组: %s\n已设密码: %s",
			info.Username, info.Group, has,
		))
		return
	}
	lines := []string{
		fmt.Sprintf("绑定的后台账号: %s", info.Username),
		fmt.Sprintf("用户组: %s", info.Group),
		fmt.Sprintf("已设密码: %s", has),
	}
	if info.IsRoot {
		lines = append(lines, "账号类型: 全局管理员 (root)")
	}
	if info.Status != "" {
		lines = append(lines, "账号状态: "+info.Status)
	}
	if info.Disabled {
		lines = append(lines, "已停用: 是")
	}
	if len(info.Permissions) > 0 {
		lines = append(lines, "后台权限: "+strings.Join(info.Permissions, ", "))
	}
	if len(info.Agents) == 0 {
		lines = append(lines, "Agent 成员身份: 无")
	} else {
		lines = append(lines, "Agent 成员身份:")
		for _, a := range info.Agents {
			lines = append(lines, fmt.Sprintf("  #%d %s — %s", a.ID, a.Name, a.Role))
		}
	}
	replyAuthoritative(e, strings.Join(lines, "\n"))
}

func replyAuthHelp(e *core.Event, prefix string) {
	replyAuthoritative(e, fmt.Sprintf(
		"认证命令\n"+
			"%sauth login    — 已绑定账号签发一次性登录链接（未绑定按注册策略引导）\n"+
			"%sauth register [邀请码] — 按注册策略注册/申请账号\n"+
			"%sauth logout   — 注销当前绑定的账号\n"+
			"%sauth status   — 查询绑定状态/权限/Agent 成员身份\n"+
			"%sauth bind <用户名> — bot 主人强制绑定\n"+
			"%sauth unbind   — 解绑当前身份",
		prefix, prefix, prefix, prefix, prefix, prefix,
	))
}

// replyAuthoritative simply wraps e.Reply but stays skimmable.
func replyAuthoritative(e *core.Event, text string) {
	if _, err := e.Reply(text, false); err != nil {
		// logging is a plugin concern; swallow the error here
		_ = err
	}
}
