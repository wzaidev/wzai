// 本文件对应 Python 版 src/agent/messaging.py 的消息适配部分。
//
// Python 版把 ACP 的 session/update 内容转换成 ContextItem（文本/图片/
// 工具活动）；Go 版用内部 UpdateEvent 承接原始字段，再映射到
// internal/common/datamodel 的消息组件（TextComponent / ImageComponent）。

package agent

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

// 会话更新的类型，对应 ACP sessionUpdate 字段。
const (
	UpdateAgentMessageChunk = "agent_message_chunk"
	UpdateAgentThoughtChunk = "agent_thought_chunk"
	UpdateToolCall          = "tool_call"
	UpdateToolCallUpdate    = "tool_call_update"
	UpdatePlan              = "plan"
)

// UpdateEvent 是 session/update 的结构化视图。
type UpdateEvent struct {
	SessionID   string         `json:"session_id"`
	Kind        string         `json:"kind"`
	ContentType string         `json:"content_type,omitempty"`
	Text        string         `json:"text,omitempty"`
	MimeType    string         `json:"mime_type,omitempty"`
	Data        string         `json:"data,omitempty"`
	ToolCallID  string         `json:"tool_call_id,omitempty"`
	Title       string         `json:"title,omitempty"`
	Status      string         `json:"status,omitempty"`
	MessageID   string         `json:"message_id,omitempty"`
	Raw         map[string]any `json:"raw,omitempty"`
}

// ParseUpdate 解析 session/update 通知参数。
//
// 参数形如：
//
//	{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk",
//	 "content":{"type":"text","text":"..."}}}
func ParseUpdate(params json.RawMessage) (*UpdateEvent, error) {
	if len(params) == 0 {
		return nil, fmt.Errorf("session/update 缺少 params")
	}
	var payload struct {
		SessionID string         `json:"sessionId"`
		Update    map[string]any `json:"update"`
	}
	if err := json.Unmarshal(params, &payload); err != nil {
		return nil, fmt.Errorf("解析 session/update 失败: %w", err)
	}
	if payload.Update == nil {
		return nil, fmt.Errorf("session/update 缺少 update 字段")
	}
	event := &UpdateEvent{
		SessionID: payload.SessionID,
		Kind:      stringValue(payload.Update["sessionUpdate"]),
		Raw:       payload.Update,
	}
	event.MessageID = stringValue(payload.Update["messageId"])
	event.ToolCallID = stringValue(payload.Update["toolCallId"])
	event.Title = stringValue(payload.Update["title"])
	event.Status = stringValue(payload.Update["status"])
	if content, ok := payload.Update["content"].(map[string]any); ok {
		event.ContentType = stringValue(content["type"])
		event.Text = stringValue(content["text"])
		event.MimeType = stringValue(content["mimeType"])
		event.Data = stringValue(content["data"])
		// 部分 ACP 实现把工具标题/状态放在 content 内，做兼容回退。
		if event.Title == "" {
			event.Title = stringValue(content["title"])
		}
		if event.Status == "" {
			event.Status = stringValue(content["status"])
		}
		if event.ToolCallID == "" {
			event.ToolCallID = stringValue(content["toolCallId"])
		}
	}
	if event.Title == "" && event.ToolCallID != "" {
		event.Title = event.ToolCallID
	}
	return event, nil
}

// Components 把更新内容转换成共享消息组件。
//
// 文本片段保留原文（Python 版注释强调：流式片段不能做归一化，否则会吞掉
// 片段之间的空格和换行）；图片解码 base64 后保存原始字节。
func (e *UpdateEvent) Components() []message.Component {
	if e == nil {
		return nil
	}
	switch e.Kind {
	case UpdateAgentMessageChunk, UpdateAgentThoughtChunk:
		switch e.ContentType {
		case "text":
			if e.Text == "" {
				return nil
			}
			return []message.Component{&message.TextComponent{Text: e.Text}}
		case "image":
			data, err := base64.StdEncoding.DecodeString(e.Data)
			if err != nil {
				return nil
			}
			return []message.Component{&message.ImageComponent{ByteComponent: message.ByteComponent{
				BinaryHash: message.HashBytes(data),
				BinaryData: data,
				Content:    "[图片]",
			}}}
		}
	}
	return nil
}

// SessionMessage 把一次更新映射为 datamodel.SessionMessage。
//
// Agent 输出没有真实平台账号，因此使用固定的 agent 平台标识；
// RawMessage 中保留文本/图片组件，便于后续统一渲染。
func (e *UpdateEvent) SessionMessage(sessionID string) *message.SessionMessage {
	components := e.Components()
	plain := ""
	for _, component := range components {
		plain += component.ToPlainText()
	}
	now := time.Now()
	msg := &message.SessionMessage{
		MessageID:  e.MessageID,
		Timestamp:  now,
		Platform:   "agent",
		SessionID:  sessionID,
		RawMessage: &message.MessageSequence{Components: components},
		MessageInfo: message.MessageInfo{
			UserInfo: message.UserInfo{UserID: "agent", UserNickname: "Agent"},
		},
	}
	if plain != "" {
		msg.ProcessedPlainText = &plain
	}
	for _, component := range components {
		if _, ok := component.(*message.ImageComponent); ok {
			msg.IsPicture = true
		}
	}
	return msg
}

// PromptPartsFromComponents 把共享消息组件转换为 ACP prompt 内容块。
//
// imagesSupported 为 false 时遇到图片会直接报错，与 Python 版
// “ACP 当前模型路由未声明图片输入能力”行为一致。
func PromptPartsFromComponents(components []message.Component, imagesSupported bool) ([]PromptPart, error) {
	parts := make([]PromptPart, 0, len(components))
	for _, component := range components {
		switch c := component.(type) {
		case *message.TextComponent:
			parts = append(parts, TextPromptPart(c.Text))
		case *message.ImageComponent:
			if !imagesSupported {
				return nil, fmt.Errorf("ACP 当前模型路由未声明图片输入能力")
			}
			mime := DetectImageMIME(c.BinaryData)
			parts = append(parts, ImagePromptPart(mime, base64.StdEncoding.EncodeToString(c.BinaryData)))
		}
	}
	return parts, nil
}

// SessionMessageFromPrompt 构造一条待发送的 SessionMessage，供 Agent 侧工具使用。
func SessionMessageFromPrompt(sessionID, text string, images []*message.ImageComponent) *message.SessionMessage {
	components := make([]message.Component, 0, len(images)+1)
	if text != "" {
		components = append(components, &message.TextComponent{Text: text})
	}
	for _, image := range images {
		if image != nil {
			components = append(components, image)
		}
	}
	plain := strings.TrimSpace(text)
	now := time.Now()
	msg := &message.SessionMessage{
		Timestamp:  now,
		Platform:   "agent",
		SessionID:  sessionID,
		RawMessage: &message.MessageSequence{Components: components},
	}
	if plain != "" {
		msg.ProcessedPlainText = &plain
	}
	if len(images) > 0 {
		msg.IsPicture = true
	}
	return msg
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}
