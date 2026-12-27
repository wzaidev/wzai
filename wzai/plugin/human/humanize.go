package human

// 本文件把原 chat 插件独有的“拟人化/防刷屏”能力并入 human 插件。

import (
	"strings"
	"sync"
	"time"
)

// humanizeConfig 是拟人化相关配置。
type humanizeConfig struct {
	// Nicknames 是触发词（昵称/别名），文本包含即视为在叫机器人。
	Nicknames []string
	// BlacklistGroups 优先于白名单。
	BlacklistGroups []string
	// WhitelistGroups 非空时只有白名单群生效。
	WhitelistGroups []string
	// MaxTriggersPerWindow 是每用户在窗口内最多触发次数（<=0 关闭）。
	MaxTriggersPerWindow int
	// TriggerWindow 是限流窗口。
	TriggerWindow time.Duration
	// DedupWindow 内相同内容不重复触发（<=0 关闭）。
	DedupWindow time.Duration
	// GroupCooldown 是同一群两次回复的最小间隔（<=0 关闭）。
	GroupCooldown time.Duration
	// DynamicDelay 控制连续互动时的逐步延迟。
	DynamicDelay dynamicDelayConfig
	// PokeCooldown 是同一群戳一戳的最小间隔。
	PokeCooldown time.Duration
}

// dynamicDelayConfig 是动态延迟参数。
type dynamicDelayConfig struct {
	Enabled           bool
	InteractionWindow time.Duration
	BaseDelay         time.Duration
	MaxDelay          time.Duration
}

// defaultHumanizeConfig 返回默认值（对齐 chat 插件的保守默认）。
func defaultHumanizeConfig() humanizeConfig {
	return humanizeConfig{
		MaxTriggersPerWindow: 5,
		TriggerWindow:        60 * time.Second,
		DedupWindow:          30 * time.Second,
		GroupCooldown:        1 * time.Second,
		PokeCooldown:         10 * time.Minute,
		DynamicDelay: dynamicDelayConfig{
			Enabled:           true,
			InteractionWindow: 60 * time.Second,
			BaseDelay:         30 * time.Second,
			MaxDelay:          5 * time.Minute,
		},
	}
}

// humanize 是状态化的拟人化门控器。
type humanize struct {
	cfg humanizeConfig

	mu            sync.Mutex
	userTriggers  map[string][]time.Time
	userMessages  map[string]messageRecord
	groupLastSend map[string]time.Time
	interactions  map[string][]time.Time
	pokeLast      map[string]time.Time
}

// messageRecord 是最近一条内容（去重窗口用）。
type messageRecord struct {
	content string
	at      time.Time
}

// newHumanize 构造门控器。
func newHumanize(cfg humanizeConfig) *humanize {
	return &humanize{
		cfg:           cfg,
		userTriggers:  map[string][]time.Time{},
		userMessages:  map[string]messageRecord{},
		groupLastSend: map[string]time.Time{},
		interactions:  map[string][]time.Time{},
		pokeLast:      map[string]time.Time{},
	}
}

// shouldTrigger 判断这条消息是否在叫机器人。
//
// 规则（与 chat 插件一致）：
//  1. 平台已标记 IsToMe；
//  2. 私聊一律触发；
//  3. @ 列表包含机器人；
//  4. 文本包含任一昵称/别名。
func (h *humanize) shouldTrigger(isToMe, isPrivate bool, at []string, botID, text string) bool {
	if isToMe || isPrivate {
		return true
	}
	if botID != "" {
		for _, id := range at {
			if strings.TrimSpace(id) == botID {
				return true
			}
		}
	}
	lower := strings.ToLower(text)
	for _, n := range h.cfg.Nicknames {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(n)) {
			return true
		}
	}
	return false
}

// groupAllowed 应用群黑白名单（黑名单优先，白名单非空时取白名单）。
func (h *humanize) groupAllowed(groupID string) bool {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return true
	}
	for _, b := range h.cfg.BlacklistGroups {
		if strings.TrimSpace(b) == groupID {
			return false
		}
	}
	if len(h.cfg.WhitelistGroups) > 0 {
		for _, w := range h.cfg.WhitelistGroups {
			if strings.TrimSpace(w) == groupID {
				return true
			}
		}
		return false
	}
	return true
}

// allow 做限流 + 去重 + 群冷却判定。
//
// userKey 通常为 "adapter:userID"，groupID 为空表示私聊。
func (h *humanize) allow(userKey, groupID, text string) bool {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()

	// 群冷却：上一次回复后短时间内不再接话（避免连珠炮）。
	if groupID != "" && h.cfg.GroupCooldown > 0 {
		if last, ok := h.groupLastSend[groupID]; ok && now.Sub(last) < h.cfg.GroupCooldown {
			return false
		}
	}

	// 内容去重。
	if h.cfg.DedupWindow > 0 {
		if rec, ok := h.userMessages[userKey]; ok &&
			rec.content == text && now.Sub(rec.at) < h.cfg.DedupWindow {
			return false
		}
	}

	// 每用户窗口限流。
	if h.cfg.MaxTriggersPerWindow > 0 && h.cfg.TriggerWindow > 0 {
		window := h.cfg.TriggerWindow
		h.userTriggers[userKey] = recent(h.userTriggers[userKey], now, window)
		if len(h.userTriggers[userKey]) >= h.cfg.MaxTriggersPerWindow {
			return false
		}
	}
	return true
}

// record 记录一次成功的触发（限流窗口 + 去重 + 群冷却）。
func (h *humanize) record(userKey, groupID, text string) {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.userTriggers[userKey] = append(h.userTriggers[userKey], now)
	h.userMessages[userKey] = messageRecord{content: text, at: now}
	if groupID != "" {
		h.groupLastSend[groupID] = now
	}
	if h.cfg.DynamicDelay.Enabled && groupID != "" {
		window := h.cfg.DynamicDelay.InteractionWindow
		if window <= 0 {
			window = time.Minute
		}
		h.interactions[groupID] = recent(h.interactions[groupID], now, window)
	}
}

// recordInteraction 只记“群热度”（不消耗限流额度），用于动态延迟。
func (h *humanize) recordInteraction(groupID string) {
	if !h.cfg.DynamicDelay.Enabled || groupID == "" {
		return
	}
	now := time.Now()
	window := h.cfg.DynamicDelay.InteractionWindow
	if window <= 0 {
		window = time.Minute
	}
	h.mu.Lock()
	h.interactions[groupID] = recent(h.interactions[groupID], now, window)
	if len(h.interactions[groupID]) >= 1 {
		// 把当前时刻放进列表尾部（recent 已在过滤后保留历史）。
		h.interactions[groupID] = append(h.interactions[groupID], now)
	}
	h.mu.Unlock()
}

// delayFor 返回当前群应等待的开口延迟。
//
// 群越热闹（窗口内互动越多）延迟越长，上限 MaxDelay。
func (h *humanize) delayFor(groupID string) time.Duration {
	if !h.cfg.DynamicDelay.Enabled || groupID == "" {
		return 0
	}
	dd := h.cfg.DynamicDelay
	window := dd.InteractionWindow
	if window <= 0 {
		window = time.Minute
	}
	now := time.Now()
	h.mu.Lock()
	list := recent(h.interactions[groupID], now, window)
	h.interactions[groupID] = list
	n := len(list)
	h.mu.Unlock()

	if n <= 1 {
		return 0
	}
	delay := time.Duration(n-1) * dd.BaseDelay
	if delay > dd.MaxDelay && dd.MaxDelay > 0 {
		delay = dd.MaxDelay
	}
	return delay
}

// allowAfterDelay 延迟触发时再检查一次限流（延迟期间可能已被占满）。
func (h *humanize) allowAfterDelay(userKey, groupID, text string) bool {
	return h.allow(userKey, groupID, text)
}

// pokeAllowed 判断本群戳一戳是否在冷却内。
func (h *humanize) pokeAllowed(groupID string) bool {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return false
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if last, ok := h.pokeLast[groupID]; ok && now.Sub(last) < h.cfg.PokeCooldown {
		return false
	}
	h.pokeLast[groupID] = now
	return true
}

// recent 过滤掉窗口外的时间戳。
func recent(list []time.Time, now time.Time, window time.Duration) []time.Time {
	if window <= 0 {
		return nil
	}
	out := list[:0]
	for _, t := range list {
		if now.Sub(t) < window {
			out = append(out, t)
		}
	}
	return out
}
