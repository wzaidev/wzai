package accounts

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/db"
)

// ErrAgentAmbiguous is returned when several agents exist and neither an
// explicit bot binding nor a "default" agent determines the target. Callers
// must reject instead of guessing.
var ErrAgentAmbiguous = errors.New("multiple agents exist and no explicit binding/default agent")

// EnsureDefaultAgent idempotently bootstraps the default agent:
//   - if a "default" agent exists, return it;
//   - if no agent exists at all, create one named "default" owned by root;
//   - if exactly one agent exists, treat it as the default (legacy single-agent
//     deployments keep working without migrating rows);
//   - if several agents exist without a "default", return ErrAgentAmbiguous.
func (s *Service) EnsureDefaultAgent() (*db.Agent, error) {
	a, _, err := s.ResolveAgentForBot("", "", "")
	if err == nil && a != nil {
		return a, nil
	}
	if err != nil && !errors.Is(err, ErrAgentAmbiguous) {
		return nil, err
	}
	// No agent exists at all.
	var count int64
	if cerr := s.db.Model(&db.Agent{}).Count(&count).Error; cerr != nil {
		return nil, cerr
	}
	if count == 0 {
		root, rerr := s.RootUser()
		if rerr != nil {
			return nil, rerr
		}
		return s.CreateAgent(root.ID, "default", "默认 Agent", nil)
	}
	return nil, ErrAgentAmbiguous
}

// AgentRoute describes how an agent was resolved for a bot/event.
type AgentRoute struct {
	Agent *db.Agent
	// Source is one of: "bot", "default", "single", "none".
	Source string
}

// ResolveAgentForBot resolves (adapter/platform, bot_id) -> agent using the
// agent_bots bindings, with deterministic fallback:
//  1. enabled bot binding(s) matching the bot id and adapter/platform;
//     more than one distinct agent -> ErrAgentAmbiguous;
//  2. the agent named "default";
//  3. the unique agent when exactly one exists;
//  4. nil with source "none" when no agents exist (single-agent legacy mode);
//  5. otherwise ErrAgentAmbiguous.
func (s *Service) ResolveAgentForBot(adapter, platform, botID string) (*db.Agent, string, error) {
	norm := func(v string) string { return strings.ToLower(strings.TrimSpace(v)) }
	adapter = norm(adapter)
	platform = norm(platform)
	if platform == "" {
		platform = adapter
	}
	botID = strings.TrimSpace(botID)

	if botID != "" && (adapter != "" || platform != "") {
		var bots []db.AgentBot
		if err := s.db.Where("bot_id = ? AND enabled = ?", botID, true).Order("id ASC").Find(&bots).Error; err != nil {
			return nil, "", err
		}
		seen := map[uint]struct{}{}
		for _, b := range bots {
			ba, bp := norm(b.Adapter), norm(b.Platform)
			if ba != adapter && bp != adapter && bp != platform && ba != platform {
				continue
			}
			seen[b.AgentID] = struct{}{}
		}
		if len(seen) > 1 {
			return nil, "", fmt.Errorf("%w: bot %s/%s bound to multiple agents", ErrAgentAmbiguous, platform, botID)
		}
		if len(seen) == 1 {
			var agentID uint
			for id := range seen {
				agentID = id
			}
			var a db.Agent
			if err := s.db.First(&a, agentID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, "", ErrNotFound
				}
				return nil, "", err
			}
			return &a, "bot", nil
		}
	}

	var def db.Agent
	err := s.db.Where("LOWER(name) = ?", "default").Order("id ASC").First(&def).Error
	if err == nil {
		return &def, "default", nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, "", err
	}

	var agents []db.Agent
	if err := s.db.Order("id ASC").Find(&agents).Error; err != nil {
		return nil, "", err
	}
	switch len(agents) {
	case 0:
		return nil, "none", nil
	case 1:
		return &agents[0], "single", nil
	default:
		return nil, "", ErrAgentAmbiguous
	}
}

// AgentIDs returns all control-plane agent ids ordered ascending.
func (s *Service) AgentIDs() ([]uint, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	var ids []uint
	if err := s.db.Model(&db.Agent{}).Order("id ASC").Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

// RuntimeAgentConfig returns the agent's config map with sensitive values
// decrypted for in-process runtime use (never serialize/log the result).
func (s *Service) RuntimeAgentConfig(agentID uint) map[string]any {
	if s == nil || s.db == nil || agentID == 0 {
		return nil
	}
	var a db.Agent
	if err := s.db.First(&a, agentID).Error; err != nil {
		return nil
	}
	cfg := decodeJSONMap(a.Config)
	if len(cfg) == 0 {
		return cfg
	}
	dec, err := s.decryptSensitive(cfg)
	if err != nil {
		return nil
	}
	out, _ := dec.(map[string]any)
	return out
}

// RuntimeAgentBots returns all bot bindings for an agent (including disabled)
// for runtime online/routing status reporting.
func (s *Service) RuntimeAgentBots(agentID uint) ([]db.AgentBot, error) {
	if s == nil || s.db == nil || agentID == 0 {
		return nil, nil
	}
	var rows []db.AgentBot
	if err := s.db.Where("agent_id = ?", agentID).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// RuntimeAgents returns all agents ordered by id for status reporting.
func (s *Service) RuntimeAgents() ([]db.Agent, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	var rows []db.Agent
	if err := s.db.Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// AgentDefaultSandboxTarget returns the configured default SSH sandbox target
// name for an agent (agent.Config sandbox_target / default_sandbox).
func (s *Service) AgentDefaultSandboxTarget(agentID uint) string {
	if agentID == 0 {
		return ""
	}
	var a db.Agent
	if err := s.db.First(&a, agentID).Error; err != nil {
		return ""
	}
	cfg := decodeJSONMap(a.Config)
	for _, key := range []string{"sandbox_target", "default_sandbox", "default_sandbox_target"} {
		if v, ok := cfg[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// group override cache / effective settings
// ---------------------------------------------------------------------------

// GroupModelOverride is the decrypted group-scoped model configuration.
type GroupModelOverride struct {
	Provider string
	BaseURL  string
	Model    string
	APIKey   string
}

// EffectiveGroupSetting is the runtime-facing group override (settings plus
// decrypted group model). API key is only held in memory and never logged.
type EffectiveGroupSetting struct {
	AgentID  uint
	Platform string
	GroupID  string
	Version  int
	Settings map[string]any
	Model    *GroupModelOverride
	Row      *db.GroupSetting
}

const groupSettingCacheTTL = 30 * time.Second

// RefreshGroupSettings clears the in-process group override cache.
func (s *Service) RefreshGroupSettings() {
	s.groupCacheMu.Lock()
	s.groupCache = nil
	s.groupCacheMu.Unlock()
}

func groupSettingCacheKey(agentID uint, platform, groupID string) string {
	return fmt.Sprintf("%d\x00%s\x00%s", agentID, strings.ToLower(strings.TrimSpace(platform)), strings.TrimSpace(groupID))
}

func (s *Service) invalidateGroupSetting(agentID uint, platform, groupID string) {
	s.groupCacheMu.Lock()
	delete(s.groupCache, groupSettingCacheKey(agentID, platform, groupID))
	s.groupCacheMu.Unlock()
}

// EffectiveGroupSetting loads a group override with a small in-process cache;
// writes through the service invalidate it immediately. Returns ErrNotFound
// when no override row exists.
func (s *Service) EffectiveGroupSetting(agentID uint, platform, groupID string) (*EffectiveGroupSetting, error) {
	platform = strings.TrimSpace(platform)
	groupID = strings.TrimSpace(groupID)
	if agentID == 0 || platform == "" || groupID == "" {
		return nil, ErrNotFound
	}
	key := groupSettingCacheKey(agentID, platform, groupID)
	now := time.Now()
	s.groupCacheMu.RLock()
	entry := s.groupCache[key]
	s.groupCacheMu.RUnlock()
	var row *db.GroupSetting
	if entry != nil && now.Sub(entry.loadedAt) < groupSettingCacheTTL {
		cp := *entry.row
		row = &cp
	} else {
		found, err := s.findGroupSetting(agentID, platform, groupID)
		if err != nil {
			return nil, err
		}
		cp := *found
		row = &cp
		s.groupCacheMu.Lock()
		if s.groupCache == nil {
			s.groupCache = map[string]*groupSettingCacheEntry{}
		}
		s.groupCache[key] = &groupSettingCacheEntry{row: &cp, loadedAt: now}
		s.groupCacheMu.Unlock()
	}
	eff := &EffectiveGroupSetting{
		AgentID: row.AgentID, Platform: row.Platform, GroupID: row.GroupID, Version: row.Version,
		Settings: decodeJSONMap(row.Settings), Row: row,
	}
	if row.ModelProvider != "" || row.ModelBaseURL != "" || row.ModelName != "" || row.ModelAPIKeyEnc != "" {
		m := &GroupModelOverride{
			Provider: strings.TrimSpace(row.ModelProvider),
			BaseURL:  strings.TrimSpace(row.ModelBaseURL),
			Model:    strings.TrimSpace(row.ModelName),
		}
		if row.ModelAPIKeyEnc != "" {
			dec, derr := s.decrypt(row.ModelAPIKeyEnc)
			if derr != nil {
				return nil, derr
			}
			m.APIKey = dec
		}
		eff.Model = m
	}
	return eff, nil
}

type groupSettingCacheEntry struct {
	row      *db.GroupSetting
	loadedAt time.Time
}

// Settings helpers ---------------------------------------------------------

// SandboxTargetSetting returns the group-scoped sandbox_target override
// (empty string means "no override").
func (e *EffectiveGroupSetting) SandboxTargetSetting() string {
	if e == nil {
		return ""
	}
	if v, ok := e.Settings["sandbox_target"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// StringSetting returns a string value from effective settings.
func (e *EffectiveGroupSetting) StringSetting(keys ...string) (string, bool) {
	if e == nil {
		return "", false
	}
	for _, k := range keys {
		if v, ok := e.Settings[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

// BoolSetting returns a boolean value from effective settings.
func (e *EffectiveGroupSetting) BoolSetting(keys ...string) (bool, bool) {
	if e == nil {
		return false, false
	}
	for _, k := range keys {
		if v, ok := e.Settings[k].(bool); ok {
			return v, true
		}
	}
	return false, false
}

// FloatSetting returns a numeric value from effective settings.
func (e *EffectiveGroupSetting) FloatSetting(keys ...string) (float64, bool) {
	if e == nil {
		return 0, false
	}
	for _, k := range keys {
		if v, ok := e.Settings[k]; ok {
			if f, ok2 := toFloat(v); ok2 {
				return f, true
			}
		}
	}
	return 0, false
}

// StringListSetting returns a string list value from effective settings.
func (e *EffectiveGroupSetting) StringListSetting(keys ...string) ([]string, bool) {
	if e == nil {
		return nil, false
	}
	for _, k := range keys {
		if v, ok := e.Settings[k]; ok {
			if list, ok2 := toStringSlice(v); ok2 {
				return list, true
			}
		}
	}
	return nil, false
}
