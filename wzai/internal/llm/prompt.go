package llm

import (
	"encoding/json"
	"fmt"
	"strings"
)

// PromptBuilder 拼接对话消息，屏蔽不同提供方的差异。
type PromptBuilder struct {
	messages []ContentMessage
}

// NewPromptBuilder 创建空构造器。
func NewPromptBuilder() *PromptBuilder { return &PromptBuilder{} }

// System 追加系统消息。
func (b *PromptBuilder) System(text string) *PromptBuilder {
	if strings.TrimSpace(text) != "" {
		b.messages = append(b.messages, SystemText(text))
	}
	return b
}

// User 追加用户文本消息。
func (b *PromptBuilder) User(text string) *PromptBuilder {
	b.messages = append(b.messages, UserText(text))
	return b
}

// Assistant 追加助手文本消息。
func (b *PromptBuilder) Assistant(text string) *PromptBuilder {
	b.messages = append(b.messages, AssistantText(text))
	return b
}

// Message 追加任意消息。
func (b *PromptBuilder) Message(msg ContentMessage) *PromptBuilder {
	b.messages = append(b.messages, msg)
	return b
}

// Messages 返回已拼接消息的副本。
func (b *PromptBuilder) Messages() []ContentMessage {
	return append([]ContentMessage(nil), b.messages...)
}

// Build 生成调用请求。
func (b *PromptBuilder) Build() *ChatRequest {
	return &ChatRequest{Messages: b.Messages()}
}

// DecodeToolArgs 解析工具调用参数，容错处理常见格式问题。
func DecodeToolArgs(raw json.RawMessage) (map[string]any, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return map[string]any{}, nil
	}
	text = stripCodeFence(text)

	// 常见问题：参数被双重编码为字符串。
	if strings.HasPrefix(text, "\"") {
		var inner string
		if err := json.Unmarshal([]byte(text), &inner); err == nil {
			text = inner
		}
	}

	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err == nil {
		return out, nil
	}
	// 尝试修复尾随逗号与单引号。
	fixed := repairJSON(text)
	if err := json.Unmarshal([]byte(fixed), &out); err == nil {
		return out, nil
	}
	return nil, fmt.Errorf("解析工具调用参数失败: %s", truncateText(text, 200))
}

func repairJSON(s string) string {
	s = strings.ReplaceAll(s, ",\n}", "\n}")
	s = strings.ReplaceAll(s, ",\r\n}", "\r\n}")
	s = strings.ReplaceAll(s, ",}", "}")
	s = strings.ReplaceAll(s, ",]", "]")
	return s
}

func truncateText(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
