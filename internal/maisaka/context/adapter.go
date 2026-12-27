package context

// 本文件移植 src/maisaka/context/message_adapter.py 与 messages.py 中
// 组件渲染为可见文本的部分。

import (
	"encoding/base64"
	"strings"
	"time"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

// MessageSequence 是消息组件序列的别名，复用 datamodel 的组件模型。
type MessageSequence struct {
	Components []message.Component
}

// NewMessageSequence 创建空序列。
func NewMessageSequence() *MessageSequence {
	return &MessageSequence{Components: []message.Component{}}
}

// Add 追加组件。
func (s *MessageSequence) Add(c message.Component) { s.Components = append(s.Components, c) }

// Clone 深拷贝序列。
func (s *MessageSequence) Clone() *MessageSequence {
	out := &MessageSequence{Components: make([]message.Component, len(s.Components))}
	for i, c := range s.Components {
		out.Components[i] = c.Clone()
	}
	return out
}

// BuildVisibleTextFromSequence 从消息片段序列提取可见文本。
//
// 对应 Python 的 build_visible_text_from_sequence。
func BuildVisibleTextFromSequence(seq *MessageSequence) string {
	if seq == nil {
		return ""
	}
	var parts []string
	pendingReplyBodyPrefix := false

	appendVisiblePart := func(text string) {
		if text == "" {
			return
		}
		if pendingReplyBodyPrefix {
			parts = append(parts, "\n[发言内容]"+text)
			pendingReplyBodyPrefix = false
			return
		}
		parts = append(parts, text)
	}

	for _, component := range seq.Components {
		switch c := component.(type) {
		case *message.TextComponent:
			match := matchSpeakerPrefix(c.Text)
			if match == nil {
				appendVisiblePart(c.Text)
				continue
			}
			var normalized []string
			if match.timestamp != "" {
				normalized = append(normalized, match.timestamp)
			}
			if match.messageID != "" {
				normalized = append(normalized, "[msg_id:"+ToDisplayMessageID(match.messageID)+"]")
			}
			normalized = append(normalized, "["+match.speaker+"]")
			normalized = append(normalized, match.content)
			appendVisiblePart(strings.Join(normalized, ""))
		case *message.EmojiComponent:
			appendVisiblePart(orDefault(strings.TrimSpace(c.Content), "[表情包]"))
		case *message.ImageComponent:
			appendVisiblePart(orDefault(strings.TrimSpace(c.Content), "[图片，识别中.....]"))
		case *message.VoiceComponent:
			appendVisiblePart(renderVoiceText(c))
		case *message.AtComponent:
			appendVisiblePart(renderAtText(c))
		case *message.ReplyComponent:
			target := strings.TrimSpace(c.TargetMessageID)
			if target != "" {
				parts = append(parts, "[引用消息]"+ToDisplayMessageID(target))
				pendingReplyBodyPrefix = true
			}
		case *message.FileComponent:
			appendVisiblePart(c.ToPlainText())
		}
	}
	return strings.Join(parts, "")
}

// FormatSpeakerContent 将可见文本格式化为带说话人前缀的样式。
//
// 对应 Python 的 format_speaker_content。
func FormatSpeakerContent(speakerName, content string, timestamp *time.Time, messageID string) string {
	timePrefix := ""
	if timestamp != nil {
		timePrefix = timestamp.Format("15:04:05")
	}
	messageIDPrefix := ""
	if messageID != "" {
		messageIDPrefix = "[msg_id:" + ToDisplayMessageID(messageID) + "]"
	}
	return timePrefix + messageIDPrefix + "[" + speakerName + "]" + content
}

// ParseSpeakerContent 解析形如 `[speaker]message` 的可见文本。
//
// 对应 Python 的 parse_speaker_content。返回 (speaker, content)。
func ParseSpeakerContent(content string) (string, string) {
	match := matchSpeakerPrefix(content)
	if match == nil {
		return "", content
	}
	return match.speaker, match.content
}

type speakerMatch struct {
	timestamp string
	messageID string
	speaker   string
	content   string
}

// matchSpeakerPrefix 解析 `^(?:(HH:MM:SS))?(?:\[msg_id:...\])?\[(speaker)\](content)`。
func matchSpeakerPrefix(text string) *speakerMatch {
	rest := text
	var timestamp string
	var messageID string

	// 可选时间戳 HH:MM:SS
	if len(rest) >= 8 && isDigit(rest[0]) && isDigit(rest[1]) && rest[2] == ':' &&
		isDigit(rest[3]) && isDigit(rest[4]) && rest[5] == ':' && isDigit(rest[6]) && isDigit(rest[7]) {
		timestamp = rest[:8]
		rest = rest[8:]
	}

	// 可选 [msg_id:...]
	if strings.HasPrefix(rest, "[msg_id:") {
		if idx := strings.IndexByte(rest, ']'); idx >= 0 {
			messageID = rest[len("[msg_id:"):idx]
			rest = rest[idx+1:]
		}
	}

	if !strings.HasPrefix(rest, "[") {
		return nil
	}
	idx := strings.IndexByte(rest, ']')
	if idx < 0 {
		return nil
	}
	speaker := rest[1:idx]
	content := rest[idx+1:]
	if speaker == "" {
		return nil
	}
	return &speakerMatch{timestamp: timestamp, messageID: messageID, speaker: speaker, content: content}
}

// renderAtText 将 AtComponent 渲染为文本。
func renderAtText(c *message.AtComponent) string {
	name := ""
	if c.TargetUserCardname != nil && *c.TargetUserCardname != "" {
		name = *c.TargetUserCardname
	} else if c.TargetUserNickname != nil && *c.TargetUserNickname != "" {
		name = *c.TargetUserNickname
	} else {
		name = c.TargetUserID
	}
	return strings.TrimSpace("@" + name)
}

// renderVoiceText 渲染语音组件文本。
func renderVoiceText(c *message.VoiceComponent) string {
	normalized := strings.TrimSpace(c.Content)
	if normalized != "" {
		return normalized
	}
	return "[语音消息]"
}

// BuildSessionMessageVisibleText 将真实会话消息转换为 Maisaka 可见文本。
//
// 对应 Python 的 build_session_message_visible_text。
func BuildSessionMessageVisibleText(msg *message.SessionMessage, source *MessageSequence, includeReplyComponents bool) string {
	normalized := source
	if normalized == nil && msg.RawMessage != nil {
		normalized = &MessageSequence{Components: msg.RawMessage.Components}
	}
	userInfo := msg.MessageInfo.UserInfo
	speakerName := userInfo.UserNickname
	if userInfo.UserCardname != nil && *userInfo.UserCardname != "" {
		speakerName = *userInfo.UserCardname
	}
	if speakerName == "" {
		speakerName = userInfo.UserID
	}
	visibleMessageID := ""
	if !msg.IsNotify {
		visibleMessageID = msg.MessageID
	}

	seq := NewMessageSequence()
	seq.Add(&message.TextComponent{Text: FormatSpeakerContent(speakerName, "", nil, visibleMessageID)})
	if normalized != nil {
		for _, component := range normalized.Clone().Components {
			if !includeReplyComponents {
				if _, isReply := component.(*message.ReplyComponent); isReply {
					continue
				}
			}
			seq.Add(component)
		}
	}
	return strings.TrimSpace(BuildVisibleTextFromSequence(seq))
}

// buildItemFromSequence 根据消息片段构造统一 Context Item。
//
// 对应 Python 的 _build_item_from_sequence。Go 版按纯文本/图片粗粒度处理。
func buildItemFromSequence(role Role, seq MessageSequence, fallbackText string, enableVisual bool, meta ItemMeta) *Item {
	item := &Item{Meta: meta, Role: role}
	hasContent := false
	for _, component := range seq.Components {
		switch c := component.(type) {
		case *message.TextComponent:
			if strings.TrimSpace(c.Text) != "" {
				item.Parts = append(item.Parts, TextPart(c.Text))
				hasContent = true
			}
		case *message.EmojiComponent:
			text := strings.TrimSpace(c.Content)
			if text == "" {
				text = "[表情包]"
			}
			item.Parts = append(item.Parts, TextPart(text))
			hasContent = true
		case *message.ImageComponent:
			if enableVisual && len(c.BinaryData) > 0 {
				item.Parts = append(item.Parts, ImagePart(guessMime(c.BinaryData), base64.StdEncoding.EncodeToString(c.BinaryData)))
				hasContent = true
				continue
			}
			text := strings.TrimSpace(c.Content)
			if text == "" {
				text = "[图片，识别中.....]"
			}
			item.Parts = append(item.Parts, TextPart(text))
			hasContent = true
		case *message.VoiceComponent:
			item.Parts = append(item.Parts, TextPart(renderVoiceText(c)))
			hasContent = true
		case *message.FileComponent:
			item.Parts = append(item.Parts, TextPart(c.ToPlainText()))
			hasContent = true
		case *message.AtComponent:
			item.Parts = append(item.Parts, TextPart(renderAtText(c)))
			hasContent = true
		}
	}
	if !hasContent && strings.TrimSpace(fallbackText) != "" {
		item.Parts = append(item.Parts, TextPart(fallbackText))
		hasContent = true
	}
	if !hasContent {
		return nil
	}
	return item
}

// guessMime 根据图片字节头猜测 MIME 类型。
func guessMime(data []byte) string {
	if len(data) >= 8 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "image/jpeg"
	}
	if len(data) >= 6 && string(data[:4]) == "GIF8" {
		return "image/gif"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return "image/png"
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }
