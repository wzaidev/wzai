// Package context 移植 src/maisaka/context，负责 Maisaka 内部 LLM 上下文消息的
// 构造、裁剪、压缩、历史规范化与用量统计。
//
// 对应 Python 文件：
//   - messages.py：内部上下文消息抽象（Content/Reference/ToolResult/ModelOutput…）
//   - message_id_alias.py：模型可见的消息 ID 短别名
//   - message_adapter.py：文本与消息片段适配
//   - history.py：工具调用/结果配对清理与排序
//   - post_processor.py：轮次结束后的历史裁切
//   - compaction.py：较早对话压缩为滚动状态
//   - usage.py：请求上下文分段用量统计
//   - clear_context.py：/clear 指令与边界
//   - emoji_candidates.py / image_attachment.py / planner_messages.py
package context

import (
	"time"
)

// Role 是 LLM 消息角色。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// PartKind 是上下文内容块类型。
type PartKind string

const (
	PartText  PartKind = "text"
	PartImage PartKind = "image"
	PartAudio PartKind = "audio"
)

// Part 是上下文消息中的一个内容块。
type Part struct {
	Kind     PartKind `json:"kind"`
	Text     string   `json:"text,omitempty"`
	MimeType string   `json:"mime_type,omitempty"`
	Base64   string   `json:"base64,omitempty"`
	URL      string   `json:"url,omitempty"`
}

// TextPart 构造文本块。
func TextPart(text string) Part { return Part{Kind: PartText, Text: text} }

// ImagePart 构造内联图片块。
func ImagePart(mime, base64Data string) Part {
	return Part{Kind: PartImage, MimeType: mime, Base64: base64Data}
}

// ItemMeta 是上下文条目的元信息，对应 ContextItemMeta。
type ItemMeta struct {
	ItemID        string    `json:"item_id"`
	LogicalTurnID string    `json:"logical_turn_id,omitempty"`
	Timestamp     time.Time `json:"timestamp"`
}

// ToolCall 是一次工具调用。
type ToolCall struct {
	CallID   string         `json:"call_id"`
	FuncName string         `json:"func_name"`
	Args     map[string]any `json:"args,omitempty"`
}

// Item 是发给模型的一个统一上下文条目，对应 Python 的 ContextItem。
type Item struct {
	Meta     ItemMeta  `json:"meta"`
	Role     Role      `json:"role"`
	Parts    []Part    `json:"parts"`
	ToolCall *ToolCall `json:"tool_call,omitempty"` // assistant 工具调用
	CallID   string    `json:"call_id,omitempty"`   // tool 结果对应调用
	ToolName string    `json:"tool_name,omitempty"`
	Success  bool      `json:"success,omitempty"`
	Output   string    `json:"output,omitempty"` // tool 结果文本
}

// Text 返回条目中所有文本块的拼接。
func (i Item) Text() string {
	out := ""
	for _, p := range i.Parts {
		if p.Kind == PartText {
			out += p.Text
		}
	}
	return out
}

// HasImage 返回条目是否包含图片块。
func (i Item) HasImage() bool {
	for _, p := range i.Parts {
		if p.Kind == PartImage {
			return true
		}
	}
	return false
}

// SourceKind 是上下文消息来源类型。
type SourceKind string

const (
	SourceUser              SourceKind = "user"
	SourceGuidedReply       SourceKind = "guided_reply"
	SourceInternal          SourceKind = "internal"
	SourceToolResultMedia   SourceKind = "tool_result_media"
	SourceAssistant         SourceKind = "assistant"
	SourceContextCompaction SourceKind = "context_compaction"
)

// ReferenceType 是参考消息类型，对应 ReferenceMessageType。
type ReferenceType string

const (
	RefContextRestore ReferenceType = "context_restore"
	RefCustom         ReferenceType = "custom"
	RefJargon         ReferenceType = "jargon"
	RefMemory         ReferenceType = "memory"
	RefToolHint       ReferenceType = "tool_hint"
)

// Message 是 Maisaka 内部用于组织 LLM 上下文的统一消息接口，
// 对应 Python 的 LLMContextMessage 抽象基类。
type Message interface {
	// Timestamp 返回消息时间。
	Timestamp() time.Time
	// Role 返回 LLM 角色。
	Role() Role
	// ProcessedPlainText 返回可读纯文本。
	ProcessedPlainText() string
	// CountInContext 返回是否计入真实收发消息条数。
	CountInContext() bool
	// Source 返回消息来源。
	Source() string
	// ToItem 转换为统一 Context Item；无内容时返回 nil。
	ToItem(enableVisual bool) *Item
	// ConsumeOnce 消费一次生命周期，返回是否继续保留。
	ConsumeOnce() bool
	// ReceivedAt 返回真实入站接收时间（无则 nil）。
	ReceivedAt() *time.Time
}

// ContentMessage 以 user 角色传给模型的图文内容；不表示内容来自 IM。
// 对应 ContentContextMessage。
type ContentMessage struct {
	RawMessage    MessageSequence
	VisibleText   string
	TS            time.Time
	MessageID     string
	SourceKind    SourceKind
	ContextItemID string
}

// Timestamp 实现 Message。
func (m *ContentMessage) Timestamp() time.Time { return m.TS }

// Role 实现 Message。
func (m *ContentMessage) Role() Role { return RoleUser }

// ProcessedPlainText 实现 Message。
func (m *ContentMessage) ProcessedPlainText() string { return m.VisibleText }

// CountInContext 实现 Message。
func (m *ContentMessage) CountInContext() bool { return false }

// Source 实现 Message。
func (m *ContentMessage) Source() string { return string(m.SourceKind) }

// ReceivedAt 实现 Message。
func (m *ContentMessage) ReceivedAt() *time.Time { return nil }

// ConsumeOnce 实现 Message。
func (m *ContentMessage) ConsumeOnce() bool { return true }

// ToItem 实现 Message。
func (m *ContentMessage) ToItem(enableVisual bool) *Item {
	return buildItemFromSequence(RoleUser, m.RawMessage, m.ProcessedPlainText(), enableVisual, ItemMeta{
		ItemID:    m.ContextItemID,
		Timestamp: m.TS,
	})
}

// InternalMessage 是内部生成或插件插入的上下文，不占据真实 IM 消息位置。
type InternalMessage struct {
	ContentMessage
}

// ToolResultMediaMessage 是工具返回的媒体，显式关联所属调用。
type ToolResultMediaMessage struct {
	InternalMessage
	ToolCallID string
	SessionID  string
}

// SessionBackedMessage 是真实接收或发送的 IM 消息，必须保留原始消息与消息编号。
type SessionBackedMessage struct {
	ContentMessage
	Original *SessionMessageRef
}

// SessionMessageRef 是真实 SessionMessage 的只读投影，避免 context 包依赖 chat 包。
type SessionMessageRef struct {
	MessageID    string
	SessionID    string
	Platform     string
	UserID       string
	UserNickname string
	UserCardname string
	GroupID      string
	ReceivedAt   *time.Time
}

// CountInContext 实现 Message：真实 IM 消息各计一条。
func (m *SessionBackedMessage) CountInContext() bool { return true }

// ReceivedAt 实现 Message。
func (m *SessionBackedMessage) ReceivedAt() *time.Time {
	if m.Original == nil {
		return nil
	}
	return m.Original.ReceivedAt
}

// ReferenceMessage 是参考消息（记忆、黑话、工具提示等）。
type ReferenceMessage struct {
	Content       string
	TS            time.Time
	RefType       ReferenceType
	RemainingUses *int // nil 表示永久保留
	DisplayPrefix string
	ContextItemID string
	JargonEntries [][2]string
}

// Timestamp 实现 Message。
func (m *ReferenceMessage) Timestamp() time.Time { return m.TS }

// Role 实现 Message。
func (m *ReferenceMessage) Role() Role { return RoleUser }

// ProcessedPlainText 实现 Message。
func (m *ReferenceMessage) ProcessedPlainText() string {
	return trimJoinStrings(m.DisplayPrefix, m.Content)
}

// CountInContext 实现 Message。
func (m *ReferenceMessage) CountInContext() bool { return false }

// Source 实现 Message。
func (m *ReferenceMessage) Source() string { return string(m.RefType) }

// ReceivedAt 实现 Message。
func (m *ReferenceMessage) ReceivedAt() *time.Time { return nil }

// ConsumeOnce 实现 Message。
func (m *ReferenceMessage) ConsumeOnce() bool {
	if m.RemainingUses == nil {
		return true
	}
	*m.RemainingUses--
	return *m.RemainingUses > 0
}

// ToItem 实现 Message。
func (m *ReferenceMessage) ToItem(enableVisual bool) *Item {
	text := m.ProcessedPlainText()
	return &Item{
		Meta:  ItemMeta{ItemID: m.ContextItemID, Timestamp: m.TS},
		Role:  RoleUser,
		Parts: []Part{TextPart(text)},
	}
}

// ModelOutputMessage 是单个模型输出 Item 的 Maisaka 历史条目。
type ModelOutputMessage struct {
	Item       Item
	SourceKind SourceKind
}

// Timestamp 实现 Message。
func (m *ModelOutputMessage) Timestamp() time.Time { return m.Item.Meta.Timestamp }

// Role 实现 Message。
func (m *ModelOutputMessage) Role() Role { return m.Item.Role }

// ProcessedPlainText 实现 Message。
func (m *ModelOutputMessage) ProcessedPlainText() string { return m.Item.Text() }

// CountInContext 实现 Message。
func (m *ModelOutputMessage) CountInContext() bool { return false }

// Source 实现 Message。
func (m *ModelOutputMessage) Source() string { return string(m.SourceKind) }

// ReceivedAt 实现 Message。
func (m *ModelOutputMessage) ReceivedAt() *time.Time { return nil }

// ConsumeOnce 实现 Message。
func (m *ModelOutputMessage) ConsumeOnce() bool { return true }

// ToItem 实现 Message。
func (m *ModelOutputMessage) ToItem(enableVisual bool) *Item { return &m.Item }

// ToolCalls 返回该输出条目包含的工具调用。
func (m *ModelOutputMessage) ToolCalls() []ToolCall {
	if m.Item.ToolCall == nil {
		return nil
	}
	return []ToolCall{*m.Item.ToolCall}
}

// ToolResultMessage 是工具返回结果消息。
type ToolResultMessage struct {
	Content       string
	TS            time.Time
	ToolCallID    string
	LogicalTurnID string
	ToolName      string
	Success       bool
	Metadata      map[string]any
	ContextItemID string
}

// Timestamp 实现 Message。
func (m *ToolResultMessage) Timestamp() time.Time { return m.TS }

// Role 实现 Message。
func (m *ToolResultMessage) Role() Role { return RoleTool }

// ProcessedPlainText 实现 Message。
func (m *ToolResultMessage) ProcessedPlainText() string { return m.Content }

// CountInContext 实现 Message。
func (m *ToolResultMessage) CountInContext() bool { return false }

// Source 实现 Message。
func (m *ToolResultMessage) Source() string {
	if m.ToolName != "" {
		return m.ToolName
	}
	return "tool"
}

// ReceivedAt 实现 Message。
func (m *ToolResultMessage) ReceivedAt() *time.Time { return nil }

// ConsumeOnce 实现 Message。
func (m *ToolResultMessage) ConsumeOnce() bool { return true }

// ToItem 实现 Message。
func (m *ToolResultMessage) ToItem(enableVisual bool) *Item {
	return &Item{
		Meta: ItemMeta{
			ItemID:        m.ContextItemID,
			LogicalTurnID: m.LogicalTurnID,
			Timestamp:     m.TS,
		},
		Role:     RoleTool,
		CallID:   m.ToolCallID,
		ToolName: m.ToolName,
		Success:  m.Success,
		Output:   m.Content,
	}
}

// LogicalTurnID 返回模型输出/工具结果所属逻辑工具轮次。
func LogicalTurnID(m Message) string {
	switch v := m.(type) {
	case *ModelOutputMessage:
		return v.Item.Meta.LogicalTurnID
	case *ToolResultMessage:
		return v.LogicalTurnID
	default:
		return ""
	}
}

// BuildContextItemsFromHistoryEntry 将 Maisaka 历史条目转换为发给 LLM 的统一 Item。
func BuildContextItemsFromHistoryEntry(m Message, enableVisual bool) []Item {
	item := m.ToItem(enableVisual)
	if item == nil {
		return nil
	}
	return []Item{*item}
}
