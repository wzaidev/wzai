// Package contracts 定义跨子系统的最小接口，用于打破包循环依赖。
//
// 设计原则：只放"谁都需要、且不属于任何单一模块"的抽象；
// 具体实现分散在 services / chat / memory / plugin 等包中。
package contracts

import (
	"context"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// Session 是聊天会话的只读视图。
//
// 该结构会跨包边界传递（WebUI / 持久化 / 插件），因此字段带显式 JSON tag，
// 序列化结果不随 Go 字段重命名而变化。
type Session struct {
	SessionID    string    `json:"session_id"`
	Platform     string    `json:"platform"`
	AccountID    string    `json:"account_id"`
	Scope        string    `json:"scope"`
	UserID       string    `json:"user_id"`
	UserNickname string    `json:"user_nickname"`
	UserCardname string    `json:"user_cardname"`
	GroupID      string    `json:"group_id"`
	GroupName    string    `json:"group_name"`
	CreatedAt    time.Time `json:"created_at"`
	LastActiveAt time.Time `json:"last_active_at"`
	IsGroup      bool      `json:"is_group"`
}

// SessionResolver 解析或创建聊天会话。
type SessionResolver interface {
	// GetOrCreate 按平台/用户/群组解析会话；不存在时创建。
	GetOrCreate(ctx context.Context, platform, userID, groupID, accountID, scope string) (*Session, error)
	// Get 按 session_id 查找已存在会话。
	Get(sessionID string) (*Session, bool)
	// UpdateIdentity 在收到新消息时刷新昵称/群名等身份信息。
	UpdateIdentity(sessionID, userNickname, userCardname, groupName string)
}

// OutboundOptions 控制发送行为。
type OutboundOptions struct {
	ReplyTo           string  `json:"reply_to,omitempty"`
	SkipRateLimit     bool    `json:"skip_rate_limit,omitempty"`
	PlatformMessageID *string `json:"platform_message_id,omitempty"`
}

// Sender 负责把消息组件投递到对应平台。
type Sender interface {
	// Send 发送消息，返回平台侧消息 ID（若平台不返回则为内部 ID）。
	Send(ctx context.Context, sessionID string, components []datamodel.Component, opts OutboundOptions) (string, error)
}

// DeliveryKind 描述一次投递的结果类别（**投递确定性**）。
//
// 为什么要分这么细：投递失败后，「能不能再发一次」取决于**消息到底送没送到**，
// 而不是「错误看起来严不严重」。
//
//   - 瞬时错误（限流 / 5xx / 网络抖动）如果其实是**确定没送到**，重发是安全的；
//   - 但一个**超时**可能发生在「平台已经收下、只是回执没回来」之后 ——
//     这时重发会让用户收到**两条**同样的消息。
//
// 对应 Hermes 的口径（reference/hermes-agent-main/tools/bot_mode_dm.py:463-466
// 与 :609-613）：**确定未投递才允许重发；不确定就明确 "Do not resend"**。
type DeliveryKind string

// 投递结果类别常量。
const (
	// DeliverySent 表示投递成功。
	DeliverySent DeliveryKind = "sent"
	// DeliverySkipped 表示**没有尝试投递**（重复回复、会话已关闭、内容为空）。
	//
	// 它不是失败：什么都没发出去，也就没什么可重发的。
	DeliverySkipped DeliveryKind = "skipped"
	// DeliveryFailedDefinite 表示**确定没有送到**（失败发生在投递之前或明确被拒）。
	//
	// 这是唯一「重发安全」的失败类别。
	DeliveryFailedDefinite DeliveryKind = "failed_definite"
	// DeliveryFailedAmbiguous 表示**可能已经送到**（例如超时、回执丢失）。
	//
	// ⚠️ 禁止重发：重发可能让用户收到两条同样的消息。
	DeliveryFailedAmbiguous DeliveryKind = "failed_ambiguous"
)

// DeliveryOutcome 是结构化的投递结果。
//
// 它把「这次投递到底发生了什么」变成**可判定的信息**，而不是一个光秃秃的
// error —— 上层据此决定能不能重发（见 CanResend）。
//
// 两个字段是**正交**的，别混为一谈：
//
//   - Kind 回答「**送到了没有**」（投递确定性）；
//   - Retryable 回答「这个错误**本身**是不是瞬时的」（底层错误性质）。
//
// 例如超时：底层是瞬时错误（Retryable=true），但投递结果不确定
// （Kind=failed_ambiguous）⇒ 依然**不能**重发。
type DeliveryOutcome struct {
	// Kind 是投递结果类别。
	Kind DeliveryKind `json:"kind"`
	// Reason 是人类可读的原因说明（不含任何凭据）。
	Reason string `json:"reason,omitempty"`
	// Retryable 表示该失败属于**瞬时**错误（限流 / 超时 / 服务端错误 / 网络抖动）。
	//
	// 永久性失败（鉴权失效、请求非法、被取消）这里为 false。
	//
	// ⚠️ **部分投递例外**：只要已经有分段送达（Segments > 0），
	// 整条消息就**不能**重发（重发会重复已送达的那几段），
	// 投递层会把这里压成 false —— 即使底层错误本身是瞬时的。
	Retryable bool `json:"retryable"`
	// Segments 是**已经成功发出**的分段数。
	//
	// 分段投递（长消息拆成多段发）时，前几段可能已经送达、后一段失败 ——
	// 这时上层必须知道"到底发出去了几段"，否则重发会重复消息。
	Segments int `json:"segments,omitempty"`
	// Total 是这次投递的**总分段数**。
	Total int `json:"total,omitempty"`
	// SegmentRefs 是各段的**引用信息**（只含标识与长度，**没有正文**）。
	//
	// 为什么需要它：知道"发了几段"只够回答"能不能整条重发"，
	// 但**续传**（只重发剩下几段）需要知道**每段是什么** ——
	// 而正文**绝对不能**进这个结构：它会被 JSON 序列化、进日志、进回执库 ⇒ 泄正文。
	//
	// 所以这里只带**段的序号 / 标识 / 长度**；正文另存在投递层自己的暂存里
	//（见 internal/services/retry 的 SegmentStaging），用 ResumeToken 取。
	//
	// ⚠️ **兼容性**：新增字段，`omitempty` ⇒ 不填时序列化逐字不变 ✓。
	SegmentRefs []SegmentRef `json:"segment_refs,omitempty"`
	// ResumeToken 是取回分段正文的**钥匙**（一个不透明随机串）。
	//
	// 它是**暂存**的索引，不是凭据，也不含任何内容信息 ——
	// 拿到它只能去投递层的暂存里换正文（换不到就是过期/丢失 ⇒ 不可续传 ✓）。
	//
	// ⚠️ **兼容性**：新增字段，`omitempty` ⇒ 不填时序列化逐字不变 ✓。
	ResumeToken string `json:"resume_token,omitempty"`
}

// SegmentRef 是一段的**引用信息**（没有正文）。
//
// 刻意只带三样东西：序号、标识、长度。
// **正文永远不进这个结构** —— 它会被序列化/记录/落库。
type SegmentRef struct {
	// Index 是段的序号（从 0 开始）。
	Index int `json:"index"`
	// ID 是段的标识（用于去重与排障；不含正文）。
	ID string `json:"id,omitempty"`
	// Length 是这一段的**长度**（字节数）。
	Length int `json:"length"`
}

// CanResend 判断这次失败**是否可以安全地重发**。
//
// 规则（Hermes 口径）：**确定未投递**才允许重发。
//
//   - failed_definite + 瞬时错误 ⇒ 可以重发（限流 / 5xx / 网络抖动，确定没送到）；
//   - failed_definite + 永久错误 ⇒ 不重发（鉴权失效之类重试也没用，白费力气）；
//   - failed_ambiguous ⇒ **绝不重发**（可能已经送到了，重发会重复送达）；
//   - **已经有分段送达**（Segments > 0）⇒ **绝不重发**（整条重发会重复已送达的段）。
func (o DeliveryOutcome) CanResend() bool {
	return o.Kind == DeliveryFailedDefinite && o.Retryable && o.Segments == 0
}

// Failed 判断这次投递是否失败。
func (o DeliveryOutcome) Failed() bool {
	return o.Kind == DeliveryFailedDefinite || o.Kind == DeliveryFailedAmbiguous
}

// TotalSegments 返回这次投递的总段数。
//
// 优先用 Total；没填但有 SegmentRefs 时，用引用条数兜底。
func (o DeliveryOutcome) TotalSegments() int {
	if o.Total > 0 {
		return o.Total
	}
	return len(o.SegmentRefs)
}

// RemainingSegmentRefs 返回**还没发出去**的那些段的引用。
//
// 续传用它来决定"只重发剩下几段" —— 避免重复送达已发出去的那些段。
//
// 没有 SegmentRefs 时返回 nil（调用方据此判定"不可续传" ⇒ fail closed ✓）。
func (o DeliveryOutcome) RemainingSegmentRefs() []SegmentRef {
	if len(o.SegmentRefs) == 0 {
		return nil
	}
	if o.Segments <= 0 {
		return o.SegmentRefs
	}
	if o.Segments >= len(o.SegmentRefs) {
		return nil
	}
	return o.SegmentRefs[o.Segments:]
}

// CanResume 判断这次投递**是否可以续传**（只重发剩下的段）。
//
// 续传的条件比"整条重发"宽：
//   - 有 SegmentRefs（知道每段是什么）✓；
//   - 有 ResumeToken（能取回正文）✓；
//   - 还有没发出去的段（Segments < 总段数）✓。
//
// ⚠️ 这**不代表**"可以整条重发" —— 整条重发由 CanResend() 决定
// （部分投递 ⇒ 整条重发会重复已送达的段 ⇒ 禁止 ✓）。
func (o DeliveryOutcome) CanResume() bool {
	return o.ResumeToken != "" && len(o.RemainingSegmentRefs()) > 0
}

// MemoryRecord 是写入长期记忆的一条记录。
//
// 该结构会跨包边界传递（写入方 → 记忆内核 → 持久化），
// 因此字段带显式 JSON tag，保证序列化结果稳定。
type MemoryRecord struct {
	SessionID string         `json:"session_id"`
	Platform  string         `json:"platform"`
	UserID    string         `json:"user_id"`
	GroupID   string         `json:"group_id"`
	Content   string         `json:"content"`
	Role      string         `json:"role"`
	Timestamp time.Time      `json:"timestamp"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// MemoryHit 是检索命中的一条记忆。
type MemoryHit struct {
	ID        string         `json:"id"`
	Content   string         `json:"content"`
	Score     float64        `json:"score"`
	Source    string         `json:"source"`
	SessionID string         `json:"session_id"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	// Scope 是这条记忆的可见域（public/session/private）。
	//
	// 守嘴机制：召回时 agent 心里可以有 private 内容（知道 ≠ 失忆），
	// 但回复里不能直接引用。工具层据此决定是正常返回还是加标记。
	Scope string `json:"scope,omitempty"`
	// Quotable 表示这条内容在当前发言场合能否直接说出来。
	//
	// false = agent 知道，但必须用不泄露的方式回应（不能复述原文）。
	Quotable bool `json:"quotable"`
}

// MemoryStore 是长期记忆的读写接口。
type MemoryStore interface {
	Ingest(ctx context.Context, records []MemoryRecord) error
	Search(ctx context.Context, query string, limit int, opts map[string]any) ([]MemoryHit, error)
	Stats(ctx context.Context) (map[string]any, error)
}

// Tool 是可被 LLM 或 Planner 调用的能力。
type Tool interface {
	Name() string
	Description() string
	// Parameters 返回 JSON Schema。
	Parameters() map[string]any
	// Execute 执行工具；返回值会序列化后回传给模型。
	Execute(ctx context.Context, args map[string]any) (any, error)
}

// ToolRegistry 管理工具注册与查询。
type ToolRegistry interface {
	Register(tool Tool) error
	Unregister(name string)
	Get(name string) (Tool, bool)
	List() []Tool
}

// HookHandler 是插件 hook 的处理函数。
type HookHandler func(ctx context.Context, payload map[string]any) (map[string]any, error)

// HookBus 是插件 hook 的分发接口。
type HookBus interface {
	EmitHook(ctx context.Context, hookName string, payload map[string]any) (map[string]any, error)
}

// StatsSink 接收统计数据。
type StatsSink interface {
	RecordMessage(sessionID, chatName, chatType string, ts time.Time)
	RecordToolCall(toolName string, ts time.Time)
	RecordModelCall(requestType, module, provider, model string, usage UsageSnapshot, ts time.Time)
}

// UsageSnapshot 是一次模型调用的用量快照。
type UsageSnapshot struct {
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	Cost             float64 `json:"cost"`
	TimeCost         float64 `json:"time_cost"`
}
