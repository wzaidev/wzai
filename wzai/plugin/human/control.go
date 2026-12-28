package human

// 本文件把多 Agent 控制面（accounts）接入 human 插件运行时：
//   - Agent 路由：agent_bots (adapter/platform, bot_id) -> agent；无绑定回退默认/唯一 Agent；
//     歧义拒绝并记日志（不猜）；单进程当前只支持一个活跃 core。
//   - 群级覆盖：按 agent_id+platform+group_id 读取 group_settings（带缓存/即时失效）。
//   - 群级模型：解密后的模型覆盖随消息注入/清理（按 request 生效，不泄漏到其他群）。
//   - IM 身份合并：canonical 用户身份用于权限/operator；私有会话按 canonical 键共享。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/internal/accounts"
	"github.com/wzai/wzai/internal/db"
	humanagent "github.com/wzai/wzai/pkg/agent"
	servicewebui "github.com/wzai/wzai/service/webui"
)

type controlPlane struct {
	log             *slog.Logger
	accounts        *accounts.Service
	activeAgentID   uint
	activeAgentName string

	mu     sync.RWMutex
	warned map[string]time.Time
}

func newControlPlane(ctx *wzai.Context, log *slog.Logger) *controlPlane {
	c := &controlPlane{log: log, warned: map[string]time.Time{}}
	if ctx == nil {
		return c
	}
	svc, ok := ctx.GetService("webui")
	if !ok {
		return c
	}
	web, ok := svc.(*servicewebui.Service)
	if !ok || web == nil || web.Accounts() == nil {
		return c
	}
	c.accounts = web.Accounts()
	if def, err := c.accounts.EnsureDefaultAgent(); err != nil {
		c.warnThrottled("bootstrap", "human: 默认 Agent 引导失败（多 Agent 并发运行时尚未支持）: %v", err)
	} else if def != nil {
		c.activeAgentID = def.ID
		c.activeAgentName = def.Name
	}
	return c
}

func (c *controlPlane) warnThrottled(key, format string, args ...any) {
	if c == nil || c.log == nil {
		return
	}
	now := time.Now()
	c.mu.Lock()
	if last, ok := c.warned[key]; ok && now.Sub(last) < 10*time.Second {
		c.mu.Unlock()
		return
	}
	c.warned[key] = now
	c.mu.Unlock()
	c.log.Warn("human control-plane: " + fmt.Sprintf(format, args...))
}

// resolveAgent resolves the message bot binding to an agent.
// ok=false means the event must be rejected (ambiguous binding or bound to a
// different agent than the single active runtime).
func (c *controlPlane) resolveAgent(adapter, platform, botID string) (uint, bool) {
	if c == nil || c.accounts == nil {
		// Legacy/no control-plane mode: single local agent, behavior unchanged.
		return 0, true
	}
	a, source, err := c.accounts.ResolveAgentForBot(adapter, platform, botID)
	if err != nil {
		c.warnThrottled("route:"+adapter+":"+botID, "human: 拒绝路由歧义消息 adapter=%s bot=%s source=%s err=%v", adapter, botID, source, err)
		return 0, false
	}
	if a == nil {
		return 0, true
	}
	active := c.activeAgentID
	if active == 0 {
		// No default/unique agent was established at startup (ambiguous
		// multi-agent setup); fail closed instead of guessing.
		c.warnThrottled("noactive", "human: 未确定活跃 Agent，拒绝消息（已绑定 agent=%d source=%s）", a.ID, source)
		return 0, false
	}
	if a.ID != active {
		c.warnThrottled("mismatch", "human: 消息绑定 agent=%d 与当前单活跃运行时 agent=%d 不一致；多 Agent 并发运行时尚未实现，拒绝该消息", a.ID, active)
		return 0, false
	}
	return a.ID, true
}

func (c *controlPlane) groupOverride(agentID uint, platform, groupID string) *accounts.EffectiveGroupSetting {
	if c == nil || c.accounts == nil || agentID == 0 || strings.TrimSpace(groupID) == "" {
		return nil
	}
	eff, err := c.accounts.EffectiveGroupSetting(agentID, strings.ToLower(strings.TrimSpace(platform)), groupID)
	if err != nil {
		if !errors.Is(err, accounts.ErrNotFound) {
			c.warnThrottled("group:"+platform+":"+groupID, "human: 读取群级覆盖失败 platform=%s group=%s err=%v", platform, groupID, err)
		}
		return nil
	}
	return eff
}

func (c *controlPlane) canonicalUser(adapter, userID string) (*db.User, *db.IMIdentity) {
	if c == nil || c.accounts == nil || strings.TrimSpace(userID) == "" {
		return nil, nil
	}
	u, ident, err := c.accounts.ResolveCanonicalIM(adapter, userID)
	if err != nil {
		return nil, nil
	}
	return u, ident
}

// effectiveRole returns the canonical account's role on the agent.
func (c *controlPlane) effectiveRole(agentID uint, adapter, userID string) core.Role {
	if c == nil || c.accounts == nil || strings.TrimSpace(userID) == "" {
		return core.RoleMember
	}
	u, role, _, err := c.accounts.EffectiveAgentRole(agentID, adapter, userID)
	if err != nil || u == nil {
		return core.RoleMember
	}
	switch {
	case u.IsRoot:
		return core.RoleMaster
	case role == accounts.RoleOwner:
		return core.RoleOwner
	case role == accounts.RoleAdmin:
		return core.RoleAdmin
	default:
		return core.RoleMember
	}
}

// isOperator reports whether the identity is a canonical operator/admin.
func (c *controlPlane) isOperator(agentID uint, adapter, userID string) bool {
	return c.effectiveRole(agentID, adapter, userID).Allows(core.RoleAdmin)
}

func rollProbability(p float64) bool {
	if p <= 0 {
		return false
	}
	if p >= 1 {
		return true
	}
	return rand.Float64() < p
}

func containsFold(list []string, value string) bool {
	value = strings.TrimSpace(value)
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), value) {
			return true
		}
	}
	return false
}

func containsKeyword(text string, keywords []string) bool {
	lower := strings.ToLower(text)
	for _, k := range keywords {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != "" && strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// applyGroupSettings enriches an inbound message with canonical identity,
// group-scoped model override and group prompt/memory fields.
func (p *plugin) applyGroupSettings(msg humanagent.InboundMessage, e *core.Event, ov *accounts.EffectiveGroupSetting, agentID uint) humanagent.InboundMessage {
	if p.control != nil && e != nil {
		if u, _ := p.control.canonicalUser(e.Adapter, msg.UserID); u != nil {
			msg.CanonicalUserID = accounts.CanonicalUserKey(u)
		}
	}
	_ = agentID
	if ov == nil {
		return msg
	}
	if ov.Model != nil && (ov.Model.Provider != "" || ov.Model.BaseURL != "" || ov.Model.Model != "" || ov.Model.APIKey != "") {
		msg.ModelOverride = &humanagent.ModelOverride{
			Provider: ov.Model.Provider, BaseURL: ov.Model.BaseURL,
			Model: ov.Model.Model, APIKey: ov.Model.APIKey,
		}
	}
	if v, ok := ov.StringSetting("personality"); ok {
		msg.GroupPersonality = v
	}
	if v, ok := ov.StringSetting("reply_style", "reply_mode"); ok {
		msg.GroupReplyStyle = v
	}
	if v, ok := ov.BoolSetting("group_memory_enabled", "group_memory"); ok {
		b := v
		msg.GroupMemoryEnabled = &b
	}
	return msg
}

// context helper avoid unused import warning if future use
var _ = context.Background
