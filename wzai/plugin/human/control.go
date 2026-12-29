package human

// 本文件把多 Agent 控制面（accounts）接入 human 插件运行时：
//   - Agent 路由：agent_bots (adapter/platform, bot_id) -> agent；无绑定回退默认/唯一 Agent；
//     歧义拒绝并记日志（不猜）；同一进程内多个控制面 Agent 同时在线。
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

	routeMu sync.RWMutex
	routes  map[uint]*agentRouteActivity
}

type agentRouteActivity struct {
	lastSeen time.Time
	resolved uint64
	sources  map[string]struct{}
}

// recordRoute tracks per-agent routing activity for status/health reporting.
func (c *controlPlane) recordRoute(agentID uint, adapter, botID, source string) {
	if c == nil || agentID == 0 {
		return
	}
	c.routeMu.Lock()
	if c.routes == nil {
		c.routes = map[uint]*agentRouteActivity{}
	}
	act := c.routes[agentID]
	if act == nil {
		act = &agentRouteActivity{sources: map[string]struct{}{}}
		c.routes[agentID] = act
	}
	act.lastSeen = time.Now()
	act.resolved++
	if source != "" {
		act.sources[source] = struct{}{}
	}
	c.routeMu.Unlock()
}

func (c *controlPlane) routeStats(agentID uint) (lastSeen *time.Time, resolved uint64, sources []string) {
	if c == nil {
		return nil, 0, nil
	}
	c.routeMu.RLock()
	defer c.routeMu.RUnlock()
	act := c.routes[agentID]
	if act == nil {
		return nil, 0, nil
	}
	if !act.lastSeen.IsZero() {
		t := act.lastSeen
		lastSeen = &t
	}
	resolved = act.resolved
	for s := range act.sources {
		sources = append(sources, s)
	}
	return lastSeen, resolved, sources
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
		c.warnThrottled("bootstrap", "human: 未解析到默认 Agent（多 Agent 无 default 时将按 bot 绑定路由，歧义 fail closed）: %v", err)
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
	if c.warned == nil {
		c.warned = map[string]time.Time{}
	}
	if last, ok := c.warned[key]; ok && now.Sub(last) < 10*time.Second {
		c.mu.Unlock()
		return
	}
	c.warned[key] = now
	c.mu.Unlock()
	c.log.Warn("human control-plane: " + fmt.Sprintf(format, args...))
}

// resolveAgent resolves the message bot binding to an agent.
// Any valid resolved control-plane agent is accepted (multi-agent online in
// one process). ok=false means the event must be rejected: ambiguous bot
// binding / missing bound agent / ambiguous multi-agent setup without a
// default are all fail-closed.
func (c *controlPlane) resolveAgent(adapter, platform, botID string) (uint, bool) {
	if c == nil || c.accounts == nil {
		// Legacy/no control-plane mode: single local agent, behavior unchanged.
		return 0, true
	}
	a, source, err := c.accounts.ResolveAgentForBot(adapter, platform, botID)
	if err != nil {
		c.warnThrottled("route:"+adapter+":"+botID, "human: 拒绝路由歧义/不可用消息 adapter=%s bot=%s source=%s err=%v", adapter, botID, source, err)
		return 0, false
	}
	if a == nil {
		return 0, true
	}
	c.recordRoute(a.ID, adapter, botID, source)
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
// agent id, agent-level defaults, group-scoped model override and group
// prompt/memory fields. Agent defaults apply first and group overrides win.
func (p *plugin) applyGroupSettings(msg humanagent.InboundMessage, e *core.Event, ov *accounts.EffectiveGroupSetting, agentID uint) humanagent.InboundMessage {
	msg.AgentID = agentID
	if p.control != nil && e != nil {
		if u, _ := p.control.canonicalUser(e.Adapter, msg.UserID); u != nil {
			msg.CanonicalUserID = accounts.CanonicalUserKey(u)
		}
	}
	if p.control != nil && agentID != 0 {
		if def := p.control.agentDefaults(agentID); def != nil {
			if def.model != nil {
				msg.ModelOverride = def.model
			}
			if def.personality != "" {
				msg.GroupPersonality = def.personality
			}
			if def.replyStyle != "" {
				msg.GroupReplyStyle = def.replyStyle
			}
		}
	}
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

// agentDefaults is the agent-level config subset applied as per-message
// defaults before group overrides (group settings take precedence).
type agentDefaults struct {
	personality string
	replyStyle  string
	model       *humanagent.ModelOverride
}

func (c *controlPlane) agentDefaults(agentID uint) *agentDefaults {
	if c == nil || c.accounts == nil || agentID == 0 {
		return nil
	}
	cfg := c.accounts.RuntimeAgentConfig(agentID)
	if len(cfg) == 0 {
		return nil
	}
	def := &agentDefaults{}
	if v, ok := cfg["personality"].(string); ok {
		def.personality = strings.TrimSpace(v)
	} else if v, ok := cfg["persona"].(string); ok {
		def.personality = strings.TrimSpace(v)
	}
	for _, key := range []string{"reply_style", "reply_mode", "style"} {
		if v, ok := cfg[key].(string); ok && strings.TrimSpace(v) != "" {
			def.replyStyle = strings.TrimSpace(v)
			break
		}
	}
	// Model config supports either a nested "model" object or flat keys
	// (model/provider/base_url/api_key). Empty => use global model config.
	model := &humanagent.ModelOverride{}
	if nested, ok := cfg["model"].(map[string]any); ok {
		model.Provider = firstString(nested, "provider")
		model.BaseURL = firstString(nested, "base_url", "baseUrl", "baseURL")
		model.Model = firstString(nested, "model", "name", "id")
		model.APIKey = firstString(nested, "api_key", "apiKey", "key")
	} else {
		if v, ok := cfg["model"].(string); ok {
			model.Model = strings.TrimSpace(v)
		}
		model.Provider = firstString(cfg, "provider")
		model.BaseURL = firstString(cfg, "base_url", "baseUrl", "baseURL")
		model.APIKey = firstString(cfg, "api_key", "apiKey")
	}
	if model.Provider != "" || model.BaseURL != "" || model.Model != "" || model.APIKey != "" {
		def.model = model
	}
	if def.personality == "" && def.replyStyle == "" && def.model == nil {
		return nil
	}
	return def
}

func firstString(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// context helper avoid unused import warning if future use
var _ = context.Background
