// Package memoryinject 移植 src/maisaka/memory，提供长期记忆的启发式注入。
//
// 对应 Python 文件：
//   - heuristic_injector.py：根据当前聊天流印象自然拉起长期记忆
//   - person_profile.py：人物画像注入
//   - image_injector.py：图片记忆注入
package memoryinject

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// HeuristicMemoryReferenceMarker 是启发式记忆参考消息的固定标记。
const HeuristicMemoryReferenceMarker = "【启发式记忆-内部参考】"

// RecallConfig 是启发式记忆召回的配置。
type RecallConfig struct {
	Enabled            bool
	WindowSize         int // 触发窗口大小（消息条数）
	CacheTTLSeconds    int // 缓存有效期
	MinIntervalSeconds int // 最小召回间隔
	MinNewMessages     int // 最小新增消息数
	MaxChars           int // 参考文本最大字符数
	Limit              int // 检索命中上限
	CrossChatEnabled   bool
}

// RecallState 是单个聊天流的启发式记忆运行时状态。
type RecallState struct {
	LastRecallAt     float64
	LastMessageCount int
	CachedReference  string
	CacheExpiresAt   float64
}

// CanTrigger 判断是否可以触发召回，对应 _can_trigger。
func CanTrigger(state RecallState, totalMessageCount int, now float64, cfg RecallConfig) bool {
	if state.LastMessageCount <= 0 {
		return true
	}
	if cfg.MinIntervalSeconds > 0 && now-state.LastRecallAt < float64(cfg.MinIntervalSeconds) {
		return false
	}
	return totalMessageCount-state.LastMessageCount >= cfg.MinNewMessages
}

// MessageSnapshot 是用于构造聊天印象的消息快照。
type MessageSnapshot struct {
	SenderName string
	Text       string
}

// FormatChatIdentity 构造聊天身份描述，对应 _format_chat_identity。
func FormatChatIdentity(chatType, displayName, platform, groupID, userID string) string {
	parts := []string{
		"chat_type: " + chatType,
		"display_name: " + displayName,
		"platform: " + platform,
	}
	if groupID != "" {
		parts = append(parts, "group_id: "+groupID)
	}
	if userID != "" {
		parts = append(parts, "user_id: "+userID)
	}
	return strings.Join(parts, "\n")
}

// FormatMessageWindow 构造消息窗口文本，对应 _format_message_window。
func FormatMessageWindow(messages []MessageSnapshot) string {
	lines := make([]string, 0, len(messages))
	for _, msg := range messages {
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		text = strings.ReplaceAll(text, "\r", " ")
		text = strings.ReplaceAll(text, "\n", " ")
		if len([]rune(text)) > 220 {
			text = string([]rune(text)[:220]) + "..."
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", msg.SenderName, text))
	}
	if len(lines) == 0 {
		return "no text messages available"
	}
	return strings.Join(lines, "\n")
}

// FormatReference 格式化检索命中为参考文本，对应 _format_reference。
func FormatReference(hits []string, maxChars int) string {
	if len(hits) == 0 {
		return ""
	}
	lines := []string{
		HeuristicMemoryReferenceMarker,
		"Internal long-term memory recalled from the current chat impression. Use it only as reasoning context; do not quote it verbatim to the user.",
		"",
	}
	for i, content := range hits {
		content = strings.TrimSpace(content)
		content = strings.ReplaceAll(content, "\r", " ")
		content = strings.ReplaceAll(content, "\n", " ")
		if content == "" {
			continue
		}
		if len([]rune(content)) > 180 {
			content = string([]rune(content)[:180]) + "..."
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, content))
	}
	reference := strings.TrimSpace(strings.Join(lines, "\n"))
	return truncateToMaxChars(reference, maxChars)
}

// truncateToMaxChars 把文本截到**不超过** maxChars 个字符。
//
// 注意：截断标记 "..." 也算在上限之内。
// 旧实现是"先切到 maxChars 再拼 ..."，结果比上限多 3 个字符——
// 于是"注入块不超过上限"这条保证实际上不成立。
func truncateToMaxChars(s string, maxChars int) string {
	if maxChars <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	if maxChars <= 3 {
		return string(runes[:maxChars])
	}
	return string(runes[:maxChars-3]) + "..."
}

// MemorySearcher 是记忆检索接口（由 runtime 注入，避免依赖 services）。
type MemorySearcher interface {
	Search(ctx context.Context, query string, limit int, opts map[string]any) ([]string, error)
}

// MemoryHit 是带"能不能说"标记的一条召回命中。
//
// 守嘴（两轴模型）：Quotable=false 表示 agent 心里知道这条内容，
// 但当前场合**不能**直接说出来——注入时必须放进受限区并附带禁止条款。
type MemoryHit struct {
	// Content 是命中正文。
	Content string
	// Quotable 表示当前场合能否直接说出来。
	Quotable bool
	// Score 是相关度分数（用于在超限时保留高分命中）。
	Score float64
}

// HitSearcher 是能返回带可引用标记的召回器的**可选扩展**。
//
// 实现了它的检索器会被 Injector 优先使用：这样注入块才能把
// "知道但不能说"的内容分区呈现（不失忆 + 不漏嘴）。
// 没实现时回退到 MemorySearcher（旧路径，命中一律视为可引用）。
type HitSearcher interface {
	SearchHits(ctx context.Context, query string, limit int, opts map[string]any) ([]MemoryHit, error)
}

// 分区标记（与 maisaka.FormatMemoryInjection 的措辞保持一致）。
const (
	// QuotableSectionHeader 是正常注入区的说明。
	QuotableSectionHeader = "以下是你记得的内容，可以用来理解上下文，但不要机械地原文复述："
	// RestrictedSectionHeader 是受限区的标题。
	RestrictedSectionHeader = "【以下内容你心里知道，但当前场合不能说出来】"
)

// restrictedRules 是受限区的禁止条款（群聊/私聊通用）。
const restrictedRules = "规则：\n" +
	"1. 这是别人私下告诉你的、或在别的私聊里说过的内容，绝不能复述具体内容；\n" +
	"2. 有人问起时不要说“我不知道”——你知道。应当自然地说“这个我们私下聊过”或把话题引开；\n" +
	"3. 不要暗示内容来自私聊、或提到“有人私下说过”这类泄密线索；\n" +
	"4. 只用它们来调整你的语气与判断（知道对方在意什么、什么不能碰）。\n"

// FormatPartitionedReference 把带可引用标记的命中格式化为注入块。
//
// 两轴模型的关键分区：
//   - Quotable=true  → 正常注入区；
//   - Quotable=false → 受限区（**保留原文**，因为 agent 必须真的知道，
//     否则会矢口否认显得失忆；但附带明确禁止复述的条款）。
//
// 两个硬上限：
//   - maxHits：命中条数上限。命中按传入顺序（相关度从高到低）保留，
//     **被丢弃的是最低分的那些**，不是随机的；
//   - maxChars：总字符数上限（截断标记也计入上限内）。
//
// maxHits ≤ 0 表示不限制条数；maxChars ≤ 0 表示不限制长度。
func FormatPartitionedReference(hits []MemoryHit, maxHits, maxChars int) string {
	if len(hits) == 0 {
		return ""
	}
	// 条数上限：保留相关度最高的前 N 条（输入顺序即相关度降序）。
	if maxHits > 0 && len(hits) > maxHits {
		hits = hits[:maxHits]
	}

	var quotable, restricted []string
	for _, hit := range hits {
		content := strings.TrimSpace(hit.Content)
		if content == "" {
			continue
		}
		content = strings.ReplaceAll(content, "\r", " ")
		content = strings.ReplaceAll(content, "\n", " ")
		if len([]rune(content)) > 180 {
			content = string([]rune(content)[:180]) + "..."
		}
		if hit.Quotable {
			quotable = append(quotable, "- "+content)
		} else {
			restricted = append(restricted, "- "+content)
		}
	}
	if len(quotable) == 0 && len(restricted) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString(HeuristicMemoryReferenceMarker + "\n")
	sb.WriteString("Internal long-term memory recalled from the current chat impression. Use it only as reasoning context; do not quote it verbatim to the user.\n\n")
	if len(quotable) > 0 {
		sb.WriteString(QuotableSectionHeader + "\n")
		sb.WriteString(strings.Join(quotable, "\n"))
	}
	if len(restricted) > 0 {
		if len(quotable) > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(RestrictedSectionHeader + "\n")
		sb.WriteString(restrictedRules)
		sb.WriteString(strings.Join(restricted, "\n"))
	}

	return truncateToMaxChars(strings.TrimSpace(sb.String()), maxChars)
}

// MemoryProvider 是注入器对记忆提供方（internal/memory/provider.Provider）
// 的最小视图：BuildInjection 优先走它的快路径（后台召回 + LRU 缓存），
// 未命中再回退到既有 MemorySearcher。定义成窄接口避免包循环依赖。
type MemoryProvider interface {
	// Prefetch 返回为下一轮准备的召回上下文（无则 ""）；必须快。
	Prefetch(ctx context.Context, query string, sessionID string) (string, error)
	// QueuePrefetch 在每轮结束后排队一次后台召回。
	QueuePrefetch(query string, sessionID string)
}

// ImpressionGenerator 生成聊天印象文本（由 runtime 通过 LLM 完成）。
type ImpressionGenerator func(ctx context.Context, chatIdentity, messageWindow string) (string, error)

// Injector 是启发式记忆注入器，对应 HeuristicMemoryInjector。
type Injector struct {
	cfg       RecallConfig
	states    map[string]*RecallState
	searcher  MemorySearcher
	generator ImpressionGenerator
	now       func() float64

	// providerMu 保护 provider 的后注入；nil 时走既有 MemorySearcher 路径。
	providerMu sync.RWMutex
	provider   MemoryProvider
}

// NewInjector 创建注入器。
func NewInjector(cfg RecallConfig, searcher MemorySearcher, generator ImpressionGenerator, nowFn func() float64) *Injector {
	if nowFn == nil {
		nowFn = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }
	}
	return &Injector{
		cfg:       cfg,
		states:    make(map[string]*RecallState),
		searcher:  searcher,
		generator: generator,
		now:       nowFn,
	}
}

// SetProvider 注入记忆提供方（internal/memory/provider.Provider）。
//
// 注入后 BuildInjection 优先走 provider.Prefetch 快路径：查询在上一轮
// 就已被 QueuePrefetch 排进后台、结果落在 LRU 缓存里，这里命中即返回；
// 未命中（返回空）时回退到既有 MemorySearcher 启发式路径。
func (inj *Injector) SetProvider(p MemoryProvider) {
	inj.providerMu.Lock()
	defer inj.providerMu.Unlock()
	inj.provider = p
}

// ProviderSnapshot 返回当前 provider（可能为 nil）。
func (inj *Injector) ProviderSnapshot() MemoryProvider {
	inj.providerMu.RLock()
	defer inj.providerMu.RUnlock()
	return inj.provider
}

// BuildInjection 构造给 Planner/Replyer 共享的一次性启发式记忆参考。
//
// 对应 Python 的 build_injection_message。返回空字符串表示不注入。
//
// 快路径优先：注入了 MemoryProvider 时先问 provider.Prefetch——它在
// 上一轮通过 QueuePrefetch 预热过缓存，命中即近乎瞬时返回；未命中
// 才回退到既有 MemorySearcher 启发式路径。
func (inj *Injector) BuildInjection(ctx context.Context, sessionID, chatType, displayName, platform, groupID, userID string, totalMessageCount int, messages []MessageSnapshot) string {
	if !inj.cfg.Enabled {
		return ""
	}
	if totalMessageCount < inj.cfg.WindowSize {
		return ""
	}

	state, ok := inj.states[sessionID]
	if !ok {
		state = &RecallState{}
		inj.states[sessionID] = state
	}
	now := inj.now()
	if state.CachedReference != "" && inj.cfg.CacheTTLSeconds > 0 && now < state.CacheExpiresAt {
		return state.CachedReference
	}
	if !CanTrigger(*state, totalMessageCount, now, inj.cfg) {
		return ""
	}

	// 快路径：provider 的后台召回缓存。
	if prov := inj.ProviderSnapshot(); prov != nil {
		query := buildQueryFromMessages(messages)
		if query != "" {
			if block, err := prov.Prefetch(ctx, query, sessionID); err == nil && block != "" {
				state.LastRecallAt = now
				state.LastMessageCount = totalMessageCount
				state.CachedReference = block
				if inj.cfg.CacheTTLSeconds > 0 {
					state.CacheExpiresAt = now + float64(inj.cfg.CacheTTLSeconds)
				}
				return block
			}
			// 未命中：为下一轮预热（后台召回），本轮继续走回退路径。
			prov.QueuePrefetch(query, sessionID)
		}
	}

	if inj.generator == nil || inj.searcher == nil {
		return ""
	}
	impression, err := inj.generator(ctx, FormatChatIdentity(chatType, displayName, platform, groupID, userID), FormatMessageWindow(messages))
	if err != nil || strings.TrimSpace(impression) == "" {
		return ""
	}

	searchOpts := map[string]any{
		"cross_chat": inj.cfg.CrossChatEnabled,
	}

	// 优先走带可引用标记的召回器：这样才能把"知道但不能说"的内容
	// 放进受限区（不失忆 + 不漏嘴）。检索器没实现 HitSearcher 时，
	// 回退到旧路径（命中一律视为可引用）。
	var reference string
	if hitSearcher, ok := inj.searcher.(HitSearcher); ok {
		hits, hitErr := hitSearcher.SearchHits(ctx, impression, inj.cfg.Limit, searchOpts)
		if hitErr != nil || len(hits) == 0 {
			return ""
		}
		reference = FormatPartitionedReference(hits, inj.cfg.Limit, inj.cfg.MaxChars)
	} else {
		hits, searchErr := inj.searcher.Search(ctx, impression, inj.cfg.Limit, searchOpts)
		if searchErr != nil || len(hits) == 0 {
			return ""
		}
		reference = FormatReference(hits, inj.cfg.MaxChars)
	}
	if reference == "" {
		return ""
	}

	state.LastRecallAt = now
	state.LastMessageCount = totalMessageCount
	state.CachedReference = reference
	if inj.cfg.CacheTTLSeconds > 0 {
		state.CacheExpiresAt = now + float64(inj.cfg.CacheTTLSeconds)
	}
	return reference
}

// ClearSessionReference 清理当前会话的本轮注入参考。
func (inj *Injector) ClearSessionReference(sessionID string) {
	state, ok := inj.states[sessionID]
	if !ok {
		return
	}
	state.CachedReference = ""
	state.CacheExpiresAt = 0
}

// buildQueryFromMessages 把最近几条消息拼接成召回查询词（provider 用）。
// 与既有启发式路径的印象生成不同：provider 快路径不做 LLM 印象生成，
// 直接取消息文本，保持 Prefetch 零阻塞。
func buildQueryFromMessages(messages []MessageSnapshot) string {
	var parts []string
	start := 0
	if len(messages) > 3 {
		start = len(messages) - 3
	}
	for _, msg := range messages[start:] {
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		text = strings.ReplaceAll(text, "\r", " ")
		text = strings.ReplaceAll(text, "\n", " ")
		parts = append(parts, text)
	}
	query := strings.Join(parts, " ")
	if runes := []rune(query); len(runes) > 200 {
		query = string(runes[:200])
	}
	return query
}
