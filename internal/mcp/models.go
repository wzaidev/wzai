// MCP 模型转换与工具声明。
//
// 对应 Python 版 src/mcp_module/models.py：把 MCP 原始对象转换为统一结构，
// 并额外提供到 llm.ToolOption / contracts.Tool 的适配。
package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/llm"
)

// ToolContentItem 是统一工具内容项，对应 Python 版 ToolContentItem。
type ToolContentItem struct {
	ContentType string         `json:"content_type"`
	Text        string         `json:"text,omitempty"`
	Data        string         `json:"data,omitempty"`
	MimeType    string         `json:"mime_type,omitempty"`
	URI         string         `json:"uri,omitempty"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// ToolAnnotation 是统一注解模型，对应 Python 版 ToolAnnotation。
type ToolAnnotation struct {
	Title       string `json:"title,omitempty"`
	ReadOnly    *bool  `json:"read_only,omitempty"`
	Destructive *bool  `json:"destructive,omitempty"`
	Idempotent  *bool  `json:"idempotent,omitempty"`
	OpenWorld   *bool  `json:"open_world,omitempty"`
}

// ToolExecutionResult 是统一工具执行结果，对应 Python 版 ToolExecutionResult。
type ToolExecutionResult struct {
	ToolName          string            `json:"tool_name"`
	Success           bool              `json:"success"`
	Content           string            `json:"content,omitempty"`
	ErrorMessage      string            `json:"error_message,omitempty"`
	StructuredContent map[string]any    `json:"structured_content,omitempty"`
	ContentItems      []ToolContentItem `json:"content_items,omitempty"`
	Metadata          map[string]any    `json:"metadata,omitempty"`
}

// HistoryContent 返回写入对话历史的内容。
func (r *ToolExecutionResult) HistoryContent() string {
	if !r.Success {
		if r.ErrorMessage != "" {
			return r.ErrorMessage
		}
		return "工具执行失败"
	}
	return r.Content
}

// BuildToolAnnotation 将 MCP 注解转换为统一注解模型。
//
// 对应 Python 版 build_tool_annotation。
func BuildToolAnnotation(a *ToolAnnotations) *ToolAnnotation {
	if a == nil {
		return nil
	}
	out := &ToolAnnotation{
		Title:       strings.TrimSpace(a.Title),
		ReadOnly:    a.ReadOnlyHint,
		Destructive: a.DestructiveHint,
		Idempotent:  a.IdempotentHint,
		OpenWorld:   a.OpenWorldHint,
	}
	if out.Title == "" && out.ReadOnly == nil && out.Destructive == nil &&
		out.Idempotent == nil && out.OpenWorld == nil {
		return nil
	}
	return out
}

// MCP 内容块的硬上限。
//
// 对齐参考实现 tools/mcp_tool_content.py 的口径：MCP 服务器是第三方进程，
// 它返回的内容**大小不受控**，所以在进入模型上下文之前必须有硬上限 ——
// 否则一个行为异常（或恶意）的服务器可以用几 MB 文本 / 几十 MB base64
// 把宿主的内存与上下文预算一次性打穿。
const (
	// MCPHardResultCapChars 是单个 MCP 文本结果的字符上限。
	//
	// 这个上限刻意远高于"溢出落盘"那层的阈值：普通的大结果应当原样到达
	// 下游，只有洪流才是有损的。
	MCPHardResultCapChars = 2_000_000

	// MCPResourceMaxBytes 是单个 MCP 资源解码后的字节上限。
	MCPResourceMaxBytes = 50 * 1024 * 1024

	// MCPResourceMaxBase64Chars 是 base64 编码后的字符上限（≈ 字节上限 * 4/3 + 4）。
	//
	// base64 会膨胀约 4/3，所以**先按字符数拒**（在解码之前）——
	// 否则恶意服务器可以先用一个超大 base64 字符串把内存撑爆。
	MCPResourceMaxBase64Chars = MCPResourceMaxBytes*4/3 + 4

	// MCPNativeImageMax 是单次工具结果里原生携带的图片张数上限。
	//
	// 超出的图片不再原生携带，转成文本引用（一次结果里塞几十张图既烧 token
	// 又容易把上下文顶满）。
	MCPNativeImageMax = 4
)

// BuildToolContentItem 将 MCP 内容块转换为统一内容项。
//
// 对应 Python 版 build_tool_content_item。
//
// 同时施加硬上限：文本按 MCPHardResultCapChars 截断（并写明「已截断，共 N 字符」），
// base64 载荷按 MCPResourceMaxBase64Chars / MCPResourceMaxBytes 拒绝。
func BuildToolContentItem(block ContentBlock) ToolContentItem {
	contentType := strings.ToLower(strings.TrimSpace(block.Type))
	switch contentType {
	case "image":
		return buildBinaryContentItem("image", block.Data, block.MimeType)
	case "audio":
		return buildBinaryContentItem("audio", block.Data, block.MimeType)
	case "resource_link":
		return ToolContentItem{
			ContentType: "resource_link",
			URI:         block.URI,
			Name:        block.Name,
			Description: block.Description,
			MimeType:    block.MimeType,
		}
	case "resource":
		if block.Resource != nil {
			resource := block.Resource
			metadata := map[string]any{}
			if resource.Title != "" {
				metadata["title"] = resource.Title
			}
			item := ToolContentItem{
				ContentType: "resource",
				Text:        truncateMCPText(resource.Text, MCPHardResultCapChars),
				MimeType:    resource.MimeType,
				URI:         resource.URI,
				Name:        firstNonEmpty(resource.Name, resource.URI),
				Metadata:    metadata,
			}
			// 内嵌资源的二进制部分是 base64：超限就不携带载荷，只留说明。
			if _, reason := checkBase64PayloadSize(resource.Blob); reason != "" {
				item.Text = joinLines([]string{item.Text, reason})
				metadata["omitted"] = true
			} else {
				item.Data = resource.Blob
			}
			return item
		}
		return ToolContentItem{ContentType: "resource", Text: truncateMCPText(block.Text, MCPHardResultCapChars)}
	case "text", "":
		return ToolContentItem{ContentType: "text", Text: truncateMCPText(block.Text, MCPHardResultCapChars)}
	default:
		if block.Data != "" {
			return buildBinaryContentItem("binary", block.Data, block.MimeType)
		}
		return ToolContentItem{ContentType: "unknown", Text: truncateMCPText(block.Text, MCPHardResultCapChars)}
	}
}

// buildBinaryContentItem 组装图片/音频内容项，并对 base64 载荷做大小封顶。
//
// 超限时**不携带载荷**（只留一条说明），既避免把几十 MB 的数据再复制一份，
// 也让模型知道内容被丢弃了。
func buildBinaryContentItem(contentType, data, mimeType string) ToolContentItem {
	if _, reason := checkBase64PayloadSize(data); reason != "" {
		return ToolContentItem{
			ContentType: "text",
			Text:        reason,
			Metadata:    map[string]any{"mime_type": mimeType, "omitted": true},
		}
	}
	return ToolContentItem{ContentType: contentType, Data: data, MimeType: mimeType}
}

// truncateMCPText 把文本截到上限以内，并在结果里写明「已截断，共 N 字符」。
//
// 头部 40% / 尾部 60%（参考实现的形状）：头部保留结论开头，尾部保留报错尾部。
// 不写明截断的话，模型会把截断结果当成完整结果下结论。
func truncateMCPText(text string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = MCPHardResultCapChars
	}
	// 字节数 >= 字符数，所以字节数没超就一定没超（省掉一次 rune 转换）。
	if len(text) <= maxChars {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxChars {
		return text
	}
	notice := fmt.Sprintf("（已截断，共 %d 字符）", len(runes))
	budget := maxChars - len([]rune(notice))
	if budget <= 0 {
		return notice
	}
	head := budget * 2 / 5
	tail := budget - head
	return string(runes[:head]) + notice + string(runes[len(runes)-tail:])
}

// mcpBase64Decode 是 base64 解码接缝。
//
// 生产路径用**算术估算**判断大小（不解码，避免为超限载荷分配内存）；
// 这个接缝只在"字符数通过、但估算超限"的边界情况里被调用一次，
// 用来取精确字节数。测试用它观察"到底有没有真的解码过"。
var mcpBase64Decode = base64.StdEncoding.DecodeString

// base64DecodedSize 返回 base64 文本解码后的字节数（纯算术，不解码）。
func base64DecodedSize(data string) int {
	n := len(data)
	if n == 0 {
		return 0
	}
	padding := 0
	switch {
	case strings.HasSuffix(data, "=="):
		padding = 2
	case strings.HasSuffix(data, "="):
		padding = 1
	}
	size := n/4*3 - padding
	if size < 0 {
		return 0
	}
	return size
}

// checkBase64PayloadSize 检查 base64 载荷的大小。
//
// **次序是硬要求**：先按字符数拒（解码之前），再按解码后字节数拒 ——
// 否则恶意服务器能先用超大 base64 字符串把内存撑爆。
//
// 返回 (字节数, 拒绝原因)；原因为空表示通过。
func checkBase64PayloadSize(data string) (int, string) {
	if data == "" {
		return 0, ""
	}
	// 第一道：按字符数拒 —— 解码前，此时不碰载荷内容。
	if len(data) > MCPResourceMaxBase64Chars {
		estimate := len(data) * 3 / 4
		return estimate, fmt.Sprintf(
			"[MCP base64 内容超限：%d 字符（约 %d 字节），上限 %d 字节，已在解码前拒绝]",
			len(data), estimate, MCPResourceMaxBytes)
	}
	// 第二道：按解码后字节数拒。
	size := base64DecodedSize(data)
	if size > MCPResourceMaxBytes {
		// 估算超限时才真正解码一次取精确值（此时载荷仍在上限附近）。
		if raw, err := mcpBase64Decode(data); err == nil {
			size = len(raw)
			if size <= MCPResourceMaxBytes {
				return size, ""
			}
		}
		return size, fmt.Sprintf("[MCP base64 内容超限：解码后约 %d 字节，上限 %d 字节]", size, MCPResourceMaxBytes)
	}
	return size, ""
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// BuildToolContentItems 批量转换内容块，对应 build_tool_content_items。
//
// 额外施加**原生图片张数上限**：一次结果里超过 MCPNativeImageMax 张图片时，
// 多出来的图片不再原生携带，转成文本引用。
func BuildToolContentItems(blocks []ContentBlock) []ToolContentItem {
	out := make([]ToolContentItem, 0, len(blocks))
	images := 0
	for _, b := range blocks {
		item := BuildToolContentItem(b)
		if item.ContentType == "image" {
			images++
			if images > MCPNativeImageMax {
				out = append(out, ToolContentItem{
					ContentType: "text",
					Text: fmt.Sprintf("[MCP 图片未随结果携带：第 %d 张图片超出原生图片上限（%d 张）]",
						images, MCPNativeImageMax),
					Metadata: map[string]any{"omitted_image_index": images, "mime_type": item.MimeType},
				})
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

// ToolSpec 是统一工具声明，对应 Python 版 ToolSpec 的精简版本。
type ToolSpec struct {
	Name             string          `json:"name"`
	Title            string          `json:"title,omitempty"`
	Description      string          `json:"description"`
	ParametersSchema map[string]any  `json:"parameters_schema,omitempty"`
	ProviderName     string          `json:"provider_name"`
	ProviderType     string          `json:"provider_type"`
	Annotation       *ToolAnnotation `json:"annotation,omitempty"`
	ServerName       string          `json:"server_name"`
}

// BuildLLMDescription 返回给模型看的描述文本。
func (t ToolSpec) BuildLLMDescription() string {
	parts := []string{}
	if t.Title != "" {
		parts = append(parts, t.Title)
	}
	if t.Description != "" {
		parts = append(parts, t.Description)
	}
	if len(parts) == 0 {
		return fmt.Sprintf("来自 %s 的 MCP 工具", t.ServerName)
	}
	return strings.Join(parts, " - ")
}

// ToToolOption 转换为 llm.ToolOption，供模型调用层使用。
func (t ToolSpec) ToToolOption() llm.ToolOption {
	params := t.ParametersSchema
	if params == nil {
		params = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return llm.ToolOption{
		Name:        t.Name,
		Description: t.BuildLLMDescription(),
		Parameters:  params,
	}
}

// ToolInvoker 是工具调用回调（由 Provider / Service 注入）。
type ToolInvoker func(ctx context.Context, toolName string, args map[string]any) (*ToolExecutionResult, error)

// BuildParametersSchema 构造工具参数 Schema，
// 对应 Python 版 _build_tool_parameters_schema（去掉 $schema 字段）。
func BuildParametersSchema(tool Tool) map[string]any {
	schema := tool.InputSchema
	if schema == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	out := make(map[string]any, len(schema))
	for k, v := range schema {
		if k == "$schema" {
			continue
		}
		out[k] = v
	}
	return out
}

// BuildOutputSchema 构造工具输出 Schema，对应 _build_tool_output_schema。
func BuildOutputSchema(tool Tool) map[string]any {
	if tool.OutputSchema == nil {
		return nil
	}
	out := make(map[string]any, len(tool.OutputSchema))
	for k, v := range tool.OutputSchema {
		if k == "$schema" {
			continue
		}
		out[k] = v
	}
	return out
}

// ToContentItems 把工具调用结果中的内容项列表返回（空值安全）。
func (r *ToolExecutionResult) ToContentItems() []ToolContentItem {
	if r == nil {
		return nil
	}
	return r.ContentItems
}

// marshalMap 是内部工具：把 any 转成 map[string]any。
//
// 用于解析 structuredContent 等弱类型字段。
func marshalMap(value any) map[string]any {
	if value == nil {
		return nil
	}
	if m, ok := value.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}
