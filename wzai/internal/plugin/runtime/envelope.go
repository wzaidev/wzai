package runtime

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// 协议常量，与 Python 版 protocol/envelope.py 一致。
const (
	// ProtocolVersion 是协议版本号。
	ProtocolVersion = "1.0.0"
	// MinSDKVersion 是建议的 SDK 版本下界（握手超出范围仅警告，不拒绝连接）。
	MinSDKVersion = "1.0.0"
	// MaxSDKVersion 是建议的 SDK 版本上界。
	MaxSDKVersion = "2.99.99"
)

// MessageType 是 RPC 消息类型。
type MessageType string

// 消息类型常量。
const (
	MessageRequest   MessageType = "request"
	MessageResponse  MessageType = "response"
	MessageBroadcast MessageType = "broadcast"
)

// ConfigReloadScope 是配置热重载范围。
type ConfigReloadScope string

// 配置热重载范围常量。
const (
	ConfigScopeSelf  ConfigReloadScope = "self"
	ConfigScopeBot   ConfigReloadScope = "bot"
	ConfigScopeModel ConfigReloadScope = "model"
)

// Envelope 是 Host ↔ Runner 之间所有 RPC 消息的统一信封。
// 对应 Python 版 protocol/envelope.py 的 Envelope 模型。
type Envelope struct {
	ProtocolVersion string         `json:"protocol_version"`
	RequestID       int64          `json:"request_id"`
	MessageType     MessageType    `json:"message_type"`
	Method          string         `json:"method"`
	PluginID        string         `json:"plugin_id"`
	TimestampMS     int64          `json:"timestamp_ms"`
	TimeoutMS       int            `json:"timeout_ms"`
	Payload         map[string]any `json:"payload"`
	Error           *ErrorDetail   `json:"error,omitempty"`
}

// NewEnvelope 构造带默认值的信封。
func NewEnvelope(requestID int64, msgType MessageType, method, pluginID string, payload map[string]any) *Envelope {
	if payload == nil {
		payload = map[string]any{}
	}
	return &Envelope{
		ProtocolVersion: ProtocolVersion,
		RequestID:       requestID,
		MessageType:     msgType,
		Method:          method,
		PluginID:        pluginID,
		TimestampMS:     time.Now().UnixMilli(),
		TimeoutMS:       30000,
		Payload:         payload,
	}
}

// IsRequest 判断信封是否为请求。
func (e *Envelope) IsRequest() bool { return e.MessageType == MessageRequest }

// IsResponse 判断信封是否为响应。
func (e *Envelope) IsResponse() bool { return e.MessageType == MessageResponse }

// IsBroadcast 判断信封是否为广播。
func (e *Envelope) IsBroadcast() bool { return e.MessageType == MessageBroadcast }

// MakeResponse 基于当前请求创建对应的响应信封。
func (e *Envelope) MakeResponse(payload map[string]any, errDetail *ErrorDetail) *Envelope {
	if payload == nil {
		payload = map[string]any{}
	}
	return &Envelope{
		ProtocolVersion: e.ProtocolVersion,
		RequestID:       e.RequestID,
		MessageType:     MessageResponse,
		Method:          e.Method,
		PluginID:        e.PluginID,
		TimestampMS:     time.Now().UnixMilli(),
		Payload:         payload,
		Error:           errDetail,
	}
}

// MakeErrorResponse 基于当前请求创建错误响应。
func (e *Envelope) MakeErrorResponse(code ErrorCode, message string, details map[string]any) *Envelope {
	return e.MakeResponse(nil, &ErrorDetail{Code: code, Message: message, Details: details})
}

// EncodeEnvelope 把信封编码为 JSON 负载。
func EncodeEnvelope(e *Envelope) ([]byte, error) {
	if e.ProtocolVersion == "" {
		e.ProtocolVersion = ProtocolVersion
	}
	data, err := json.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("编码信封失败: %w", err)
	}
	return data, nil
}

// DecodeEnvelope 把 JSON 负载解码为信封。
func DecodeEnvelope(data []byte) (*Envelope, error) {
	var e Envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, fmt.Errorf("解码信封失败: %w", err)
	}
	if e.MessageType == "" {
		return nil, fmt.Errorf("信封缺少 message_type")
	}
	if e.Payload == nil {
		e.Payload = map[string]any{}
	}
	return &e, nil
}

// RequestIDGenerator 是单调递增 int64 请求 ID 生成器。
// 对应 Python 版 RequestIdGenerator。
type RequestIDGenerator struct {
	mu      sync.Mutex
	counter int64
}

// NewRequestIDGenerator 创建从 start 开始的 ID 生成器（默认 1）。
func NewRequestIDGenerator(start int64) *RequestIDGenerator {
	if start < 1 {
		start = 1
	}
	return &RequestIDGenerator{counter: start}
}

// Next 返回下一个请求 ID。
func (g *RequestIDGenerator) Next() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	id := g.counter
	g.counter++
	return id
}
