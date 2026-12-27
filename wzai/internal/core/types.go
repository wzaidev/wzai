// Package core 定义 wzai Go 版的核心数据模型与事件总线。
//
// 对应 Python 版 src/core/types.py 与 src/common/data_models/*：
// 统一消息模型（MaiMessages / SessionMessage）、消息组件、事件类型与事件总线。
package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// ComponentType 是组件类型枚举。
type ComponentType string

// 组件类型常量。
const (
	ComponentAction  ComponentType = "action"
	ComponentCommand ComponentType = "command"
	ComponentTool    ComponentType = "tool"
)

// ActionActivationType 是动作激活类型。
type ActionActivationType string

// 动作激活类型常量。
const (
	ActivationNever   ActionActivationType = "never"
	ActivationAlways  ActionActivationType = "always"
	ActivationRandom  ActionActivationType = "random"
	ActivationKeyword ActionActivationType = "keyword"
)

// ComponentInfo 是组件的通用描述。
type ComponentInfo struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Enabled     bool          `json:"enabled"`
	PluginName  string        `json:"plugin_name,omitempty"`
	Type        ComponentType `json:"component_type"`
}

// ActionInfo 描述一个可被 Planner 选中的动作。
type ActionInfo struct {
	ComponentInfo
	ActionParameters            map[string]string    `json:"action_parameters,omitempty"`
	ActionRequire               []string             `json:"action_require,omitempty"`
	AssociatedTypes             []string             `json:"associated_types,omitempty"`
	ActivationType              ActionActivationType `json:"activation_type,omitempty"`
	RandomActivationProbability float64              `json:"random_activation_probability,omitempty"`
	ActivationKeywords          []string             `json:"activation_keywords,omitempty"`
	KeywordCaseSensitive        bool                 `json:"keyword_case_sensitive,omitempty"`
	ParallelAction              bool                 `json:"parallel_action,omitempty"`
}

// CommandInfo 描述一个命令组件。
type CommandInfo struct {
	ComponentInfo
	Permission string `json:"permission,omitempty"`
}

// ToolInfo 描述一个可被 LLM 调用的工具。
type ToolInfo struct {
	ComponentInfo
	ParametersSchema map[string]any `json:"parameters_schema,omitempty"`
}

// LLMDefinition 生成供 LLM 使用的规范化工具定义。
func (t ToolInfo) LLMDefinition() map[string]any {
	def := map[string]any{"name": t.Name, "description": t.Description}
	if t.ParametersSchema != nil {
		def["parameters_schema"] = t.ParametersSchema
	}
	return def
}

// ModifyFlag 记录消息被插件修改过的字段。
type ModifyFlag struct {
	MessageSegments      bool
	PlainText            bool
	LLMPrompt            bool
	LLMResponseContent   bool
	LLMResponseReasoning bool
}

// ToolCall 表示一次 LLM 工具调用。
type ToolCall struct {
	CallID       string         `json:"call_id"`
	FuncName     string         `json:"func_name"`
	Args         any            `json:"args,omitempty"`
	ExtraContent map[string]any `json:"extra_content,omitempty"`
}

// Seg 兼容 maim_message 的通用消息段。
type Seg struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

// TextSeg 构造文本消息段。
func TextSeg(text string) Seg { return Seg{Type: "text", Data: text} }

// MaiMessages 是事件系统使用的统一消息模型。
type MaiMessages struct {
	MessageSegments      []Seg          `json:"message_segments"`
	MessageBaseInfo      map[string]any `json:"message_base_info"`
	PlainText            string         `json:"plain_text"`
	RawMessage           *string        `json:"raw_message,omitempty"`
	IsGroupMessage       bool           `json:"is_group_message"`
	IsPrivateMessage     bool           `json:"is_private_message"`
	StreamID             *string        `json:"stream_id,omitempty"`
	LLMPrompt            *string        `json:"llm_prompt,omitempty"`
	LLMResponseContent   *string        `json:"llm_response_content,omitempty"`
	LLMResponseReasoning *string        `json:"llm_response_reasoning,omitempty"`
	LLMResponseModel     *string        `json:"llm_response_model,omitempty"`
	LLMResponseToolCall  []ToolCall     `json:"llm_response_tool_call,omitempty"`
	ActionUsage          []string       `json:"action_usage,omitempty"`
	AdditionalData       map[string]any `json:"additional_data,omitempty"`
	ModifyFlags          ModifyFlag     `json:"-"`
}

// NewMaiMessages 创建带初始化集合的消息对象。
func NewMaiMessages() *MaiMessages {
	return &MaiMessages{
		MessageSegments: []Seg{},
		MessageBaseInfo: map[string]any{},
		AdditionalData:  map[string]any{},
	}
}

// DeepCopy 深拷贝消息对象。
func (m *MaiMessages) DeepCopy() *MaiMessages {
	if m == nil {
		return nil
	}
	cp := *m
	cp.MessageSegments = append([]Seg(nil), m.MessageSegments...)
	cp.MessageBaseInfo = deepCopyMap(m.MessageBaseInfo)
	cp.AdditionalData = deepCopyMap(m.AdditionalData)
	cp.LLMResponseToolCall = append([]ToolCall(nil), m.LLMResponseToolCall...)
	cp.ActionUsage = append([]string(nil), m.ActionUsage...)
	return &cp
}

func deepCopyMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return deepCopyMap(val)
	case []any:
		cp := make([]any, len(val))
		for i, item := range val {
			cp[i] = deepCopyValue(item)
		}
		return cp
	case []Seg:
		return append([]Seg(nil), val...)
	default:
		return v
	}
}

// ApplyTransportUpdate 把 IPC 返回的消息字典回写到当前消息对象。
func (m *MaiMessages) ApplyTransportUpdate(modified map[string]any) *MaiMessages {
	updated := m.DeepCopy()
	if updated == nil {
		updated = NewMaiMessages()
	}
	for key, value := range modified {
		switch key {
		case "message_segments":
			if segs, ok := decodeSegments(value); ok {
				updated.MessageSegments = segs
				updated.ModifyFlags.MessageSegments = true
			}
		case "plain_text":
			if s, ok := value.(string); ok {
				updated.PlainText = s
				updated.ModifyFlags.PlainText = true
			}
		case "llm_prompt":
			if s, ok := value.(string); ok {
				updated.LLMPrompt = &s
				updated.ModifyFlags.LLMPrompt = true
			}
		case "llm_response_content":
			if s, ok := value.(string); ok {
				updated.LLMResponseContent = &s
				updated.ModifyFlags.LLMResponseContent = true
			}
		case "llm_response_reasoning":
			if s, ok := value.(string); ok {
				updated.LLMResponseReasoning = &s
				updated.ModifyFlags.LLMResponseReasoning = true
			}
		}
	}
	return updated
}

func decodeSegments(value any) ([]Seg, bool) {
	switch v := value.(type) {
	case []Seg:
		return v, true
	case []any:
		out := make([]Seg, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				typ, _ := m["type"].(string)
				if typ == "" {
					typ = "text"
				}
				out = append(out, Seg{Type: typ, Data: m["data"]})
			}
		}
		return out, true
	default:
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, false
		}
		var parsed []Seg
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, false
		}
		return parsed, true
	}
}

// ToTransportDict 转换为可经 IPC 传输的纯字典。
func (m *MaiMessages) ToTransportDict() map[string]any {
	if m == nil {
		return nil
	}
	return map[string]any{
		"message_segments":       m.MessageSegments,
		"message_base_info":      m.MessageBaseInfo,
		"plain_text":             m.PlainText,
		"raw_message":            m.RawMessage,
		"is_group_message":       m.IsGroupMessage,
		"is_private_message":     m.IsPrivateMessage,
		"stream_id":              m.StreamID,
		"llm_prompt":             m.LLMPrompt,
		"llm_response_content":   m.LLMResponseContent,
		"llm_response_reasoning": m.LLMResponseReasoning,
		"llm_response_model":     m.LLMResponseModel,
		"llm_response_tool_call": m.LLMResponseToolCall,
		"action_usage":           m.ActionUsage,
		"additional_data":        m.AdditionalData,
	}
}

// ModifyMessageSegments 修改消息段并标记。
func (m *MaiMessages) ModifyMessageSegments(segs []Seg) {
	m.MessageSegments = segs
	m.ModifyFlags.MessageSegments = true
}

// ModifyPlainText 修改纯文本并标记。
func (m *MaiMessages) ModifyPlainText(text string) {
	m.PlainText = text
	m.ModifyFlags.PlainText = true
}

// ModifyLLMPrompt 修改提示词并标记。
func (m *MaiMessages) ModifyLLMPrompt(prompt string) {
	m.LLMPrompt = &prompt
	m.ModifyFlags.LLMPrompt = true
}

// HashBytes 返回内容的 SHA256 十六进制摘要。
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// NowSeconds 返回当前 Unix 秒。
func NowSeconds() float64 { return float64(time.Now().UnixNano()) / 1e9 }
