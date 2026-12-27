package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// OpenAIClient 实现 OpenAI Chat Completions 兼容协议。
type OpenAIClient struct {
	provider config.APIProvider
	http     *http.Client
}

// NewOpenAIClient 依据提供方配置创建客户端。
func NewOpenAIClient(provider config.APIProvider) *OpenAIClient {
	timeout := time.Duration(provider.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &OpenAIClient{provider: provider, http: &http.Client{Timeout: timeout}}
}

// Name 返回客户端类型。
func (c *OpenAIClient) Name() string { return "openai" }

// Provider 返回提供方名称。
func (c *OpenAIClient) Provider() string { return c.provider.Name }

// endpoint 拼接请求地址，容忍 base_url 是否带 /v1。
func (c *OpenAIClient) endpoint(path string) string {
	base := strings.TrimRight(c.provider.BaseURL, "/")
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	if !strings.HasSuffix(base, "/v1") && !strings.Contains(base, "/v1/") {
		base += "/v1"
	}
	return base + path
}

// applyAuth 按鉴权方式写入请求。
func (c *OpenAIClient) applyAuth(req *http.Request, query url.Values) {
	switch c.provider.AuthType {
	case config.AuthNone:
		return
	case config.AuthHeader:
		prefix := c.provider.AuthHeaderPrefix
		value := c.provider.APIKey
		if prefix != "" {
			value = prefix + " " + c.provider.APIKey
		}
		req.Header.Set(c.provider.AuthHeaderName, value)
	case config.AuthQuery:
		query.Set(c.provider.AuthQueryName, c.provider.APIKey)
	default:
		req.Header.Set("Authorization", "Bearer "+c.provider.APIKey)
	}
	for k, v := range c.provider.DefaultHeaders {
		req.Header.Set(k, v)
	}
	if c.provider.Organization != "" {
		req.Header.Set("OpenAI-Organization", c.provider.Organization)
	}
	if c.provider.Project != "" {
		req.Header.Set("OpenAI-Project", c.provider.Project)
	}
}

// openAIMessage 是协议层的消息结构。
type openAIMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters,omitempty"`
	} `json:"function"`
}

type openAIRequest struct {
	Model          string          `json:"model"`
	Messages       []openAIMessage `json:"messages"`
	Tools          []openAITool    `json:"tools,omitempty"`
	ToolChoice     any             `json:"tool_choice,omitempty"`
	Temperature    *float64        `json:"temperature,omitempty"`
	MaxTokens      *int            `json:"max_tokens,omitempty"`
	ResponseFormat any             `json:"response_format,omitempty"`
	Stream         bool            `json:"stream,omitempty"`
}

type openAIResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role             string           `json:"role"`
			Content          *string          `json:"content"`
			ReasoningContent *string          `json:"reasoning_content"`
			ToolCalls        []openAIToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}

// Chat 发起对话请求。
//
// 模型名解析顺序：req.Model（Manager 注入的 model_identifier）> 提供方名。
// 注意：模型配置里 name 是本地别名，model_identifier 才是
// API 真正接受的标识，二者经常不同（如 name="deepseek-v4-pro"，
// identifier="deepseek-chat"）。
func (c *OpenAIClient) Chat(req *ChatRequest) (*ChatResponse, error) {
	modelName := req.Model
	if modelName == "" {
		modelName = c.provider.Name
	}
	body := openAIRequest{
		Model:       modelName,
		Messages:    convertMessages(req.Messages),
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
	}
	if req.ResponseFormat != nil {
		body.ResponseFormat = req.ResponseFormat
	}
	if len(req.Tools) > 0 {
		body.Tools = make([]openAITool, 0, len(req.Tools))
		for _, t := range req.Tools {
			var tool openAITool
			tool.Type = "function"
			tool.Function.Name = t.Name
			tool.Function.Description = t.Description
			tool.Function.Parameters = t.Parameters
			body.Tools = append(body.Tools, tool)
		}
		if req.ToolChoice != "" {
			body.ToolChoice = req.ToolChoice
		}
	}

	start := time.Now()
	raw, err := c.post(req.ReqCtx, c.endpoint("/chat/completions"), body)
	if err != nil {
		return nil, err
	}
	var parsed openAIResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &Error{Kind: ErrUnknown, Provider: c.provider.Name, Message: "解析响应失败", Err: err}
	}
	if parsed.Error != nil {
		return nil, &Error{Kind: ErrServer, Provider: c.provider.Name, Message: parsed.Error.Message}
	}
	if len(parsed.Choices) == 0 {
		return nil, &Error{Kind: ErrServer, Provider: c.provider.Name, Message: "响应中没有 choices"}
	}

	choice := parsed.Choices[0]
	resp := &ChatResponse{
		Model:        parsed.Model,
		Provider:     c.provider.Name,
		ResponseID:   parsed.ID,
		FinishReason: choice.FinishReason,
		Latency:      time.Since(start),
		Raw:          raw,
	}
	if choice.Message.Content != nil {
		resp.Content = *choice.Message.Content
	}
	if choice.Message.ReasoningContent != nil {
		resp.Reasoning = *choice.Message.ReasoningContent
	}
	resp.Reasoning = resp.Reasoning + extractThinkTag(resp.Content)
	resp.Content = stripThinkTag(resp.Content)
	for _, tc := range choice.Message.ToolCalls {
		resp.ToolCalls = append(resp.ToolCalls, ToolCall{
			ID: tc.ID, Name: tc.Function.Name, Arguments: json.RawMessage(tc.Function.Arguments),
		})
	}
	resp.Usage = Usage{
		PromptTokens:     parsed.Usage.PromptTokens,
		CompletionTokens: parsed.Usage.CompletionTokens,
		TotalTokens:      parsed.Usage.TotalTokens,
		CacheHitTokens:   parsed.Usage.PromptTokensDetails.CachedTokens,
		CacheReported:    parsed.Usage.PromptTokensDetails.CachedTokens > 0,
	}
	resp.Usage.CacheMissTokens = resp.Usage.PromptTokens - resp.Usage.CacheHitTokens
	return resp, nil
}

func convertMessages(msgs []ContentMessage) []openAIMessage {
	out := make([]openAIMessage, 0, len(msgs))
	for _, m := range msgs {
		om := openAIMessage{Role: string(m.Role), Name: m.Name, ToolCallID: m.ToolCallID}
		switch m.Role {
		case RoleTool:
			om.Content = m.Text()
			out = append(out, om)
			continue
		}
		var text strings.Builder
		var multimodal []map[string]any
		for _, p := range m.Parts {
			switch p.Kind {
			case PartText:
				text.WriteString(p.Text)
				multimodal = append(multimodal, map[string]any{"type": "text", "text": p.Text})
			case PartImage:
				url := p.URL
				if url == "" && p.Base64 != "" {
					mime := p.MimeType
					if mime == "" {
						mime = "image/jpeg"
					}
					url = "data:" + mime + ";base64," + p.Base64
				}
				multimodal = append(multimodal, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
			case PartToolCall:
				om.ToolCalls = append(om.ToolCalls, openAIToolCall{
					ID: p.ToolCallID, Type: "function",
					Function: struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					}{Name: p.ToolName, Arguments: string(p.Arguments)},
				})
			}
		}
		if len(multimodal) > 0 && !allText(multimodal) {
			om.Content = multimodal
		} else {
			om.Content = text.String()
		}
		out = append(out, om)
	}
	return out
}

func allText(parts []map[string]any) bool {
	for _, p := range parts {
		if p["type"] != "text" {
			return false
		}
	}
	return true
}

func (c *OpenAIClient) post(ctx context.Context, u string, payload any) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "序列化请求失败", Err: err}
	}
	query := url.Values{}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "构造请求失败", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyAuth(req, query)
	for k, v := range c.provider.DefaultQuery {
		query.Set(k, v)
	}
	if len(query) > 0 {
		req.URL.RawQuery = query.Encode()
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &Error{Kind: ErrNetwork, Provider: c.provider.Name, Message: "请求失败", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &Error{Kind: ErrNetwork, Provider: c.provider.Name, Message: "读取响应失败", Err: err}
	}
	if resp.StatusCode >= 400 {
		return nil, &Error{
			Kind: classifyStatus(resp.StatusCode), Provider: c.provider.Name,
			StatusCode: resp.StatusCode, Message: truncateBody(body),
		}
	}
	return body, nil
}

func classifyStatus(code int) ErrorKind {
	switch {
	case code == http.StatusTooManyRequests:
		return ErrRateLimit
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return ErrAuth
	case code == http.StatusRequestTimeout || code == http.StatusGatewayTimeout:
		return ErrTimeout
	case code >= 500:
		return ErrServer
	case code >= 400:
		return ErrBadRequest
	default:
		return ErrUnknown
	}
}

func truncateBody(b []byte) string {
	s := string(b)
	if len(s) > 800 {
		return s[:800] + "..."
	}
	return s
}

// extractThinkTag 抽出  thinking 标签内的推理内容。
func extractThinkTag(s string) string {
	const open, close = "\x3cthink\x3e", "\x3c/response\x3e"
	start := strings.Index(s, open)
	if start < 0 {
		return ""
	}
	end := strings.Index(s[start:], close)
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(s[start+len(open) : start+end])
}

// stripThinkTag 移除  thinking 标签，仅保留正文。
func stripThinkTag(s string) string {
	const open, close = "\x3cthink\x3e", "\x3c/response\x3e"
	for {
		start := strings.Index(s, open)
		if start < 0 {
			return strings.TrimSpace(s)
		}
		end := strings.Index(s[start:], close)
		if end < 0 {
			return strings.TrimSpace(s)
		}
		s = s[:start] + s[start+end+len(close):]
	}
}

// Embed 生成文本嵌入（使用 embeddings 端点）。
func (c *OpenAIClient) Embed(texts []string) ([][]float32, error) {
	return c.EmbedModel("", texts)
}

// EmbedModel 使用指定模型标识生成嵌入。
func (c *OpenAIClient) EmbedModel(model string, texts []string) ([][]float32, error) {
	if model == "" {
		model = c.provider.Name
	}
	payload := map[string]any{"model": model, "input": texts}
	raw, err := c.post(context.Background(), c.endpoint("/embeddings"), payload)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data []struct {
			// Index 是该向量对应的输入序号。
			// OpenAI 兼容接口会返回它，但**不保证按顺序排列** ——
			// 忽略它就可能把 A 文本的向量挂到 B 文本上（静默的数据错位）。
			//
			// 用指针而不是 int：很多兼容实现根本不返回 index，
			// 那样它会解析成 0（与「确实是第 0 条」无法区分）。
			Index     *int      `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &Error{Kind: ErrUnknown, Provider: c.provider.Name, Message: "解析嵌入响应失败", Err: err}
	}
	// 按 index 归位；没有 index 时退化为按出现顺序。
	out := make([][]float32, len(texts))
	placed := make([]bool, len(texts))
	for i, d := range parsed.Data {
		idx := i
		if d.Index != nil {
			idx = *d.Index
		}
		if idx < 0 || idx >= len(texts) {
			idx = i // index 越界：退化为顺序填充
		}
		out[idx] = d.Embedding
		placed[idx] = true
	}
	// 向量数与输入数必须一致：少一条就说明结果不可用，
	// 让调用方拿到明确错误，而不是拿错位的向量继续用。
	for i, ok := range placed {
		if !ok {
			return nil, &Error{
				Kind:     ErrUnknown,
				Provider: c.provider.Name,
				Message:  fmt.Sprintf("嵌入响应数量不匹配：期望 %d 条，实际 %d 条（缺少第 %d 条）", len(texts), len(parsed.Data), i),
			}
		}
	}
	return out, nil
}

// ListModels 探测提供方可用模型。
func (c *OpenAIClient) ListModels() ([]string, error) {
	u := c.endpoint(c.provider.ModelListEndpoint)
	query := url.Values{}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "构造请求失败", Err: err}
	}
	c.applyAuth(req, query)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &Error{Kind: ErrNetwork, Provider: c.provider.Name, Message: "请求失败", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, &Error{Kind: classifyStatus(resp.StatusCode), Provider: c.provider.Name, StatusCode: resp.StatusCode, Message: truncateBody(body)}
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, &Error{Kind: ErrUnknown, Provider: c.provider.Name, Message: "解析模型列表失败", Err: err}
	}
	names := make([]string, 0, len(parsed.Data))
	for _, d := range parsed.Data {
		names = append(names, d.ID)
	}
	return names, nil
}

// EncodeBase64 是把二进制转成内联数据块的便捷函数。
func EncodeBase64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

// DecodeBase64 解码内联数据块。
func DecodeBase64(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }

// Ensure fmt 被使用（错误信息拼接）。
var _ = fmt.Sprintf
