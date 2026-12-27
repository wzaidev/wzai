package human

// 群主/管理员群配置入口（IM 命令 + 登录 wzai 账号）。
//
//	.group manage / .group config   仅群聊、仅该群 owner/admin 可用
//
// 流程：验证平台群角色 → 验证 IM 身份已绑定 wzai 账号（未绑定按注册策略引导）
// → 定位该群机器人对应的 Agent → 签发短时效一次性 group_admin 令牌并回复
// 群管理链接。普通成员/无角色信息一律拒绝，且不回显任何群配置或 Agent 信息。

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wzai/wzai/core"
	servicewebui "github.com/wzai/wzai/service/webui"
)

func (p *plugin) handleGroup(c *core.CommandContext) {
	sub := strings.ToLower(strings.TrimSpace(c.Arg(0)))
	switch sub {
	case "manage", "config", "管理", "配置":
		p.cmdGroupManage(c)
	case "", "help", "帮助":
		replyGroupHelp(c)
	default:
		replyGroupHelp(c)
	}
}

func replyGroupHelp(c *core.CommandContext) {
	_, _ = c.Reply("群配置命令：\n· .group manage（别名 .group config）— 群主/管理员申请群配置管理链接（仅群聊；需先绑定 wzai 账号）", false)
}

func groupEventUserID(e *core.Event) string {
	if e == nil {
		return ""
	}
	if id := strings.TrimSpace(e.UserID); id != "" {
		return id
	}
	return strings.TrimSpace(e.Sender.UserID)
}

// groupPlatformRole extracts the sender's group role reported by the platform
// event. It never guesses/infers from bot owner config: absence of role info
// returns "" and the caller rejects with an explicit adapter notice.
func groupPlatformRole(e *core.Event) string {
	if e == nil {
		return ""
	}
	role := strings.ToLower(strings.TrimSpace(e.Sender.Role))
	if role == "" {
		role = rawEventRole(e)
	}
	switch role {
	case "owner", "group_owner", "群主":
		return "owner"
	case "admin", "administrator", "group_admin", "管理员", "群管理员":
		return "admin"
	case "member", "普通成员":
		return "member"
	default:
		return role
	}
}

func rawEventRole(e *core.Event) string {
	if e == nil || e.Raw == nil {
		return ""
	}
	m, ok := e.Raw.(map[string]any)
	if !ok {
		return ""
	}
	for _, k := range []string{"role", "member_role", "group_role"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.ToLower(strings.TrimSpace(s))
		}
	}
	if sender, ok := m["sender"].(map[string]any); ok {
		if s, ok := sender["role"].(string); ok {
			return strings.ToLower(strings.TrimSpace(s))
		}
	}
	return ""
}

func (p *plugin) cmdGroupManage(c *core.CommandContext) {
	e := c.Event
	if e == nil || e.MessageType != "group" || strings.TrimSpace(e.GroupID) == "" {
		_, _ = c.Reply("群配置入口仅能在群聊中使用。", false)
		return
	}
	role := groupPlatformRole(e)
	if role == "" {
		_, _ = c.Reply("当前平台事件没有上报群角色信息，无法确认你的群主/管理员身份。\n请使用支持群角色上报的适配器，或在网页端由 Agent 管理员配置该群。", false)
		return
	}
	if role != "owner" && role != "admin" {
		// Do not leak agent/group details or configuration to ordinary members.
		_, _ = c.Reply("仅群主或管理员可以使用群配置入口。", false)
		return
	}

	svc, ok := p.ctx.GetService("webui")
	if !ok {
		_, _ = c.Reply("账号/WebUI 服务未启用，暂时无法生成群管理链接。", false)
		return
	}
	webSvc, ok := svc.(*servicewebui.Service)
	if !ok || webSvc == nil {
		_, _ = c.Reply("账号/WebUI 服务未启用，暂时无法生成群管理链接。", false)
		return
	}
	webSvc.SetWebBaseURL(servicewebui.WebUIBaseURLFromConfig(p.ctx.Config().PluginConfigs))
	auth := webSvc.AuthBots()
	if auth == nil {
		_, _ = c.Reply("账号服务未启用，暂时无法生成群管理链接。", false)
		return
	}
	if !auth.IsDB() {
		_, _ = c.Reply("群配置入口需要数据库账号模式（当前 WebUI 未启用数据库账号控制面）。", false)
		return
	}

	platform := strings.ToLower(strings.TrimSpace(e.Adapter))
	userID := groupEventUserID(e)
	if platform == "" || userID == "" {
		_, _ = c.Reply("无法识别当前平台或发送者身份，群配置入口不可用。", false)
		return
	}

	info, bound := auth.LookupAccount(e.Adapter, userID)
	if !bound {
		_, _ = c.Reply(groupUnboundGuide(auth.RegistrationPolicy(), auth.BaseURL()), false)
		return
	}
	status := strings.ToLower(strings.TrimSpace(info.Status))
	if info.Disabled {
		_, _ = c.Reply("你绑定的 wzai 账号已被停用，暂时无法申请群管理链接。", false)
		return
	}
	if status == "pending" {
		_, _ = c.Reply("你绑定的 wzai 账号仍在等待管理员审批，审批通过后请重新发送 .group manage。", false)
		return
	}
	if status == "rejected" {
		_, _ = c.Reply("你绑定的 wzai 账号注册申请未通过审批，无法申请群管理链接。", false)
		return
	}

	botID := strings.TrimSpace(e.BotID)
	if botID == "" && e.Bot != nil {
		botID = strings.TrimSpace(e.Bot.ID)
	}
	agent, err := auth.ResolveGroupAgent(e.Adapter, botID)
	if err != nil {
		switch {
		case errors.Is(err, servicewebui.ErrGroupAgentNotFound):
			_, _ = c.Reply("未找到该群对应的 Agent：请先将当前机器人绑定到 Agent（agent_bots），或联系管理员确认配置。", false)
		case errors.Is(err, servicewebui.ErrGroupAgentAmbiguous):
			_, _ = c.Reply("存在多个 Agent 且当前机器人未绑定到具体 Agent，无法确定该群对应的 Agent；请联系管理员在网页中把机器人绑定到 Agent。", false)
		default:
			_, _ = c.Reply("查找群对应 Agent 失败，请稍后重试或联系管理员。", false)
		}
		return
	}

	grant, err := auth.IssueGroupAdminGrant(agent.ID, e.Adapter, userID, role, e.GroupID)
	if err != nil {
		switch {
		case errors.Is(err, servicewebui.ErrIdentityNotBound):
			_, _ = c.Reply(groupUnboundGuide(auth.RegistrationPolicy(), auth.BaseURL()), false)
		default:
			_, _ = c.Reply("生成群管理链接失败，请稍后重试或联系管理员。", false)
		}
		return
	}
	_, _ = c.Reply(formatGroupGrantText(grant), false)
}

func groupUnboundGuide(policy *servicewebui.RegistrationPolicy, base string) string {
	mode := ""
	if policy != nil {
		mode = policy.Mode
	}
	switch mode {
	case "invite":
		return "你的 IM 身份尚未绑定 wzai 账号。\n当前注册需要邀请码：请私聊机器人发送 `.auth register <邀请码>` 完成注册并绑定，然后回到群里重新发送 `.group manage`。"
	case "open":
		return fmt.Sprintf("你的 IM 身份尚未绑定 wzai 账号。\n请私聊机器人发送 `.auth register` 注册并绑定账号（或访问 %s/auth/register），然后回到群里重新发送 `.group manage`。", base)
	case "im_auto":
		return "你的 IM 身份尚未绑定 wzai 账号。\n请私聊机器人发送 `.auth login`（或 `.auth register`）自动创建/绑定账号；如需审批请等待管理员通过后，再回到群里重新发送 `.group manage`。"
	default:
		return "你的 IM 身份尚未绑定 wzai 账号，且当前注册已关闭（closed）。\n请联系 bot 管理员在私聊中使用 `.auth bind <用户名>` 将你的 IM 身份绑定到已有账号，然后回到群里重新发送 `.group manage`。"
	}
}

func formatGroupGrantText(grant *servicewebui.GroupAdminGrant) string {
	if grant == nil {
		return "生成群管理链接失败，请稍后重试。"
	}
	secs := int(time.Until(grant.ExpiresAt).Seconds())
	if secs < 0 {
		secs = 0
	}
	mins := (secs + 59) / 60
	if mins < 1 {
		mins = 1
	}
	roleLabel := "管理员"
	if grant.PlatformRole == "owner" {
		roleLabel = "群主"
	}
	lines := []string{
		"🛠 群配置管理链接",
		fmt.Sprintf("Agent: %s (#%d)", grant.AgentName, grant.AgentID),
		fmt.Sprintf("群: %s / %s", grant.Platform, grant.GroupID),
		fmt.Sprintf("身份: 已验证为%s", roleLabel),
		"管理链接: " + grant.LoginURL,
		"令牌: " + grant.Token,
		fmt.Sprintf("有效期: 约 %d 分钟（一次性使用，过期或使用后失效）", mins),
		"⚠️ 请勿转发此链接或令牌；它只允许修改本群配置。",
		"登录后可在网页配置：群级人格、触发概率/关键词、回复风格、群记忆开关、群级模型（可自带 API Key，服务端加密保存）。",
		"如链接过期，请在群里重新发送 `.group manage`。",
	}
	if grant.IsAgentAdmin {
		agentRole := grant.AgentRole
		if agentRole == "" {
			agentRole = "owner"
		}
		lines = append(lines, fmt.Sprintf("你同时是 Agent 管理者（%s），也可在登录后直接访问管理页: %s", agentRole, grant.DirectURL))
	}
	return strings.Join(lines, "\n")
}
