package platformio

import (
	"os"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// PolicyAction 是适配器策略对某类聊天采取的动作。
//
// 对应 Python：adapter_policy.py 中的 default_action / chat override 取值。
type PolicyAction string

// 策略动作常量。
const (
	// PolicyPass 正常放行（收发都允许）。
	PolicyPass PolicyAction = "pass"
	// PolicyDrop 丢弃该目标的消息（静默）。
	PolicyDrop PolicyAction = "drop"
	// PolicyMonitor 只监听：接收但不回复。
	PolicyMonitor PolicyAction = "monitor"
)

// PolicyDecision 是一次策略评估结果。
type PolicyDecision struct {
	// Action 是最终采取的动作。
	Action PolicyAction
	// Source 记录决策来源（default / adapter:<id> / chat:<platform>:<id>），便于日志排查。
	Source string
	// Paused 表示私聊回复被暂停（对应 reply_pause 语义）。
	Paused bool
}

// AdapterIdentity 标识一个适配器实例，用于匹配策略条目。
type AdapterIdentity struct {
	AdapterID string
	PluginID  string
	Platform  string
}

// chatOverride 是单个聊天目标的策略覆盖。
type chatOverride struct {
	Action    PolicyAction
	Paused    bool
	UpdatedAt time.Time
}

// AdapterPolicy 管理适配器级与聊天级的收发策略。
//
// 对应 Python：adapter_policy.py 的 AdapterPolicyManager（简化为内存版 +
// TOML 持久化由 WebUI 配置面完成；行为保持一致）：
//   - 每种聊天类型（group/private）有默认动作；
//   - 可按 platform+item_id 覆盖；
//   - evaluate 按“聊天覆盖 > 默认”的优先级返回决策。
type AdapterPolicy struct {
	mu sync.RWMutex

	defaults map[string]PolicyAction
	// overrides 的键为 "platform:item_id"。
	overrides map[string]chatOverride
	policyDir string
}

// NewAdapterPolicy 创建策略管理器并加载默认动作。
func NewAdapterPolicy() *AdapterPolicy {
	return &AdapterPolicy{
		defaults: map[string]PolicyAction{
			"group":   PolicyPass,
			"private": PolicyPass,
		},
		overrides: map[string]chatOverride{},
	}
}

// DefaultActions 返回各聊天类型的默认动作副本。
func (p *AdapterPolicy) DefaultActions() map[string]PolicyAction {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]PolicyAction, len(p.defaults))
	for k, v := range p.defaults {
		out[k] = v
	}
	return out
}

// SetDefaultAction 设置某聊天类型的默认动作。
func (p *AdapterPolicy) SetDefaultAction(chatType string, action PolicyAction) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.defaults[normalizeChatType(chatType)] = action
}

// SetChatOverride 设置某目标的策略覆盖。
func (p *AdapterPolicy) SetChatOverride(platform, itemID string, action PolicyAction, paused bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.overrides[overrideKey(platform, itemID)] = chatOverride{
		Action: action, Paused: paused, UpdatedAt: time.Now(),
	}
}

// RemoveChatOverrides 移除某目标的覆盖。
func (p *AdapterPolicy) RemoveChatOverrides(platform, itemID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.overrides, overrideKey(platform, itemID))
}

// Evaluate 评估目标策略。
//
// 对应 Python：AdapterPolicyManager.evaluate / _evaluate_policy。
// 优先级：聊天覆盖 > 默认动作；paused 只对私聊暂停回复有意义，群聊忽略。
func (p *AdapterPolicy) Evaluate(routeKey RouteKey, chatType, targetID string) PolicyDecision {
	chatType = normalizeChatType(chatType)

	p.mu.RLock()
	defer p.mu.RUnlock()

	if ov, ok := p.overrides[overrideKey(routeKey.Platform, targetID)]; ok {
		return PolicyDecision{Action: ov.Action, Source: "chat:" + routeKey.Platform + ":" + targetID, Paused: ov.Paused}
	}
	if ov, ok := p.overrides[overrideKey("*", targetID)]; ok {
		return PolicyDecision{Action: ov.Action, Source: "chat:*:" + targetID, Paused: ov.Paused}
	}

	action, ok := p.defaults[chatType]
	if !ok {
		action = PolicyPass
	}
	return PolicyDecision{Action: action, Source: "default:" + chatType}
}

// IsTargetAllowed 判断是否允许与目标交互（pass 或 monitor 视为允许接收）。
func (p *AdapterPolicy) IsTargetAllowed(routeKey RouteKey, chatType, targetID string) bool {
	return p.Evaluate(routeKey, chatType, targetID).Action != PolicyDrop
}

// ShouldReply 判断是否允许回复（pass 才回复；monitor/drop 都不回复）。
func (p *AdapterPolicy) ShouldReply(routeKey RouteKey, chatType, targetID string) bool {
	decision := p.Evaluate(routeKey, chatType, targetID)
	if decision.Action != PolicyPass {
		return false
	}
	if chatType == "private" && decision.Paused {
		return false
	}
	return true
}

// ApplyConfig 从主配置刷新策略：
// 对应 Python：adapter_policy 与 chat.reply_timing 的联动，
// 把 private_reply_pause_rules 转成聊天覆盖（pass + paused）。
func (p *AdapterPolicy) ApplyConfig(cfg *config.Config) {
	if cfg == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, rule := range cfg.Chat.ReplyTiming.PrivateReplyPauseRules {
		p.overrides[overrideKey(rule.Platform, rule.ItemID)] = chatOverride{
			Action: PolicyPass, Paused: rule.Paused, UpdatedAt: time.Now(),
		}
	}
}

// LoadFromFile 从 JSON/TOML 之外的简单 JSON 文件恢复覆盖项（WebUI 持久化用）。
func (p *AdapterPolicy) LoadFromFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return decodePolicyJSON(data, p)
}

// SaveToFile 把覆盖项持久化为 JSON。
func (p *AdapterPolicy) SaveToFile(path string) error {
	p.mu.RLock()
	data, err := encodePolicyJSON(p.defaults, p.overrides)
	p.mu.RUnlock()
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func overrideKey(platform, itemID string) string {
	return lowerTrim(platform) + ":" + itemID
}

func normalizeChatType(chatType string) string {
	switch lowerTrim(chatType) {
	case "group":
		return "group"
	case "private":
		return "private"
	default:
		return "group"
	}
}
