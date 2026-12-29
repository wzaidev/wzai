package human

import (
	"strings"
	"time"

	humanagent "github.com/wzai/wzai/pkg/agent"
)

// botOnline reports whether the adapter+bot currently has a connected bot.
func (p *plugin) botOnline(adapter, botID string) bool {
	if p == nil || p.ctx == nil {
		return false
	}
	adapter = strings.ToLower(strings.TrimSpace(adapter))
	botID = strings.TrimSpace(botID)
	for _, b := range p.ctx.Bots() {
		if b == nil {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(b.Adapter), adapter) {
			continue
		}
		if botID != "" && strings.TrimSpace(b.ID) != botID {
			continue
		}
		return b.Online
	}
	return false
}

// agentRuntimeStatus returns a non-sensitive per-agent online/routing view.
func (p *plugin) agentRuntimeStatus(agentID uint) map[string]any {
	if p == nil || agentID == 0 {
		return nil
	}
	st := humanagent.Status{}
	if p.rt != nil {
		st = p.rt.Status()
	}
	out := map[string]any{
		"agent_id":        agentID,
		"online":          st.Running,
		"runtime_running": st.Running,
	}
	if p.control != nil {
		last, resolved, sources := p.control.routeStats(agentID)
		out["routed_requests"] = resolved
		out["route_sources"] = sources
		if last != nil {
			out["last_routed_at"] = last.UTC().Format(time.RFC3339Nano)
		}
		if p.control.accounts != nil {
			if rows, err := p.control.accounts.RuntimeAgentBots(agentID); err == nil {
				list := make([]map[string]any, 0, len(rows))
				anyOnline := false
				for _, row := range rows {
					online := p.botOnline(row.Adapter, row.BotID)
					if row.Enabled && online {
						anyOnline = true
					}
					list = append(list, map[string]any{
						"adapter":  strings.ToLower(strings.TrimSpace(row.Adapter)),
						"platform": strings.ToLower(strings.TrimSpace(row.Platform)),
						"bot_id":   strings.TrimSpace(row.BotID),
						"enabled":  row.Enabled,
						"online":   online,
					})
				}
				out["bound_bots"] = len(rows)
				out["bots"] = list
				out["bots_online"] = anyOnline
				out["online"] = st.Running && (anyOnline || len(rows) == 0)
			}
		}
	}
	return out
}

// agentsStatusSummary aggregates multi-agent online/routing state for Health.
func (p *plugin) agentsStatusSummary() map[string]any {
	out := map[string]any{
		"mode":             "multi-agent",
		"count":            0,
		"online":           0,
		"agents":           []map[string]any{},
		"default_agent_id": uint(0),
	}
	if p == nil {
		return out
	}
	if p.control != nil {
		out["default_agent_id"] = p.control.activeAgentID
		out["default_agent_name"] = p.control.activeAgentName
	}
	if p.control == nil || p.control.accounts == nil {
		return out
	}
	rows, err := p.control.accounts.RuntimeAgents()
	if err != nil {
		return out
	}
	agents := make([]map[string]any, 0, len(rows))
	online := 0
	for _, row := range rows {
		st := p.agentRuntimeStatus(row.ID)
		if st == nil {
			continue
		}
		st["name"] = row.Name
		if ok, _ := st["online"].(bool); ok {
			online++
		}
		agents = append(agents, st)
	}
	out["agents"] = agents
	out["count"] = len(agents)
	out["online"] = online
	return out
}
