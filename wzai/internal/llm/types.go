// Package llm 提供模型调用抽象层。
//
// 对应 Python 版 src/llm_models/*：
//   - 统一的 ChatClient 接口（OpenAI 兼容 / OpenAI Responses / Gemini）
//   - 内容块（文本、图片、工具调用、推理）
//   - 任务级负载均衡与重试
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Role 是对话角色。
type Role string

// 角色常量。
const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// PartKind 是内容块类型。
type PartKind string

// 内容块类型常量。
const (
	PartText       PartKind = "text"
	PartImage      PartKind = "image"
	PartAudio      PartKind = "audio"
	PartToolCall   PartKind = "tool_call"
	PartToolResult PartKind = "tool_result"
	PartReasoning  PartKind = "reasoning"
)

// Part 是消息中的一个内容块。
type Part struct {
	Kind PartKind `json:"kind"`
	Text string   `json:"text,omitempty"`
	// 图片/音频既支持 URL 也支持 base64 内联数据。
	URL      string `json:"url,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Base64   string `json:"base64,omitempty"`
	// 工具调用与结果字段。
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolName   string          `json:"tool_name,omitempty"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	// 工具结果内容。
	Result  string `json:"result,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
}

// TextPart 构造文本块。
func TextPart(text string) Part { return Part{Kind: PartText, Text: text} }

// ImageURLPart 构造 URL 图片块。
func ImageURLPart(url string) Part { return Part{Kind: PartImage, URL: url} }

// ImageBase64Part 构造内联图片块。
func ImageBase64Part(mime, data string) Part {
	return Part{Kind: PartImage, MimeType: mime, Base64: data}
}

// ContentMessage 是一条对话消息。
type ContentMessage struct {
	Role       Role   `json:"role"`
	Parts      []Part `json:"parts"`
	Name       string `json:"name,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// Text 返回消息中所有文本块的拼接。
func (m ContentMessage) Text() string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Kind == PartText {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// UserText 构造一条纯文本用户消息。
func UserText(text string) ContentMessage {
	return ContentMessage{Role: RoleUser, Parts: []Part{TextPart(text)}}
}

// SystemText 构造一条纯文本系统消息。
func SystemText(text string) ContentMessage {
	return ContentMessage{Role: RoleSystem, Parts: []Part{TextPart(text)}}
}

// AssistantText 构造一条纯文本助手消息。
func AssistantText(text string) ContentMessage {
	return ContentMessage{Role: RoleAssistant, Parts: []Part{TextPart(text)}}
}

// ToolOption 描述一个可调用的工具。
type ToolOption struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ResponseFormat 控制输出格式。
type ResponseFormat struct {
	Type       string         `json:"type"` // text | json_object | json_schema
	JSONSchema map[string]any `json:"json_schema,omitempty"`
}

// reqContext 取请求的调用上下文；nil 时回退到 Background。
//
// `http.NewRequestWithContext` 遇到 nil ctx 会 panic，
// 而 `ChatRequest.ReqCtx` 是由调用方注入的可选字段 ⇒ 必须在这里兜底 ✓。
func reqContext(req *ChatRequest) context.Context {
	if req == nil || req.ReqCtx == nil {
		return context.Background()
	}
	return req.ReqCtx
}

// ChatRequest 是一次模型调用请求。
type ChatRequest struct {
	// Model 是实际发送给提供方的模型标识（model_identifier）。
	// 为空时由 Manager.callModel 填充；客户端不会自行猜测。
	Model string
	// ReqCtx 是调用上下文（硬超时/取消从此传导到 HTTP 层）。
	// 由 Manager 内部注入，业务代码无需关心。
	//
	// ⚠️ 客户端**必须**把它接到 HTTP 请求上（`http.NewRequestWithContext`）——
	// 否则取消与硬超时只停在调度器这一层，在途请求照样跑完（= 用户按了停止，
	// 模型还在烧钱）。`reqContext` 是取它的安全入口（nil 时回退 Background）。
	ReqCtx         context.Context
	Messages       []ContentMessage
	Tools          []ToolOption
	ToolChoice     string // auto | none | required
	Temperature    *float64
	MaxTokens      *int
	ResponseFormat *ResponseFormat
	ExtraBody      map[string]any
	ForceStream    bool
	// OnDelta 是流式调用时的增量回调（正文增量、推理增量）。为 nil 时仅内部聚合。
	OnDelta func(contentDelta, reasoningDelta string)
	// onFirstDelta 是内部首 token 计时钩子（任意 choice delta 到达即视为首 token）。
	onFirstDelta func()
}

// ToolCall 是一次工具调用。
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Usage 是 token 用量。
type Usage struct {
	PromptTokens     int  `json:"prompt_tokens"`
	CompletionTokens int  `json:"completion_tokens"`
	TotalTokens      int  `json:"total_tokens"`
	CacheHitTokens   int  `json:"cache_hit_tokens,omitempty"`
	CacheMissTokens  int  `json:"cache_miss_tokens,omitempty"`
	CacheReported    bool `json:"cache_reported,omitempty"`
}

// ChatResponse 是一次模型调用结果。
type ChatResponse struct {
	Content      string
	Reasoning    string
	ToolCalls    []ToolCall
	Usage        Usage
	Model        string
	Provider     string
	FinishReason string
	ResponseID   string
	Latency      time.Duration
	Raw          json.RawMessage
}

// JSON 解析响应内容为 JSON 对象，自动剥离 markdown 代码围栏。
func (r *ChatResponse) JSON() (map[string]any, error) {
	text := strings.TrimSpace(r.Content)
	text = stripCodeFence(text)
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, fmt.Errorf("解析模型 JSON 输出失败: %w", err)
	}
	return out, nil
}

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

// Client 是模型客户端接口，全部实现均需支持调用与嵌入。
type Client interface {
	// Name 返回客户端类型名，例如 openai。
	Name() string
	// Chat 发起一次对话调用。
	Chat(req *ChatRequest) (*ChatResponse, error)
	// Embed 生成文本嵌入。
	Embed(texts []string) ([][]float32, error)
	// ListModels 探测提供方可用模型。
	ListModels() ([]string, error)
}

// ErrorKind 是模型调用错误分类。
type ErrorKind string

// 错误分类常量。
const (
	ErrRateLimit  ErrorKind = "rate_limit"
	ErrOverloaded ErrorKind = "overloaded"
	ErrTimeout    ErrorKind = "timeout"
	ErrAuth       ErrorKind = "auth"
	ErrBadRequest ErrorKind = "bad_request"
	ErrServer     ErrorKind = "server"
	ErrNetwork    ErrorKind = "network"
	ErrUnknown    ErrorKind = "unknown"
	// ErrCanceled 是「请求被取消」（运行期取消 / 硬超时 / 回合被打断）。
	//
	// ⚠️ 它**不是**网络故障 ⇒ **不可重试**：
	// ctx 都已经取消了，重试只会立刻再失败一次（还会把取消原因冲掉）✗。
	ErrCanceled ErrorKind = "canceled"
)

// Error 是带分类的模型调用错误。
type Error struct {
	Kind       ErrorKind
	Provider   string
	Model      string
	StatusCode int
	Message    string
	// RetryAfter 是服务端建议的重试等待时间（从 Retry-After 等响应头解析）。
	RetryAfter time.Duration
	Err        error
}

// Error 实现 error。
func (e *Error) Error() string {
	msg := e.Message
	if msg == "" && e.Err != nil {
		msg = e.Err.Error()
	}
	if e.Provider != "" {
		return fmt.Sprintf("[%s/%s] %s", e.Provider, e.Kind, msg)
	}
	return fmt.Sprintf("[%s] %s", e.Kind, msg)
}

// Unwrap 支持 errors.Is / errors.As。
func (e *Error) Unwrap() error { return e.Err }

// Retryable 判断该错误是否值得重试。
func (e *Error) Retryable() bool {
	switch e.Kind {
	case ErrRateLimit, ErrOverloaded, ErrTimeout, ErrServer, ErrNetwork:
		return true
	default:
		return false
	}
}
