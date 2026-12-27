// JSON-RPC 2.0 消息模型与 MCP 协议结构。
//
// 对应 Python 版 mcp_module/models.py 与 MCP SDK 的 types 模块：
// Go 版直接使用结构体 + encoding/json，避免引入 SDK 依赖。
package mcp

import (
	"encoding/json"
	"fmt"
)

// JSON-RPC 2.0 协议版本常量。
const JSONRPCVersion = "2.0"

// MCP 协议版本（initialize 握手协商的版本号）。
const MCPProtocolVersion = "2025-06-18"

// 常用方法名常量，与 MCP 规范保持一致。
const (
	MethodInitialize               = "initialize"
	MethodNotificationsInitialized = "notifications/initialized"
	MethodToolsList                = "tools/list"
	MethodToolsCall                = "tools/call"
	MethodResourcesList            = "resources/list"
	MethodResourcesRead            = "resources/read"
	MethodResourcesTemplatesList   = "resources/templates/list"
	MethodPromptsList              = "prompts/list"
	MethodPromptsGet               = "prompts/get"
	MethodPing                     = "ping"
	MethodRootsList                = "roots/list"
	MethodSamplingCreateMessage    = "sampling/createMessage"
	MethodElicitationCreate        = "elicitation/create"
)

// 标准错误码。
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// RPCRequest 是一条 JSON-RPC 2.0 请求。
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCNotification 是一条 JSON-RPC 2.0 通知（无 ID）。
type RPCNotification struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCError 是 JSON-RPC 2.0 错误对象。
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error 实现 error。
func (e *RPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if len(e.Data) > 0 {
		return fmt.Sprintf("jsonrpc error %d: %s: %s", e.Code, e.Message, string(e.Data))
	}
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

// RPCResponse 是一条 JSON-RPC 2.0 响应。
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Implementation 描述客户端或服务端实现信息。
type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ServerCapabilities 是服务端在 initialize 结果中声明的能力。
type ServerCapabilities struct {
	Tools       *ToolsCapability     `json:"tools,omitempty"`
	Prompts     *PromptsCapability   `json:"prompts,omitempty"`
	Resources   *ResourcesCapability `json:"resources,omitempty"`
	Logging     *map[string]any      `json:"logging,omitempty"`
	Completions *map[string]any      `json:"completions,omitempty"`
}

// ToolsCapability 是工具能力声明。
type ToolsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// PromptsCapability 是 Prompt 能力声明。
type PromptsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// ResourcesCapability 是 Resource 能力声明。
type ResourcesCapability struct {
	Subscribe   bool `json:"subscribe,omitempty"`
	ListChanged bool `json:"listChanged,omitempty"`
}

// InitializeParams 是 initialize 请求参数。
type InitializeParams struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ClientCapabilities `json:"capabilities"`
	ClientInfo      Implementation     `json:"clientInfo"`
}

// ClientCapabilities 是客户端能力声明。
type ClientCapabilities struct {
	Roots       *RootsCapability `json:"roots,omitempty"`
	Sampling    *map[string]any  `json:"sampling,omitempty"`
	Elicitation *map[string]any  `json:"elicitation,omitempty"`
}

// RootsCapability 是 roots 能力声明。
type RootsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// InitializeResult 是 initialize 响应结果。
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      Implementation     `json:"serverInfo"`
	Instructions    string             `json:"instructions,omitempty"`
}

// Tool 是 MCP 工具定义。
type Tool struct {
	Name         string           `json:"name"`
	Title        string           `json:"title,omitempty"`
	Description  string           `json:"description,omitempty"`
	InputSchema  map[string]any   `json:"inputSchema,omitempty"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty"`
	Annotations  *ToolAnnotations `json:"annotations,omitempty"`
	Meta         map[string]any   `json:"_meta,omitempty"`
}

// ToolAnnotations 是工具注解（可选提示）。
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// ToolsListResult 是 tools/list 的结果。
type ToolsListResult struct {
	Tools      []Tool `json:"tools"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// ToolsCallParams 是 tools/call 的参数。
type ToolsCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// ContentBlock 是工具调用返回的内容块。
type ContentBlock struct {
	Type     string `json:"type"` // text | image | audio | resource_link | resource
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"` // base64
	MimeType string `json:"mimeType,omitempty"`
	// resource 类型专用
	Resource *EmbeddedResource `json:"resource,omitempty"`
	// resource_link 专用
	URI         string `json:"uri,omitempty"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// EmbeddedResource 是内嵌资源。
type EmbeddedResource struct {
	URI      string `json:"uri,omitempty"`
	Name     string `json:"name,omitempty"`
	Title    string `json:"title,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// ToolsCallResult 是 tools/call 的结果。
type ToolsCallResult struct {
	Content           []ContentBlock `json:"content"`
	StructuredContent map[string]any `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
}

// Text 拼接结果中全部文本块。
func (r *ToolsCallResult) Text() string {
	out := ""
	for i, item := range r.Content {
		if item.Type == "text" && item.Text != "" {
			if i > 0 && out != "" {
				out += "\n"
			}
			out += item.Text
		}
	}
	return out
}

// Resource 是 MCP 资源定义。
type Resource struct {
	URI         string           `json:"uri"`
	Name        string           `json:"name,omitempty"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	MimeType    string           `json:"mimeType,omitempty"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// ResourcesListResult 是 resources/list 的结果。
type ResourcesListResult struct {
	Resources  []Resource `json:"resources"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

// ResourceTemplate 是 MCP 资源模板定义。
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// ResourceTemplatesListResult 是 resources/templates/list 的结果。
type ResourceTemplatesListResult struct {
	ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	NextCursor        string             `json:"nextCursor,omitempty"`
}

// ResourcesReadParams 是 resources/read 的参数。
type ResourcesReadParams struct {
	URI string `json:"uri"`
}

// ResourcesReadResult 是 resources/read 的结果。
type ResourcesReadResult struct {
	Contents []ContentBlock `json:"contents"`
}

// Prompt 是 MCP Prompt 定义。
type Prompt struct {
	Name        string           `json:"name"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

// PromptArgument 是 Prompt 参数声明。
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// PromptsListResult 是 prompts/list 的结果。
type PromptsListResult struct {
	Prompts    []Prompt `json:"prompts"`
	NextCursor string   `json:"nextCursor,omitempty"`
}

// PromptsGetParams 是 prompts/get 的参数。
type PromptsGetParams struct {
	Name      string            `json:"name"`
	Arguments map[string]string `json:"arguments,omitempty"`
}

// PromptMessage 是 Prompt 消息。
type PromptMessage struct {
	Role    string       `json:"role"`
	Content ContentBlock `json:"content"`
}

// PromptsGetResult 是 prompts/get 的结果。
type PromptsGetResult struct {
	Description string          `json:"description,omitempty"`
	Messages    []PromptMessage `json:"messages"`
}

// ListRootsResult 是 roots/list 的结果。
type ListRootsResult struct {
	Roots []RootRuntimeConfig `json:"roots"`
}

// ParseRPCMessage 从一行 JSON 解析出请求或响应。
//
// 返回值 (request, response, error) 三者只会有一个非 nil。
func ParseRPCMessage(line []byte) (*RPCRequest, *RPCResponse, error) {
	var probe struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Result  json.RawMessage `json:"result"`
		Error   *RPCError       `json:"error"`
	}
	if err := json.Unmarshal(line, &probe); err != nil {
		return nil, nil, fmt.Errorf("解析 JSON-RPC 消息失败: %w", err)
	}
	if probe.JSONRPC != JSONRPCVersion {
		return nil, nil, fmt.Errorf("非法 jsonrpc 版本: %q", probe.JSONRPC)
	}
	if probe.Method != "" {
		var req RPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			return nil, nil, fmt.Errorf("解析 JSON-RPC 请求失败: %w", err)
		}
		return &req, nil, nil
	}
	var resp RPCResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, nil, fmt.Errorf("解析 JSON-RPC 响应失败: %w", err)
	}
	return nil, &resp, nil
}
