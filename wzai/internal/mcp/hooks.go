// MCP 宿主回调声明。
//
// 对应 Python 版 src/mcp_module/hooks.py 的 MCPHostCallbacks。
package mcp

import (
	"context"
	"encoding/json"
)

// SamplingRequest 是服务端发起的采样请求（sampling/createMessage）。
type SamplingRequest struct {
	Messages         []json.RawMessage `json:"messages"`
	SystemPrompt     string            `json:"systemPrompt,omitempty"`
	MaxTokens        int               `json:"maxTokens"`
	Temperature      *float64          `json:"temperature,omitempty"`
	ModelPreferences map[string]any    `json:"modelPreferences,omitempty"`
	StopSequences    []string          `json:"stopSequences,omitempty"`
	Tools            map[string]any    `json:"tools,omitempty"`
	ToolChoice       string            `json:"toolChoice,omitempty"`
	Context          map[string]any    `json:"context,omitempty"`
	IncludeContext   string            `json:"includeContext,omitempty"`
}

// SamplingResponse 是宿主返回给服务端的采样结果
// （MCP CreateMessageResult：role + content 块 + model + stopReason）。
type SamplingResponse struct {
	Text       string `json:"-"`
	Data       string `json:"-"`
	MimeType   string `json:"-"`
	Role       string `json:"-"`
	Model      string `json:"-"`
	StopReason string `json:"-"`
}

// MarshalJSON 输出符合 MCP 规范的 CreateMessageResult 结构。
func (r SamplingResponse) MarshalJSON() ([]byte, error) {
	content := map[string]any{"type": "text"}
	if r.Text != "" || r.Data == "" {
		content["text"] = r.Text
	} else {
		content["type"] = "image"
		content["data"] = r.Data
		content["mimeType"] = r.MimeType
	}
	role := r.Role
	if role == "" {
		role = "assistant"
	}
	out := map[string]any{
		"role":    role,
		"content": content,
	}
	if r.Model != "" {
		out["model"] = r.Model
	}
	if r.StopReason != "" {
		out["stopReason"] = r.StopReason
	}
	return json.Marshal(out)
}

// ElicitationRequest 是服务端发起的表单/URL 征询请求。
type ElicitationRequest struct {
	Message         string         `json:"message"`
	RequestedSchema map[string]any `json:"requestedSchema,omitempty"`
	URL             string         `json:"url,omitempty"`
	Mode            string         `json:"mode,omitempty"`
}

// ElicitationResponse 是宿主返回的征询结果。
type ElicitationResponse struct {
	Action  string         `json:"action"` // accept | decline | cancel
	Content map[string]any `json:"content,omitempty"`
}

// HostCallbacks 是 MCP 宿主回调集合。
//
// 该对象用于向 Connection 注入宿主侧可选能力，
// 例如 Sampling、Elicitation、日志消费和自定义消息处理。
type HostCallbacks struct {
	// SamplingHandler 处理 sampling/createMessage。
	SamplingHandler func(ctx context.Context, req *SamplingRequest) (*SamplingResponse, error)
	// ElicitationHandler 处理 elicitation/create。
	ElicitationHandler func(ctx context.Context, req *ElicitationRequest) (*ElicitationResponse, error)
	// LoggingHandler 消费服务端 notifications/message 日志。
	LoggingHandler func(level, logger string, data json.RawMessage)
	// MessageHandler 消费其他服务端通知。
	MessageHandler func(method string, params json.RawMessage)
}
