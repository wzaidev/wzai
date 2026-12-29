// Package message 定义消息组件与 ChatSession 相关的共享数据模型。
//
// 对应 Python 版 src/common/data_models/message_component_data_model.py 与
// src/chat/message_receive/message.py 的关键结构。
package message

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// UserInfo 是消息发送者信息。
type UserInfo struct {
	UserID       string  `json:"user_id"`
	UserNickname string  `json:"user_nickname"`
	UserCardname *string `json:"user_cardname,omitempty"`
}

// GroupInfo 是群组信息。
type GroupInfo struct {
	GroupID   string `json:"group_id"`
	GroupName string `json:"group_name"`
}

// MessageInfo 汇总用户/群组/附加配置。
type MessageInfo struct {
	UserInfo         UserInfo       `json:"user_info"`
	GroupInfo        *GroupInfo     `json:"group_info,omitempty"`
	AdditionalConfig map[string]any `json:"additional_config,omitempty"`
}

// ReceiverInfo 是接收方信息（多数平台为空）。
type ReceiverInfo struct {
	UserID       string  `json:"user_id,omitempty"`
	UserNickname string  `json:"user_nickname,omitempty"`
	UserCardname *string `json:"user_cardname,omitempty"`
}

// SenderInfo 是发送方信息。
type SenderInfo struct {
	UserID       string  `json:"user_id,omitempty"`
	UserNickname string  `json:"user_nickname,omitempty"`
	UserCardname *string `json:"user_cardname,omitempty"`
	GroupID      string  `json:"group_id,omitempty"`
	GroupName    string  `json:"group_name,omitempty"`
}

// Component 是消息组件接口。
type Component interface {
	FormatName() string
	ToSeg() Seg
	ToPlainText() string
	Clone() Component
}

// Seg 是 maim_message 兼容消息段。
type Seg struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

// TextComponent 是文本组件。
type TextComponent struct {
	Text string `json:"text"`
}

// FormatName 返回组件名。
func (c *TextComponent) FormatName() string { return "text" }

// ToSeg 转换为消息段。
func (c *TextComponent) ToSeg() Seg { return Seg{Type: "text", Data: c.Text} }

// ToPlainText 返回纯文本形式。
func (c *TextComponent) ToPlainText() string { return c.Text }

// Clone 深拷贝组件。
func (c *TextComponent) Clone() Component { cp := *c; return &cp }

// AtComponent 是 @ 组件。
type AtComponent struct {
	TargetUserID       string  `json:"target_user_id"`
	TargetUserNickname *string `json:"target_user_nickname,omitempty"`
	TargetUserCardname *string `json:"target_user_cardname,omitempty"`
}

// FormatName 返回组件名。
func (c *AtComponent) FormatName() string { return "at" }

// ToSeg 转换为消息段。
func (c *AtComponent) ToSeg() Seg {
	return Seg{Type: "at", Data: map[string]any{"target_user_id": c.TargetUserID}}
}

// ToPlainText 返回纯文本形式。
func (c *AtComponent) ToPlainText() string {
	name := ""
	if c.TargetUserCardname != nil && *c.TargetUserCardname != "" {
		name = *c.TargetUserCardname
	} else if c.TargetUserNickname != nil && *c.TargetUserNickname != "" {
		name = *c.TargetUserNickname
	} else {
		name = c.TargetUserID
	}
	return "@" + name
}

// Clone 深拷贝组件。
func (c *AtComponent) Clone() Component { cp := *c; return &cp }

// LinkComponent 是链接组件。
type LinkComponent struct {
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
}

// FormatName 返回组件名。
func (c *LinkComponent) FormatName() string { return "link" }

// ToSeg 转换为消息段。
func (c *LinkComponent) ToSeg() Seg {
	return Seg{Type: "link", Data: map[string]any{"url": c.URL, "title": c.Title}}
}

// ToPlainText 返回纯文本形式。
func (c *LinkComponent) ToPlainText() string {
	if c.Title != "" {
		return fmt.Sprintf("[链接] %s %s", c.Title, c.URL)
	}
	return "[链接] " + c.URL
}

// Clone 深拷贝组件。
func (c *LinkComponent) Clone() Component { cp := *c; return &cp }

// ByteComponent 是带有二进制负载的组件基类行为。
type ByteComponent struct {
	Content    string `json:"content,omitempty"`
	BinaryHash string `json:"binary_hash"`
	BinaryData []byte `json:"-"`
}

// ImageComponent 是图片组件。
type ImageComponent struct {
	ByteComponent
}

// FormatName 返回组件名。
func (c *ImageComponent) FormatName() string { return "image" }

// ToSeg 转换为消息段。
func (c *ImageComponent) ToSeg() Seg {
	return Seg{Type: "image", Data: base64.StdEncoding.EncodeToString(c.BinaryData)}
}

// ToPlainText 返回纯文本形式。
func (c *ImageComponent) ToPlainText() string { return "[图片]" }

// Clone 深拷贝组件。
func (c *ImageComponent) Clone() Component {
	cp := *c
	cp.BinaryData = append([]byte(nil), c.BinaryData...)
	return &cp
}

// EmojiComponent 是表情组件。
type EmojiComponent struct {
	ByteComponent
}

// FormatName 返回组件名。
func (c *EmojiComponent) FormatName() string { return "emoji" }

// ToSeg 转换为消息段。
func (c *EmojiComponent) ToSeg() Seg {
	return Seg{Type: "emoji", Data: base64.StdEncoding.EncodeToString(c.BinaryData)}
}

// ToPlainText 返回纯文本形式。
func (c *EmojiComponent) ToPlainText() string { return "[表情]" }

// Clone 深拷贝组件。
func (c *EmojiComponent) Clone() Component {
	cp := *c
	cp.BinaryData = append([]byte(nil), c.BinaryData...)
	return &cp
}

// VoiceComponent 是语音组件。
type VoiceComponent struct {
	ByteComponent
}

// FormatName 返回组件名。
func (c *VoiceComponent) FormatName() string { return "voice" }

// ToSeg 转换为消息段。
func (c *VoiceComponent) ToSeg() Seg {
	return Seg{Type: "voice", Data: base64.StdEncoding.EncodeToString(c.BinaryData)}
}

// ToPlainText 返回纯文本形式。
func (c *VoiceComponent) ToPlainText() string {
	if c.Content != "" {
		return "[语音] " + c.Content
	}
	return "[语音]"
}

// Clone 深拷贝组件。
func (c *VoiceComponent) Clone() Component {
	cp := *c
	cp.BinaryData = append([]byte(nil), c.BinaryData...)
	return &cp
}

// FileComponent 是文件组件。
type FileComponent struct {
	Name       string `json:"name,omitempty"`
	Size       string `json:"size,omitempty"`
	URL        string `json:"url,omitempty"`
	FileID     string `json:"file_id,omitempty"`
	MimeType   string `json:"mime_type,omitempty"`
	Base64Data string `json:"base64,omitempty"`
	FileRef    string `json:"file_ref,omitempty"`
	Busid      int    `json:"busid,omitempty"`
}

// FormatName 返回组件名。
func (c *FileComponent) FormatName() string { return "file" }

// ToSeg 转换为消息段。
func (c *FileComponent) ToSeg() Seg { return Seg{Type: "file", Data: c.Payload()} }

// Payload 返回稳定的文件消息载荷。
func (c *FileComponent) Payload() map[string]any {
	out := map[string]any{}
	if c.FileRef != "" {
		out["file_ref"] = c.FileRef
	}
	if c.Busid != 0 {
		out["busid"] = c.Busid
	}
	if c.Name != "" {
		out["name"] = c.Name
	}
	if c.Size != "" {
		out["size"] = c.Size
	}
	if c.URL != "" {
		out["url"] = c.URL
	}
	if c.FileID != "" {
		out["file_id"] = c.FileID
	}
	if c.MimeType != "" {
		out["mime_type"] = c.MimeType
	}
	if c.Base64Data != "" {
		out["base64"] = c.Base64Data
	}
	return out
}

// ToPlainText 返回纯文本形式。
func (c *FileComponent) ToPlainText() string {
	parts := make([]string, 0, 3)
	if c.Name != "" {
		parts = append(parts, c.Name)
	}
	if c.Size != "" {
		parts = append(parts, "大小: "+c.Size)
	}
	if c.MimeType != "" {
		parts = append(parts, "类型: "+c.MimeType)
	}
	if c.FileRef != "" {
		parts = append(parts, "file_ref: "+c.FileRef)
	}
	if len(parts) == 0 {
		return "[文件]"
	}
	return "[文件] " + strings.Join(parts, " ")
}

// Clone 深拷贝组件。
func (c *FileComponent) Clone() Component { cp := *c; return &cp }

// ReplyComponent 是回复引用组件。
type ReplyComponent struct {
	TargetMessageID             string  `json:"target_message_id"`
	TargetMessageSenderID       string  `json:"target_message_sender_id,omitempty"`
	TargetMessageSenderNickname *string `json:"target_message_sender_nickname,omitempty"`
	TargetMessageSenderCardname *string `json:"target_message_sender_cardname,omitempty"`
	TargetMessageContent        *string `json:"target_message_content,omitempty"`
}

// FormatName 返回组件名。
func (c *ReplyComponent) FormatName() string { return "reply" }

// ToSeg 转换为消息段。
func (c *ReplyComponent) ToSeg() Seg {
	return Seg{Type: "reply", Data: map[string]any{"target_message_id": c.TargetMessageID}}
}

// ToPlainText 返回纯文本形式。
func (c *ReplyComponent) ToPlainText() string {
	if c.TargetMessageContent != nil && *c.TargetMessageContent != "" {
		return "[回复] " + *c.TargetMessageContent
	}
	return "[回复]"
}

// Clone 深拷贝组件。
func (c *ReplyComponent) Clone() Component { cp := *c; return &cp }

// ForwardNodeComponent 是合并转发节点。
type ForwardNodeComponent struct {
	ForwardComponents []Component `json:"forward_components"`
	Sender            *UserInfo   `json:"sender,omitempty"`
	Time              *time.Time  `json:"time,omitempty"`
}

// FormatName 返回组件名。
func (c *ForwardNodeComponent) FormatName() string { return "forward_node" }

// ToSeg 转换为消息段。
func (c *ForwardNodeComponent) ToSeg() Seg {
	segs := make([]Seg, 0, len(c.ForwardComponents))
	for _, comp := range c.ForwardComponents {
		segs = append(segs, comp.ToSeg())
	}
	return Seg{Type: "forward", Data: segs}
}

// ToPlainText 返回纯文本形式。
func (c *ForwardNodeComponent) ToPlainText() string {
	return fmt.Sprintf("[合并转发: %d 条]", len(c.ForwardComponents))
}

// Clone 深拷贝组件。
func (c *ForwardNodeComponent) Clone() Component {
	cp := &ForwardNodeComponent{Sender: c.Sender, Time: c.Time}
	cp.ForwardComponents = make([]Component, len(c.ForwardComponents))
	for i, comp := range c.ForwardComponents {
		cp.ForwardComponents[i] = comp.Clone()
	}
	return cp
}

// MessageSequence 是消息组件序列。
type MessageSequence struct {
	Components []Component `json:"components"`
}

// NewMessageSequence 创建空序列。
func NewMessageSequence() *MessageSequence { return &MessageSequence{Components: []Component{}} }

// Add 追加组件。
func (s *MessageSequence) Add(c Component) { s.Components = append(s.Components, c) }

// PlainText 拼接所有组件的纯文本。
func (s *MessageSequence) PlainText() string {
	parts := make([]string, 0, len(s.Components))
	for _, c := range s.Components {
		if text, ok := c.(*TextComponent); ok {
			parts = append(parts, text.Text)
			continue
		}
		if t := c.ToPlainText(); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " ")
}

// ModelOverride is a per-message model/provider override (group-scoped model).
type ModelOverride struct {
	Provider string
	BaseURL  string
	Model    string
	APIKey   string
}

// SessionMessage 是消息接收链路的会话消息。
type SessionMessage struct {
	MessageID          string
	Timestamp          time.Time
	ReceivedAt         *time.Time
	// AgentID is the control-plane agent this message belongs to (0 means the
	// legacy single-agent / no control-plane mode).
	AgentID            uint
	Platform           string
	AccountID          *string
	Scope              *string
	MessageInfo        MessageInfo
	IsMentioned        bool
	IsAt               bool
	IsEmoji            bool
	IsPicture          bool
	IsCommand          bool
	IsNotify           bool
	SessionID          string
	ReplyTo            *string
	ReplyFrequency     *float64
	ProcessedPlainText *string
	RawMessage         *MessageSequence
	PlatformMessageID  *string
	// CanonicalUserID is the wzai account key shared across IM platforms
	// bound to the same account (empty when the sender is unbound).
	CanonicalUserID string
	// ModelOverride carries a group-scoped model override for this message.
	ModelOverride *ModelOverride
	// Group-scoped prompt / memory overrides.
	GroupPersonality   string
	GroupReplyStyle    string
	GroupMemoryEnabled *bool
}

// CalculateSessionID 计算会话 ID，对应 SessionUtils.calculate_session_id。
func CalculateSessionID(platform string, userID, groupID, accountID, scope string) (string, error) {
	if userID == "" && groupID == "" {
		return "", fmt.Errorf("UserID 或 GroupID 必须提供一个")
	}
	route := make([]string, 0, 2)
	if accountID != "" {
		route = append(route, "account:"+accountID)
	}
	if scope != "" {
		route = append(route, "scope:"+scope)
	}
	var components []string
	if groupID != "" {
		components = append([]string{platform}, route...)
		components = append(components, groupID)
	} else {
		components = append([]string{platform}, route...)
		components = append(components, userID, "private")
	}
	sum := md5.Sum([]byte(strings.Join(components, "_")))
	return hex.EncodeToString(sum[:]), nil
}

// IsGroup 返回是否群消息。
func (m *SessionMessage) IsGroup() bool { return m.MessageInfo.GroupInfo != nil }

// DebugString 生成适合日志的消息摘要。
func (m *SessionMessage) DebugString() string {
	chatType := "private"
	var groupID string
	if m.MessageInfo.GroupInfo != nil {
		chatType = "group"
		groupID = m.MessageInfo.GroupInfo.GroupID
	}
	plain := "None"
	if m.ProcessedPlainText != nil {
		plain = truncate(*m.ProcessedPlainText, 120)
	}
	return fmt.Sprintf("SessionMessage(message_id=%q, platform=%q, chat_type=%q, group_id=%q, user_id=%q, user_nickname=%q, processed_plain_text=%q)",
		m.MessageID, m.Platform, chatType, groupID,
		m.MessageInfo.UserInfo.UserID, m.MessageInfo.UserInfo.UserNickname, plain)
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

// String 实现 fmt.Stringer。
func (m *SessionMessage) String() string { return m.DebugString() }
