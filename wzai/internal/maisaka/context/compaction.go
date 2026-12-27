package context

// 本文件移植 src/maisaka/context/compaction.py。
//
// 将较早的对话压缩为常驻的滚动状态，近期原文继续保留。
// Go 版本只移植可测试的结构与渲染；实际的模型调用由 runtime 通过 llm.Manager 完成。

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// StateLabels 是滚动状态字段的展示标签。
var StateLabels = []struct {
	Key   string
	Label string
}{
	{"topics", "当前话题"},
	{"background", "关键背景"},
	{"progress", "进展与结论"},
	{"pending", "未完事项"},
	{"agreements", "对话约定"},
}

// ConversationState 是可直接接续对话的状态；字段缺失或格式错误时拒绝提交压缩。
//
// 对应 Python 的 ConversationState（pydantic 模型）。
type ConversationState struct {
	Topics     []string `json:"topics"`
	Background []string `json:"background"`
	Progress   []string `json:"progress"`
	Pending    []string `json:"pending"`
	Agreements []string `json:"agreements"`
}

// NewConversationState 创建空状态。
func NewConversationState() ConversationState {
	return ConversationState{
		Topics:     []string{},
		Background: []string{},
		Progress:   []string{},
		Pending:    []string{},
		Agreements: []string{},
	}
}

// CleanEntries 去空白、去重（保持首次出现顺序），对应 pydantic validator。
func CleanEntries(entries []string) []string {
	seen := make(map[string]struct{}, len(entries))
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		clean := strings.TrimSpace(entry)
		if clean == "" {
			continue
		}
		if _, exists := seen[clean]; exists {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

// Clean 清洗全部字段。
func (s *ConversationState) Clean() {
	s.Topics = CleanEntries(s.Topics)
	s.Background = CleanEntries(s.Background)
	s.Progress = CleanEntries(s.Progress)
	s.Pending = CleanEntries(s.Pending)
	s.Agreements = CleanEntries(s.Agreements)
}

// Render 渲染为可注入上下文的滚动状态文本，对应 Python 的 render。
func (s ConversationState) Render() string {
	values := map[string][]string{
		"topics":     s.Topics,
		"background": s.Background,
		"progress":   s.Progress,
		"pending":    s.Pending,
		"agreements": s.Agreements,
	}
	blocks := make([]string, 0, len(StateLabels))
	for _, entry := range StateLabels {
		items := values[entry.Key]
		if len(items) == 0 {
			continue
		}
		lines := make([]string, 0, len(items))
		for _, item := range items {
			lines = append(lines, "- "+item)
		}
		blocks = append(blocks, entry.Label+":\n"+strings.Join(lines, "\n"))
	}
	return strings.Join(blocks, "\n\n")
}

// Validate 解析并校验模型输出的 JSON 状态。
//
// 对应 pydantic 的 model_validate_json + extra="forbid"：拒绝未知字段与空结果。
func ValidateConversationState(raw string) (ConversationState, error) {
	trimmed := strings.TrimSpace(raw)
	// 剥离 markdown 代码围栏
	trimmed = stripCodeFence(trimmed)

	// 先校验没有未知字段
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return ConversationState{}, fmt.Errorf("状态摘要 JSON 解析失败: %w", err)
	}
	allowed := map[string]struct{}{"topics": {}, "background": {}, "progress": {}, "pending": {}, "agreements": {}}
	for key := range probe {
		if _, ok := allowed[key]; !ok {
			return ConversationState{}, fmt.Errorf("状态摘要包含未知字段: %s", key)
		}
	}

	state := NewConversationState()
	if err := json.Unmarshal([]byte(trimmed), &state); err != nil {
		return ConversationState{}, fmt.Errorf("状态摘要字段类型错误: %w", err)
	}
	state.Clean()
	if state.Render() == "" {
		return ConversationState{}, fmt.Errorf("状态摘要为空")
	}
	return state, nil
}

// ContextSummaryMessage 是常驻 Planner 的内部状态，不伪装成用户消息，
// 也不占近期消息条数。对应 ContextSummaryMessage。
type ContextSummaryMessage struct {
	ReferenceMessage
}

// NewContextSummaryMessage 创建上下文状态摘要消息。
func NewContextSummaryMessage(content string, ts time.Time) *ContextSummaryMessage {
	return &ContextSummaryMessage{
		ReferenceMessage: ReferenceMessage{
			Content:       content,
			TS:            ts,
			RefType:       RefCustom,
			RemainingUses: nil,
			DisplayPrefix: "【上下文状态摘要-内部参考】",
		},
	}
}

// Source 返回上下文压缩来源。
func (m *ContextSummaryMessage) Source() string { return string(SourceContextCompaction) }

// MessageTextForCompaction 将消息、工具参数和执行结果编码为资料，不重放工具调用或模型内部推理。
//
// 对应 Python 的 message_text_for_compaction。
func MessageTextForCompaction(msg Message) string {
	switch v := msg.(type) {
	case *ModelOutputMessage:
		if v.Item.Role == "reasoning" || v.Item.Role == "provider_activity" || v.Item.Role == "provider_opaque" {
			return ""
		}
		calls := v.ToolCalls()
		if len(calls) > 0 {
			lines := make([]string, 0, len(calls))
			for _, call := range calls {
				payload := map[string]any{
					"kind":    "tool_call",
					"call_id": call.CallID,
					"tool":    call.FuncName,
					"args":    call.Args,
				}
				b, err := json.Marshal(payload)
				if err != nil {
					continue
				}
				lines = append(lines, string(b))
			}
			return strings.Join(lines, "\n")
		}
		return v.ProcessedPlainText()
	case *ToolResultMessage:
		payload := map[string]any{
			"kind":    "tool_result",
			"call_id": v.ToolCallID,
			"tool":    v.ToolName,
			"success": v.Success,
			"content": v.Content,
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return ""
		}
		return string(b)
	case *SessionBackedMessage:
		speaker := ""
		sessionID := ""
		if v.Original != nil {
			speaker = v.Original.UserCardname
			if speaker == "" {
				speaker = v.Original.UserNickname
			}
			if speaker == "" {
				speaker = v.Original.UserID
			}
			sessionID = v.Original.SessionID
		}
		payload := map[string]any{
			"kind":       string(v.SourceKind),
			"message_id": v.MessageID,
			"session_id": sessionID,
			"speaker":    speaker,
			"time":       v.TS.Format(time.RFC3339),
			"content":    v.VisibleText,
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return ""
		}
		return string(b)
	default:
		payload := map[string]any{
			"kind":    msg.Source(),
			"role":    string(msg.Role()),
			"time":    msg.Timestamp().Format(time.RFC3339),
			"content": msg.ProcessedPlainText(),
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// stripCodeFence 剥离 markdown 代码围栏。
func stripCodeFence(s string) string {
	if !strings.HasPrefix(s, "```") {
		return s
	}
	s = strings.TrimPrefix(s, "```")
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[idx+1:]
	}
	if strings.HasSuffix(s, "```") {
		s = strings.TrimSuffix(s, "```")
	}
	return strings.TrimSpace(s)
}

// trimSpace 去掉首尾空白。
func trimSpace(s string) string { return strings.TrimSpace(s) }

// trimJoinStrings 拼接前缀与内容。
func trimJoinStrings(prefix, content string) string {
	prefix = strings.TrimSpace(prefix)
	content = strings.TrimSpace(content)
	if prefix == "" {
		return content
	}
	if content == "" {
		return prefix
	}
	return prefix + "\n" + content
}
