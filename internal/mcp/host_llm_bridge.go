// MCP Sampling 到宿主大模型的桥接。
//
// 对应 Python 版 src/mcp_module/host_llm_bridge.py：
//   - 把 MCP sampling/createMessage 请求转换为 llm.ChatRequest；
//   - 使用配置的任务名（默认 planner）选择模型；
//   - 把模型返回内容转换为 MCP CreateMessageResult。
//
// Go 版不复制 Python 的完整 ContextItem 组装逻辑（那是 maisaka 侧的工作），
// 而是直接映射 role/text/tool_use/tool_result 内容块，行为等价于
// Python 版 _build_user_messages / _build_assistant_items 的简化路径。
package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// SamplingBridge 把宿主大模型能力注入 HostCallbacks。
type SamplingBridge struct {
	// Manager 是宿主模型管理器（可为 nil，此时 sampling 不启用）。
	Manager *llm.Manager
	// SamplingTaskName 是采样请求使用的任务名。
	SamplingTaskName string

	// MaxTokensLimit 是单次采样允许的最大 token 数（<=0 时用 DefaultSamplingMaxTokens）。
	//
	// 服务端给的 MaxTokens 会被夹到这个上限内：采样是宿主花钱的通道，
	// 不能让第三方服务器指定单次调用的 token 预算。
	MaxTokensLimit int

	// Limiter 是采样限流器（nil 时用默认配额：每分钟 10 次）。
	Limiter *SamplingLimiter

	// mu 保护 limiterInst 的惰性初始化。
	mu sync.Mutex
	// limiterInst 是实际生效的限流器。
	limiterInst *SamplingLimiter

	// complete 是可注入的模型调用（测试用）；nil 时走 Manager.Complete。
	complete func(taskName string, req *llm.ChatRequest) (*llm.ChatResponse, config.ModelInfo, error)
}

// NewSamplingBridge 创建采样桥接。
func NewSamplingBridge(manager *llm.Manager, taskName string) *SamplingBridge {
	if taskName == "" {
		taskName = "planner"
	}
	return &SamplingBridge{Manager: manager, SamplingTaskName: taskName}
}

// BuildCallbacks 返回接入了宿主大模型回调的 HostCallbacks。
func (b *SamplingBridge) BuildCallbacks() *HostCallbacks {
	if b == nil || b.Manager == nil {
		return &HostCallbacks{}
	}
	return &HostCallbacks{
		SamplingHandler: b.HandleSamplingRequest,
	}
}

// HandleSamplingRequest 处理 sampling/createMessage。
//
// 对应 Python 版 MCPHostLLMBridge.handle_sampling_request。
func (b *SamplingBridge) HandleSamplingRequest(ctx context.Context, req *SamplingRequest) (*SamplingResponse, error) {
	if b == nil || (b.Manager == nil && b.complete == nil) {
		return nil, fmt.Errorf("宿主未提供大模型管理器，无法处理 MCP sampling 请求")
	}
	if req == nil {
		return nil, fmt.Errorf("sampling 请求为空")
	}

	// 限流：MCP 服务器是第三方进程，不能让它无限触发宿主模型调用。
	// 放在参数校验之后 —— 畸形请求不该消耗配额，真正的洪水才该被拒。
	if !b.limiter().Allow() {
		return nil, fmt.Errorf("MCP 采样请求超出限流（每 %s 最多 %d 次），请稍后再试",
			b.limiter().Window(), b.limiter().Limit())
	}

	messages, err := convertSamplingMessages(req.Messages)
	if err != nil {
		return nil, err
	}
	if req.SystemPrompt != "" {
		messages = append([]llm.ContentMessage{llm.SystemText(req.SystemPrompt)}, messages...)
	}
	if len(messages) == 0 {
		return nil, fmt.Errorf("sampling 请求缺少有效消息")
	}

	chatReq := &llm.ChatRequest{
		Messages:   messages,
		ToolChoice: toolChoiceMode(req.ToolChoice),
	}
	// token 上限：服务端给的 MaxTokens 只是请求，超限一律夹住。
	maxTokens := ClampSamplingMaxTokens(req.MaxTokens, b.MaxTokensLimit)
	chatReq.MaxTokens = &maxTokens
	if req.Temperature != nil {
		temperature := *req.Temperature
		chatReq.Temperature = &temperature
	}

	// 工具定义透传（当客户端声明支持 sampling tools 时）。
	if tools := buildToolDefinitions(req.Tools); len(tools) > 0 && b.SamplingToolAllowed(req) {
		chatReq.Tools = tools
	}

	resp, model, err := b.callModel(chatReq)
	if err != nil {
		return nil, fmt.Errorf("MCP sampling 调用宿主模型失败: %w", err)
	}

	out := &SamplingResponse{
		Text:       resp.Content,
		Role:       "assistant",
		Model:      model.Name,
		StopReason: mapFinishReason(resp.FinishReason),
	}
	if strings.TrimSpace(out.Text) == "" && len(resp.ToolCalls) > 0 {
		// 工具调用的场景：MCP 侧目前只要求文本，退化为 JSON 描述。
		raw, err := json.Marshal(resp.ToolCalls)
		if err != nil {
			return nil, fmt.Errorf("序列化工具调用失败: %w", err)
		}
		out.Text = string(raw)
	}
	if out.StopReason == "" {
		out.StopReason = "endTurn"
	}
	return out, nil
}

// limiter 返回实际生效的限流器（惰性创建默认配额）。
func (b *SamplingBridge) limiter() *SamplingLimiter {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limiterInst == nil {
		if b.Limiter != nil {
			b.limiterInst = b.Limiter
		} else {
			b.limiterInst = NewSamplingLimiter(DefaultSamplingRequestsPerMinute, DefaultSamplingRateLimitWindow)
		}
	}
	return b.limiterInst
}

// callModel 调用宿主模型（测试可注入替身）。
func (b *SamplingBridge) callModel(req *llm.ChatRequest) (*llm.ChatResponse, config.ModelInfo, error) {
	if b.complete != nil {
		return b.complete(b.SamplingTaskName, req)
	}
	return b.Manager.Complete(b.SamplingTaskName, req)
}

// SamplingToolAllowed 判断是否允许把 MCP 工具透传给模型。
func (b *SamplingBridge) SamplingToolAllowed(req *SamplingRequest) bool {
	return req != nil && len(req.Tools) > 0
}

// mapFinishReason 把模型结束原因映射为 MCP stopReason。
func mapFinishReason(reason string) string {
	switch strings.ToLower(reason) {
	case "tool_calls", "tool_call", "function_call":
		return "toolUse"
	case "stop", "end_turn", "":
		return "endTurn"
	case "length", "max_tokens":
		return "maxTokens"
	case "stop_sequence":
		return "stopSequence"
	default:
		return "endTurn"
	}
}

// toolChoiceMode 归一化 toolChoice。
func toolChoiceMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "required":
		return "required"
	case "none":
		return "none"
	case "auto", "":
		return "auto"
	default:
		return "auto"
	}
}

// convertSamplingMessages 把 MCP 采样消息转换为内部 ContentMessage。
//
// 对应 Python 版 _convert_sampling_message。
func convertSamplingMessages(raw []json.RawMessage) ([]llm.ContentMessage, error) {
	out := make([]llm.ContentMessage, 0, len(raw))
	for _, item := range raw {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(item, &msg); err != nil {
			return nil, fmt.Errorf("解析 sampling 消息失败: %w", err)
		}
		blocks, err := getContentBlocks(msg.Content)
		if err != nil {
			return nil, err
		}
		role := llm.RoleUser
		switch strings.ToLower(msg.Role) {
		case "assistant":
			role = llm.RoleAssistant
		case "system":
			role = llm.RoleSystem
		}

		parts := make([]llm.Part, 0, len(blocks))
		for _, block := range blocks {
			part, err := samplingBlockToPart(block)
			if err != nil {
				return nil, err
			}
			if part != nil {
				parts = append(parts, *part)
			}
		}
		if len(parts) == 0 {
			continue
		}
		out = append(out, llm.ContentMessage{Role: role, Parts: parts})
	}
	return out, nil
}

// samplingContentBlock 是 MCP 采样内容块。
type samplingContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Data      string          `json:"data,omitempty"`
	Blob      string          `json:"blob,omitempty"`
	MimeType  string          `json:"mimeType,omitempty"`
	URI       string          `json:"uri,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     map[string]any  `json:"input,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"isError,omitempty"`
	ToolUseID string          `json:"toolUseId,omitempty"`
}

// getContentBlocks 兼容单对象与数组两种 content 形态。
//
// 对应 Python 版 _get_content_blocks。
func getContentBlocks(raw json.RawMessage) ([]samplingContentBlock, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	// 纯字符串 content（旧客户端）。
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []samplingContentBlock{{Type: "text", Text: text}}, nil
	}
	var blocks []samplingContentBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		return blocks, nil
	}
	var single samplingContentBlock
	if err := json.Unmarshal(raw, &single); err == nil {
		return []samplingContentBlock{single}, nil
	}
	return nil, fmt.Errorf("无法解析 sampling content: %s", previewText(string(raw)))
}

// samplingBlockToPart 把 sampling 内容块映射为内部 Part。
func samplingBlockToPart(block samplingContentBlock) (*llm.Part, error) {
	switch block.Type {
	case "text":
		return &llm.Part{Kind: llm.PartText, Text: block.Text}, nil
	case "image":
		if block.Data != "" || block.Blob != "" {
			data := block.Data
			if data == "" {
				data = block.Blob
			}
			return &llm.Part{Kind: llm.PartImage, MimeType: normalizeImageMimeType(block.MimeType), Base64: normalizeBase64Data(data)}, nil
		}
		if block.URI != "" {
			return &llm.Part{Kind: llm.PartImage, URL: block.URI, MimeType: block.MimeType}, nil
		}
		return nil, nil
	case "audio":
		data := block.Data
		if data == "" {
			data = block.Blob
		}
		return &llm.Part{Kind: llm.PartAudio, MimeType: block.MimeType, Base64: normalizeBase64Data(data)}, nil
	case "tool_use":
		args, err := json.Marshal(block.Input)
		if err != nil {
			return nil, fmt.Errorf("序列化 tool_use 参数失败: %w", err)
		}
		return &llm.Part{
			Kind:       llm.PartToolCall,
			ToolCallID: block.ID,
			ToolName:   block.Name,
			Arguments:  args,
		}, nil
	case "tool_result":
		resultText := ""
		if len(block.Content) > 0 {
			blocks, err := getContentBlocks(block.Content)
			if err != nil {
				return nil, err
			}
			parts := make([]string, 0, len(blocks))
			for _, b := range blocks {
				if b.Type == "text" {
					parts = append(parts, b.Text)
				}
			}
			resultText = strings.Join(parts, "\n")
		}
		return &llm.Part{
			Kind:       llm.PartToolResult,
			ToolCallID: block.ToolUseID,
			ToolName:   block.Name,
			Result:     resultText,
			IsError:    block.IsError,
		}, nil
	default:
		if block.Text != "" {
			return &llm.Part{Kind: llm.PartText, Text: block.Text}, nil
		}
		return nil, nil
	}
}

// buildToolDefinitions 从 sampling 的 tools 字段构造 llm.ToolOption。
//
// 对应 Python 版 _build_tool_definitions。
func buildToolDefinitions(tools map[string]any) []llm.ToolOption {
	if len(tools) == 0 {
		return nil
	}
	rawItems, ok := tools["items"]
	if !ok {
		return nil
	}
	encoded, err := json.Marshal(rawItems)
	if err != nil {
		return nil
	}
	var items []struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		InputSchema map[string]any `json:"inputSchema"`
	}
	if err := json.Unmarshal(encoded, &items); err != nil {
		return nil
	}
	out := make([]llm.ToolOption, 0, len(items))
	for _, item := range items {
		if strings.TrimSpace(item.Name) == "" {
			continue
		}
		schema := item.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, llm.ToolOption{
			Name:        item.Name,
			Description: item.Description,
			Parameters:  schema,
		})
	}
	return out
}

// normalizeImageMimeType 归一化图片 MIME，默认 image/png。
//
// 对应 Python 版 _normalize_image_format。
func normalizeImageMimeType(mimeType string) string {
	normalized := strings.ToLower(strings.TrimSpace(mimeType))
	if normalized == "" {
		return "image/png"
	}
	return normalized
}

// normalizeBase64Data 保证返回的字符串是合法 base64。
//
// 部分 MCP 服务器会在 sampling 图片块里直接塞入已解码内容，
// 这里检测到非法 base64 时重新编码，保证 llm.Part.Base64 始终可用。
func normalizeBase64Data(data string) string {
	if data == "" {
		return ""
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil {
		return base64.StdEncoding.EncodeToString([]byte(data))
	}
	return data
}
