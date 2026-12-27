// Package provider 移植 Hermes Agent 的 MemoryProvider 抽象：
// 可插拔记忆提供方接口 + 注册表 + 内置实现。
//
// 对应 Python 文件：
//   - agent/memory_provider.py：MemoryProvider ABC、RecallStatus 与设计规则
//     （provider 必须每次 load 给出新实例；一个实例只绑定一个 agent；
//     initialize 绑定全部资源；prefetch 必须快——后台召回 + 返回缓存）；
//   - plugins/memory/__init__.py：provider 发现与"按名激活、一次一个"；
//   - tools/async_delegation.py 头注释：结果只作为新回合出现，绝不在回合中途注入。
//
// 生命周期：initialize → system_prompt_block / prefetch / sync_turn 每轮
// → 工具分发 → shutdown（Close）。
package provider

import (
	"context"
	"regexp"
	"strings"

	"github.com/maibot/maibot/internal/llm"
)

// IndicatorGlyph 是召回指示符的默认符号，对应 INDICATOR_GLYPH。
const IndicatorGlyph = "🧠"

// Message 是一轮对话里的一条消息（OpenAI 风格的精简投影）。
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// InitOptions 是 Initialize 的参数，对应 MemoryProvider.initialize 的 kwargs。
//
// InstanceHome 是实例级存储根目录（profile 隔离）；AgentContext 取
// "primary" | "subagent" | "cron" | "flush"，非 primary 上下文应跳过写入。
type InitOptions struct {
	SessionID    string
	InstanceHome string
	Platform     string
	AgentContext string
	// IsGroupChat 标记该会话是否是多人群聊（守嘴机制）。
	// 群聊场合永远看不到 private 可见域的内容。
	IsGroupChat bool
	// UserID 是私聊会话里的对话对象（私聊场合可见域判定用）。
	UserID string
}

// RecallStatus 描述最近一次 Prefetch 注入了什么，供确定性的召回指示器使用。
// Count == 0 表示"注入了内容但没有离散条数"（如综合反思答案）。
type RecallStatus struct {
	ProviderLabel string
	Count         int
	Glyph         string
}

// Provider 是可插拔记忆提供方抽象，对应 Hermes 的 MemoryProvider ABC。
//
// 实现规则（移植自 ABC docstring）：
//   - 每次 load 必须给出新实例（Registry.Get 通过 Factory 构造）；
//   - 一个实例只绑定一个 agent/session（Registry.Bind 强制，重复绑定报错）；
//   - 全部存储/路径/客户端绑定都来自 Initialize 的参数，并保留在实例上；
//   - Prefetch 必须快：后台召回，返回缓存结果，绝不阻塞内核检索。
type Provider interface {
	// Name 返回短标识（如 "builtin"）。
	Name() string
	// IsAvailable 返回是否已配置且可用。只查配置/依赖，不发网络请求。
	IsAvailable() bool
	// Initialize 在 agent 启动时调用一次（建立连接、资源、后台线程）。
	Initialize(ctx context.Context, opts InitOptions) error
	// SystemPromptBlock 返回静态系统提示文本；返回 "" 表示跳过。
	// 召回内容走 Prefetch，绝不放进这里。
	SystemPromptBlock() string
	// Prefetch 返回为下一轮准备的召回上下文（无则 ""）。
	// 必须快：后台召回并返回缓存结果；sessionID 区分并发会话。
	Prefetch(ctx context.Context, query string, sessionID string) (string, error)
	// QueuePrefetch 在每轮结束后排队一次后台召回；Prefetch 下一轮消费它。
	QueuePrefetch(query string, sessionID string)
	// RecallStatus 返回最近一次 Prefetch 注入了什么（nil = 不显示指示器）。
	// 只反映最后一次 Prefetch，绝不返回更早的过期计数。
	RecallStatus() *RecallStatus
	// SyncTurn 持久化一轮完成的对话（非阻塞）。messages 是迄今为止的
	// OpenAI 风格消息列表，可供实现方选用。
	SyncTurn(ctx context.Context, user, assistant, sessionID string, messages []Message) error
	// ToolSchemas 返回本提供方暴露的工具定义（无则返回 nil）。
	ToolSchemas() []llm.ToolOption
	// HandleToolCall 处理本提供方的一个工具调用，返回可序列化结果。
	HandleToolCall(ctx context.Context, name string, args map[string]any) (any, error)
	// Close 优雅关停：清空队列、关闭连接。
	Close(ctx context.Context) error
}

// trivialPromptRe 对应 TRIVIAL_PROMPT_RE：无语义信号的纯应答/问候。
// 锚定匹配且只允许尾随空白/标点，因此 "k8s"/"yolo"/"note" 不会命中，
// 而 "hi!"/"thanks :)"/"done???" 会命中。
var trivialPromptRe = regexp.MustCompile(
	`(?i)^(yes|no|ok|okay|sure|thanks|thank you|y|n|yep|nope|yeah|nah|` +
		`hi|hey|hello|yo|sup|` +
		`continue|go ahead|do it|proceed|got it|cool|nice|great|done|next|lgtm|k)` +
		`[\s!?.:;,"'~` + "`" + `\x{2018}\x{2019}\x{201c}\x{201d}\x{2014}\x{2013}\x{2026}()\[\]{}<>*&^%$#@!+=\x{00a0}]*$`)

// IsTrivialPrompt 判断是否为无召回价值的输入（空文本、斜杠命令、纯问候/应答）。
// 跳过这类输入的召回可以省一次往返，也避免陈旧上下文带偏一句话回复。
func IsTrivialPrompt(text string) bool {
	s := strings.TrimSpace(text)
	if s == "" || strings.HasPrefix(s, "/") {
		return true
	}
	return trivialPromptRe.MatchString(s)
}
