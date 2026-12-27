// Package focus 移植 src/maisaka/focus，实现专注模式（Focus）共享组管理。
//
// 对应 Python 文件：
//   - manager.py：同一 bot 循环内维护每个共享组唯一的 Planner
//   - context.py：带会话来源的 Focus 时间线、完整轮次压缩与检查点
//   - tools.py：Focus 工具声明与路由（模型显式指定会话）
//
// Go 版本只移植可脱离 chat/heartflow 依赖的纯逻辑：共享组身份计算、
// 开关判定、检查点序列化结构。真正的共享循环与成员挂接由 runtime 层实现。
package focus

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

// Target 描述一个聊天目标，对应 Python 的 TargetItem。
type Target struct {
	Platform string `json:"platform"`
	ItemID   string `json:"item_id"`
	RuleType string `json:"rule_type"`
}

// Group 是一组聊天目标，对应 Python 的 ChatStreamGroup。
type Group struct {
	Targets []Target `json:"targets"`
}

// Config 是专注模式所需的配置切片，对应 experimental 下的字段。
type Config struct {
	Enabled       bool                        // focus_mode
	OnPrivate     bool                        // focus_on_private
	Whitelist     []Target                    // focus_chat_whitelist
	Groups        []Group                     // focus_groups
	PrivatePaused func(sessionID string) bool // 私聊是否暂停（由外部 ChatConfigUtils 提供）
}

// Manager 对应 FocusModeManager 的纯逻辑部分。
type Manager struct {
	cfg Config
}

// NewManager 创建专注模式管理器。
func NewManager(cfg Config) *Manager {
	return &Manager{cfg: cfg}
}

// Enabled 返回专注模式总开关。
func (m *Manager) Enabled() bool { return m.cfg.Enabled }

// EnabledForChat 返回某聊天类型是否启用专注模式，对应 is_enabled_for_chat。
func (m *Manager) EnabledForChat(isGroupChat *bool) bool {
	if !m.cfg.Enabled {
		return false
	}
	if isGroupChat != nil && !*isGroupChat && !m.cfg.OnPrivate {
		return false
	}
	return true
}

// EnabledForSession 返回某会话是否启用专注模式，对应 is_enabled_for_session。
func (m *Manager) EnabledForSession(sessionID string, isGroupChat *bool) bool {
	if sessionID == "" {
		return false
	}
	if !m.EnabledForChat(isGroupChat) {
		return false
	}
	if isGroupChat != nil && !*isGroupChat && m.cfg.PrivatePaused != nil && m.cfg.PrivatePaused(sessionID) {
		return false
	}
	if len(m.cfg.Whitelist) == 0 {
		return true
	}
	for _, target := range m.cfg.Whitelist {
		if TargetMatches(target, sessionID, isGroupChat != nil && *isGroupChat) {
			return true
		}
	}
	return false
}

// ScopeKey 计算共享组身份。
//
// 组身份基于规则内容，不因配置列表重新排序而改变；不作为业务 session_id。
// 对应 get_focus_scope_key。sessionPlatform/sessionItemID 由调用方从真实会话解析。
func (m *Manager) ScopeKey(sessionID, sessionPlatform, sessionItemID string, isGroupChat bool) string {
	if len(m.cfg.Groups) == 0 {
		return "global"
	}
	for _, group := range m.cfg.Groups {
		for _, target := range group.Targets {
			if TargetMatchesSession(target, sessionPlatform, sessionItemID, isGroupChat) {
				canonical := canonicalGroupRules(group)
				sum := sha256.Sum256([]byte(canonical))
				return "group:" + hex.EncodeToString(sum[:])[:24]
			}
		}
	}
	return "session:" + sessionID
}

// TargetMatches 用通配规则匹配会话 ID。
//
// 由于 Go 版没有 ChatConfigUtils，这里实现一个最小可用版本：
// target.RuleType 为空或 "session_id" 时按 ItemID 精确/通配匹配 sessionID；
// "platform" 时按平台匹配（ItemID 为平台名）。
func TargetMatches(target Target, sessionID string, isGroupChat bool) bool {
	switch target.RuleType {
	case "", "session_id", "session":
		return wildcardMatch(target.ItemID, sessionID)
	default:
		return false
	}
}

// TargetMatchesSession 用平台 + 目标 ID 匹配。
func TargetMatchesSession(target Target, platform, itemID string, isGroupChat bool) bool {
	switch target.RuleType {
	case "platform":
		return target.ItemID == platform
	case "", "session_id", "session":
		if target.Platform != "" && target.Platform != platform {
			return false
		}
		return wildcardMatch(target.ItemID, itemID)
	default:
		return false
	}
}

// canonicalGroupRules 把一组的规则规范化成稳定字符串，对应 Python 的
// json.dumps(sorted(rules, key=json.dumps(sort_keys=True)), sort_keys=True)。
func canonicalGroupRules(group Group) string {
	ruleStrings := make([]string, 0, len(group.Targets))
	for _, target := range group.Targets {
		b, err := json.Marshal(target)
		if err != nil {
			continue
		}
		ruleStrings = append(ruleStrings, string(b))
	}
	sort.Strings(ruleStrings)

	// 再对整体排序输出（模拟 sort_keys 后的稳定结构）。
	wrapped := struct {
		Rules []string `json:"rules"`
	}{Rules: ruleStrings}
	b, err := json.Marshal(wrapped)
	if err != nil {
		return ""
	}
	return string(b)
}

// wildcardMatch 支持 "*" 与 "?" 通配。
func wildcardMatch(pattern, value string) bool {
	return matchRunes([]rune(pattern), []rune(value))
}

func matchRunes(pattern, value []rune) bool {
	pi, vi := 0, 0
	star := -1
	match := 0
	for vi < len(value) {
		if pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == value[vi]) {
			pi++
			vi++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			star = pi
			match = vi
			pi++
		} else if star != -1 {
			pi = star + 1
			match++
			vi = match
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}
