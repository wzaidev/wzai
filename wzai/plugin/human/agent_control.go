package human

import (
	"strings"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/internal/accounts"
	humanagent "github.com/wzai/wzai/pkg/agent"
)

func eventBotID(e *core.Event) string {
	if e == nil {
		return ""
	}
	if id := strings.TrimSpace(e.BotID); id != "" {
		return id
	}
	if e.Bot != nil {
		return strings.TrimSpace(e.Bot.ID)
	}
	return ""
}

func (p *plugin) resolveEventAgent(e *core.Event) (uint, bool) {
	if p == nil || p.control == nil {
		return 0, true
	}
	if e == nil {
		return 0, true
	}
	return p.control.resolveAgent(e.Adapter, "", eventBotID(e))
}

func (p *plugin) groupOverrideFor(agentID uint, e *core.Event) *accounts.EffectiveGroupSetting {
	if p == nil || p.control == nil || e == nil || e.MessageType != "group" {
		return nil
	}
	return p.control.groupOverride(agentID, e.Adapter, e.GroupID)
}

// inboundForEvent builds the inbound message with control-plane enrichment
// (canonical user id, group model override, group prompt/memory settings).
func (p *plugin) inboundForEvent(e *core.Event) humanagent.InboundMessage {
	agentID, _ := p.resolveEventAgent(e)
	ov := p.groupOverrideFor(agentID, e)
	msg := inboundFromEvent(e, p.cfg)
	return p.applyGroupSettings(msg, e, ov, agentID)
}

// groupAllowedWithOverride applies global blacklist/whitelist with per-group
// override:
//   - explicit enabled=false denies;
//   - override blacklist_groups denies;
//   - override whitelist_groups (non-empty) requires membership;
//   - explicit enabled=true allows (unless the above deny);
//   - otherwise falls back to the global gate.
func (p *plugin) groupAllowedWithOverride(groupID string, ov *accounts.EffectiveGroupSetting) bool {
	if ov == nil {
		return p.gate.groupAllowed(groupID)
	}
	if enabled, ok := ov.BoolSetting("enabled"); ok && !enabled {
		return false
	}
	if list, ok := ov.StringListSetting("blacklist_groups"); ok && containsFold(list, groupID) {
		return false
	}
	if list, ok := ov.StringListSetting("whitelist_groups"); ok && len(list) > 0 {
		return containsFold(list, groupID)
	}
	if enabled, ok := ov.BoolSetting("enabled"); ok && enabled {
		return true
	}
	return p.gate.groupAllowed(groupID)
}

// shouldTriggerWithOverride applies explicit mentions/nicknames plus group
// trigger_keywords / trigger_probability overrides.
func (p *plugin) shouldTriggerWithOverride(msg humanagent.InboundMessage, isGroup bool, botID string, ov *accounts.EffectiveGroupSetting) bool {
	text := strings.TrimSpace(msg.Text)
	if p.gate.shouldTrigger(msg.Mentioned, !isGroup, msg.At, botID, text) {
		return true
	}
	if ov == nil {
		return false
	}
	if list, ok := ov.StringListSetting("trigger_keywords", "keywords"); ok && containsKeyword(text, list) {
		return true
	}
	if list, ok := ov.StringListSetting("nicknames"); ok && containsKeyword(text, list) {
		return true
	}
	if prob, ok := ov.FloatSetting("trigger_probability"); ok {
		return rollProbability(prob)
	}
	return false
}

// replyFrequencyAllowed applies the group reply_frequency override.
func (p *plugin) replyFrequencyAllowed(ov *accounts.EffectiveGroupSetting) bool {
	if ov == nil {
		return true
	}
	if freq, ok := ov.FloatSetting("reply_frequency"); ok {
		return rollProbability(freq)
	}
	return true
}

// ensureOperator grants aperson operator permission to canonical admins/owners.
// Host owners and explicit plugin operators remain global; control-plane
// canonical admins are granted ONLY for the resolved agent so an admin of
// agent A does not become an operator on agent B.
func (p *plugin) ensureOperator(agentID uint, e *core.Event, userID string) {
	if p == nil || p.rt == nil || e == nil || strings.TrimSpace(userID) == "" {
		return
	}
	if _, ok := p.owners[userID]; ok {
		p.rt.AddOperator(e.Adapter, userID)
		return
	}
	if p.control != nil && p.control.isOperator(agentID, e.Adapter, userID) {
		p.rt.AddAgentOperator(agentID, e.Adapter, userID)
		if u, _ := p.control.canonicalUser(e.Adapter, userID); u != nil {
			if key := accounts.CanonicalUserKey(u); key != "" {
				p.rt.AddAgentOperator(agentID, e.Adapter, key)
			}
		}
	}
}
