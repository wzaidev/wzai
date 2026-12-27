// Package pluginauth registers bot commands for dashboard authentication:
//
//	.auth login         issue a 5-minute dashboard token to the bound account
//	.auth register      issue a one-shot registration code for /auth/register
//	.auth logout        revoke all of the caller's active webui sessions
//	.auth bind <user>   (owner) bind the caller's social identity to an account
//	.auth unbind        clear the caller's own social binding
//	.auth status        show the caller's current webui account (if bound)
package pluginauth

import (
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
	auth := webSvc.AuthBots()
	if auth == nil {
		_, _ = e.Reply("认证服务未启用。", false)
		return
	}

	cmd := strings.ToLower(c.Arg(0))
	arg := c.Arg(1)
	nickname := e.Sender.Nickname
	if nickname == "" {
		nickname = e.UserID
	}

	switch cmd {
	case "login", "登录", "":
		handleLogin(ctx, e, auth)
	case "register", "注册":
		handleRegister(ctx, e, auth, nickname)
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

func handleLogin(ctx *wzai.Context, e *core.Event, auth *servicewebui.AuthBots) {
	if !requirePrivateChat(ctx, e) {
		return
	}
	grant := auth.IssueLogin(e.Adapter, e.UserID)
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

func handleRegister(ctx *wzai.Context, e *core.Event, auth *servicewebui.AuthBots, nickname string) {
	if !requirePrivateChat(ctx, e) {
		return
	}
	code := auth.IssueRegister(e.Adapter, e.UserID, nickname)
	replyAuthoritative(e, fmt.Sprintf(
		"📨 注册码已生成\n"+
			"注册码: %s\n"+
			"有效期: 5 分钟\n"+
			"前往 web 注册页粘贴此代码，即可完成账号创建并自动绑定当前身份。",
		code.Code,
	))
}

func handleLogout(e *core.Event, auth *servicewebui.AuthBots) {
	u, ok := auth.LookupByBinding(e.Adapter, e.UserID)
	if !ok {
		replyAuthoritative(e, "当前账号未绑定任何后台用户。")
		return
	}
	// the user-facing end of logout is userRevokeUserSessions: revoke everything
	// bound to that username.
	revoked := auth.RevokeAllSessions(u.Name)
	replyAuthoritative(e, fmt.Sprintf("已注销，共清理 %d 个活动会话。", revoked))
}

func handleBind(ctx *wzai.Context, e *core.Event, auth *servicewebui.AuthBots, target, nickname string) {
	// Only owners can force-bind, and it's the only path when a user cannot
	// reach the web register page.
	if !ctx.IsOwner(e.UserID) {
		replyAuthoritative(e, "仅 bot 主人可以使用 .auth bind <用户名>")
		return
	}
	if target == "" {
		replyAuthoritative(e, "用法: .auth bind <用户名>")
		return
	}
	if err := auth.AdminBindSocial(target, e.Adapter, e.UserID, nickname); err != nil {
		replyAuthoritative(e, "绑定失败: "+err.Error())
		return
	}
	replyAuthoritative(e, fmt.Sprintf("已绑定当前身份（%s:%s）到用户 %s。", e.Adapter, e.UserID, target))
}

func handleUnbind(e *core.Event, auth *servicewebui.AuthBots) {
	if err := auth.UnbindBySocial(e.Adapter, e.UserID); err != nil {
		replyAuthoritative(e, "解绑失败: "+err.Error())
		return
	}
	replyAuthoritative(e, "已解除与后台账号的绑定。")
}

func handleStatus(e *core.Event, auth *servicewebui.AuthBots) {
	u, ok := auth.LookupByBinding(e.Adapter, e.UserID)
	if !ok {
		replyAuthoritative(e, "当前身份未绑定任何后台用户。\n使用 `.auth register` 或 owner `.auth bind <用户名>` 完成绑定。")
		return
	}
	has := "否"
	if u.PasswordHash != "" {
		has = "是"
	}
	replyAuthoritative(e, fmt.Sprintf(
		"绑定的后台账号: %s\n用户组: %s\n已设密码: %s",
		u.Name, u.Group, has,
	))
}

func replyAuthHelp(e *core.Event, prefix string) {
	replyAuthoritative(e, fmt.Sprintf(
		"认证命令\n"+
			"%sauth login    — 生成 5 分钟 web 令牌（已绑定用户）\n"+
			"%sauth register — 申请一次性注册码\n"+
			"%sauth logout   — 注销当前绑定的账号\n"+
			"%sauth status   — 查询绑定状态\n"+
			"%sauth bind <用户名> — owner 强制绑定\n"+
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
