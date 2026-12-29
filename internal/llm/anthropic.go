package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// AnthropicClient 实现 Anthropic Messages 原生协议（client_type = "anthropic"）。
type AnthropicClient struct {
	provider config.APIProvider
	http     *http.Client
	pool     *KeyPool
}

// NewAnthropicClient 依据提供方配置创建 Anthropic 客户端。
func NewAnthropicClient(provider config.APIProvider) *AnthropicClient {
	p := normalizeAnthropicProvider(provider)
	return newAnthropicClientWithPool(p, newProviderKeyPool(p))
}

func newAnthropicClientWithPool(provider config.APIProvider, pool *KeyPool) *AnthropicClient {
	p := normalizeAnthropicProvider(provider)
	timeout := time.Duration(p.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	if pool == nil {
		pool = newProviderKeyPool(p)
	}
	return &AnthropicClient{provider: p, http: &http.Client{Timeout: timeout}, pool: pool}
}

func normalizeAnthropicProvider(p config.APIProvider) config.APIProvider {
	if strings.TrimSpace(p.ClientType) == "" {
		p.ClientType = "anthropic"
	}
	if strings.TrimSpace(p.BaseURL) == "" {
		p.BaseURL = "https://api.anthropic.com"
	}
	if p.AuthType == "" {
		p.AuthType = config.AuthHeader
	}
	if p.AuthType == config.AuthHeader && strings.TrimSpace(p.AuthHeaderName) == "" {
		p.AuthHeaderName = "x-api-key"
	}
	if p.AuthHeaderName == "" {
		p.AuthHeaderName = "Authorization"
	}
	if p.AuthType == config.AuthBearer && p.AuthHeaderPrefix == "" {
		p.AuthHeaderPrefix = "Bearer"
	}
	if p.AuthQueryName == "" {
		p.AuthQueryName = "api_key"
	}
	if p.DefaultHeaders == nil {
		p.DefaultHeaders = map[string]string{}
	}
	if p.DefaultQuery == nil {
		p.DefaultQuery = map[string]string{}
	}
	return p
}

// Name 返回客户端类型。
func (c *AnthropicClient) Name() string { return "anthropic" }

// Provider 返回提供方名称。
func (c *AnthropicClient) Provider() string { return c.provider.Name }

func (c *AnthropicClient) v1Base() string {
	base := strings.TrimRight(c.provider.BaseURL, "/")
	if strings.HasSuffix(base, "/v1/messages") {
		base = strings.TrimSuffix(base, "/messages")
	} else if strings.HasSuffix(base, "/messages") {
		base = strings.TrimSuffix(base, "/messages")
	}
	if strings.HasSuffix(base, "/v1") || strings.Contains(base, "/v1/") {
		return base
	}
	return base + "/v1"
}

func (c *AnthropicClient) endpoint(path string) string {
	base := c.v1Base()
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return base + path
}

func (c *AnthropicClient) applyAuth(req *http.Request, query url.Values, key string) {
	switch c.provider.AuthType {
	case config.AuthNone:
	case config.AuthHeader:
		name := c.provider.AuthHeaderName
		if strings.TrimSpace(name) == "" {
			name = "x-api-key"
		}
		value := key
		if c.provider.AuthHeaderPrefix != "" {
			value = c.provider.AuthHeaderPrefix + " " + key
		}
		req.Header.Set(name, value)
	case config.AuthQuery:
		name := c.provider.AuthQueryName
		if name == "" {
			name = "api_key"
		}
		query.Set(name, key)
	default:
		prefix := c.provider.AuthHeaderPrefix
		if prefix == "" {
			prefix = "Bearer"
		}
		req.Header.Set("Authorization", prefix+" "+key)
	}
	version := "2023-06-01"
	if v, ok := headerValueCI(c.provider.DefaultHeaders, "anthropic-version"); ok && strings.TrimSpace(v) != "" {
		version = v
	}
	req.Header.Set("anthropic-version", version)
	for k, v := range c.provider.DefaultHeaders {
		req.Header.Set(k, v)
	}
	if c.provider.Organization != "" {
		req.Header.Set("anthropic-organization-id", c.provider.Organization)
	}
}

func headerValueCI(m map[string]string, name string) (string, bool) {
	for k, v := range m {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

func (c *AnthropicClient) buildRequest(ctx context.Context, method, u string, data []byte, key string, hasBody bool) (*http.Request, error) {
	var bodyReader *bytes.Reader
	if hasBody {
		bodyReader = bytes.NewReader(data)
	}
	var req *http.Request
	var err error
	if hasBody {
		req, err = http.NewRequestWithContext(ctx, method, u, bodyReader)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, u, nil)
	}
	if err != nil {
		return nil, err
	}
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	query := url.Values{}
	c.applyAuth(req, query, key)
	for k, v := range c.provider.DefaultQuery {
		query.Set(k, v)
	}
	if len(query) > 0 {
		req.URL.RawQuery = query.Encode()
	}
	return req, nil
}

func anthropicToolResultText(m ContentMessage, p *Part) string {
	if p != nil {
		if p.Result != "" {
			return p.Result
		}
		if p.Text != "" {
			return p.Text
		}
	}
	if t := m.Text(); t != "" {
		return t
	}
	return ""
}

func anthropicToolUseInput(raw json.RawMessage) map[string]any {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return map[string]any{}
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
		return obj
	}
	var anyVal any
	if err := json.Unmarshal([]byte(trimmed), &anyVal); err == nil {
		return map[string]any{"value": anyVal}
	}
	return map[string]any{"raw": trimmed}
}

func parseDataURLImage(raw string) (mime, data string, ok bool) {
	if !strings.HasPrefix(raw, "data:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(raw, "data:")
	comma := strings.Index(rest, ",")
	if comma < 0 {
		return "", "", false
	}
	meta := rest[:comma]
	payload := rest[comma+1:]
	isBase64 := strings.HasSuffix(strings.ToLower(meta), ";base64")
	mime = strings.TrimSuffix(meta, ";base64")
	if !strings.HasPrefix(mime, "image/") {
		// 仍尝试降级为文本占位。
		return "", "", false
	}
	if !isBase64 {
		return "", "", false
	}
	return mime, payload, true
}

func (c *AnthropicClient) cacheEnabled() bool {
	return c.provider.PromptCaching || c.provider.AnthropicCache
}

func (c *AnthropicClient) buildMessages(req *ChatRequest) (system any, messages []map[string]any, err error) {
	var systemTexts []string
	cache := c.cacheEnabled()
	pending := make([]map[string]any, 0, len(req.Messages))
	appendBlocks := func(role string, blocks []map[string]any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(pending); n > 0 && pending[n-1]["role"] == role {
			existing, _ := pending[n-1]["content"].([]map[string]any)
			pending[n-1]["content"] = append(existing, blocks...)
			return
		}
		pending = append(pending, map[string]any{"role": role, "content": blocks})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			for _, p := range m.Parts {
				if p.Kind == PartText && p.Text != "" {
					systemTexts = append(systemTexts, p.Text)
				}
			}
		case RoleTool:
			var blocks []map[string]any
			hasResult := false
			for i := range m.Parts {
				p := &m.Parts[i]
				if p.Kind == PartToolResult {
					hasResult = true
					id := p.ToolCallID
					if id == "" {
						id = m.ToolCallID
					}
					block := map[string]any{
						"type":        "tool_result",
						"tool_use_id": id,
						"content":     anthropicToolResultText(m, p),
					}
					if p.IsError {
						block["is_error"] = true
					}
					blocks = append(blocks, block)
				}
			}
			if !hasResult {
				id := m.ToolCallID
				for _, p := range m.Parts {
					if p.ToolCallID != "" {
						id = p.ToolCallID
						break
					}
				}
				content := m.Text()
				for _, p := range m.Parts {
					if p.Kind == PartToolResult && p.Result != "" {
						content = p.Result
						break
					}
				}
				block := map[string]any{
					"type":        "tool_result",
					"tool_use_id": id,
					"content":     content,
				}
				for _, p := range m.Parts {
					if p.IsError {
						block["is_error"] = true
						break
					}
				}
				blocks = append(blocks, block)
			}
			appendBlocks("user", blocks)
		case RoleAssistant:
			var blocks []map[string]any
			for _, p := range m.Parts {
				switch p.Kind {
				case PartText:
					if p.Text != "" {
						blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
					}
				case PartToolCall:
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    p.ToolCallID,
						"name":  p.ToolName,
						"input": anthropicToolUseInput(p.Arguments),
					})
				case PartReasoning:
					// Anthropic 历史 thinking 需要原始 signature，缺失会被拒绝；
					// 因此历史推理不回传，仅保留正文/工具调用（响应侧仍解析 thinking）。
				}
			}
			appendBlocks("assistant", blocks)
		default: // user 及未知角色按 user 处理
			var blocks []map[string]any
			for _, p := range m.Parts {
				switch p.Kind {
				case PartText:
					if p.Text != "" {
						blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
					}
				case PartImage:
					if p.Base64 != "" {
						mime := p.MimeType
						if mime == "" {
							mime = "image/jpeg"
						}
						blocks = append(blocks, map[string]any{
							"type": "image",
							"source": map[string]any{
								"type": "base64", "media_type": mime, "data": p.Base64,
							},
						})
					} else if p.URL != "" {
						if mime, data, ok := parseDataURLImage(p.URL); ok {
							blocks = append(blocks, map[string]any{
								"type": "image",
								"source": map[string]any{
									"type": "base64", "media_type": mime, "data": data,
								},
							})
						} else {
							// Anthropic Messages 不直接接受远程 URL 图片，降级为文本占位。
							blocks = append(blocks, map[string]any{"type": "text", "text": "[image: " + p.URL + "]"})
						}
					}
				case PartToolResult:
					block := map[string]any{
						"type":        "tool_result",
						"tool_use_id": p.ToolCallID,
						"content":     anthropicToolResultText(m, &p),
					}
					if p.IsError {
						block["is_error"] = true
					}
					blocks = append(blocks, block)
				case PartReasoning:
					// 输入侧 reasoning 忽略（同 assistant 历史说明）。
				}
			}
			appendBlocks("user", blocks)
		}
	}
	if len(systemTexts) > 0 {
		systemText := strings.Join(systemTexts, "\n\n")
		if cache {
			system = []map[string]any{{
				"type":          "text",
				"text":          systemText,
				"cache_control": map[string]any{"type": "ephemeral"},
			}}
		} else {
			system = systemText
		}
	}
	if cache {
		for i := len(pending) - 1; i >= 0; i-- {
			if pending[i]["role"] != "user" {
				continue
			}
			blocks, _ := pending[i]["content"].([]map[string]any)
			if len(blocks) > 0 {
				last := blocks[len(blocks)-1]
				last["cache_control"] = map[string]any{"type": "ephemeral"}
				blocks[len(blocks)-1] = last
				pending[i]["content"] = blocks
			}
			break
		}
	}
	return system, pending, nil
}

func (c *AnthropicClient) buildAnthropicPayload(req *ChatRequest) (map[string]any, error) {
	modelName := req.Model
	if modelName == "" {
		modelName = c.provider.Name
	}
	system, messages, err := c.buildMessages(req)
	if err != nil {
		return nil, err
	}
	maxTokens := 4096
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		maxTokens = *req.MaxTokens
	}
	payload := map[string]any{
		"model":      modelName,
		"max_tokens": maxTokens,
		"messages":   messages,
	}
	if system != nil {
		payload["system"] = system
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.Parameters
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tool := map[string]any{
				"name":         t.Name,
				"input_schema": schema,
			}
			if t.Description != "" {
				tool["description"] = t.Description
			}
			tools = append(tools, tool)
		}
		payload["tools"] = tools
		if req.ToolChoice != "" {
			payload["tool_choice"] = anthropicToolChoice(req.ToolChoice)
		}
	}
	for k, v := range req.ExtraBody {
		payload[k] = v
	}
	// Anthropic 流式不是必需能力：ForceStream 时降级为非流式（内部聚合语义一致）。
	return payload, nil
}

func anthropicToolChoice(choice string) map[string]any {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "auto":
		return map[string]any{"type": "auto"}
	case "any", "required":
		return map[string]any{"type": "any"}
	case "none":
		return map[string]any{"type": "none"}
	case "":
		return map[string]any{"type": "auto"}
	default:
		name := choice
		if strings.HasPrefix(strings.ToLower(name), "tool:") {
			name = name[len("tool:"):]
		}
		return map[string]any{"type": "tool", "name": name}
	}
}

func mapAnthropicErrorType(typ string, status int) ErrorKind {
	t := strings.ToLower(strings.TrimSpace(typ))
	switch {
	case strings.Contains(t, "rate_limit"):
		return ErrRateLimit
	case strings.Contains(t, "overloaded"):
		return ErrOverloaded
	case strings.Contains(t, "authentication"), strings.Contains(t, "permission"):
		return ErrAuth
	case strings.Contains(t, "invalid_request"), strings.Contains(t, "not_found"), strings.Contains(t, "request_too_large"):
		return ErrBadRequest
	case strings.Contains(t, "timeout"):
		return ErrTimeout
	case strings.Contains(t, "api_error"), strings.Contains(t, "internal_server"):
		return ErrServer
	}
	if status > 0 {
		return classifyStatus(status)
	}
	return ErrServer
}

func parseAnthropicHTTPError(provider string, status int, h http.Header, body []byte) *Error {
	var parsed struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := ""
	typ := ""
	if err := json.Unmarshal(body, &parsed); err == nil {
		typ = parsed.Error.Type
		msg = parsed.Error.Message
	}
	if msg == "" {
		msg = truncateBody(body)
	}
	kind := mapAnthropicErrorType(typ, status)
	return &Error{
		Kind:       kind,
		Provider:   provider,
		StatusCode: status,
		Message:    msg,
		RetryAfter: parseRetryAfter(h, time.Now()),
	}
}

type anthropicResponse struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Role    string `json:"role"`
	Model   string `json:"model"`
	Content []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// Chat 发起一次 Messages API 对话请求。
func (c *AnthropicClient) Chat(req *ChatRequest) (*ChatResponse, error) {
	if req == nil {
		req = &ChatRequest{}
	}
	payload, err := c.buildAnthropicPayload(req)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "序列化请求失败", Err: err}
	}
	start := time.Now()
	u := c.endpoint("/messages")
	build := func(rctx context.Context, key string) (*http.Request, error) {
		return c.buildRequest(rctx, http.MethodPost, u, data, key, true)
	}
	raw, err := doBufferedRequestParse(reqContext(req), c.provider, c.http, c.pool, build, parseAnthropicHTTPError)
	if err != nil {
		return nil, err
	}
	var parsed anthropicResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &Error{Kind: ErrUnknown, Provider: c.provider.Name, Message: "解析 Anthropic 响应失败", Err: err}
	}
	if parsed.Error != nil {
		return nil, &Error{
			Kind:     mapAnthropicErrorType(parsed.Error.Type, 0),
			Provider: c.provider.Name,
			Message:  parsed.Error.Message,
		}
	}
	resp := &ChatResponse{
		Model:        parsed.Model,
		Provider:     c.provider.Name,
		ResponseID:   parsed.ID,
		FinishReason: parsed.StopReason,
		Latency:      time.Since(start),
		Raw:          raw,
	}
	var text, reasoning strings.Builder
	for _, block := range parsed.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "thinking":
			if block.Thinking != "" {
				if reasoning.Len() > 0 {
					reasoning.WriteString("\n")
				}
				reasoning.WriteString(block.Thinking)
			}
		case "tool_use":
			args := block.Input
			if len(bytes.TrimSpace(args)) == 0 {
				args = json.RawMessage("{}")
			}
			resp.ToolCalls = append(resp.ToolCalls, ToolCall{
				ID:        block.ID,
				Name:      block.Name,
				Arguments: args,
			})
		}
	}
	resp.Content = text.String()
	resp.Reasoning = reasoning.String()
	resp.Reasoning += extractThinkTag(resp.Content)
	resp.Content = stripThinkTag(resp.Content)

	promptTokens := parsed.Usage.InputTokens + parsed.Usage.CacheReadInputTokens + parsed.Usage.CacheCreationInputTokens
	cacheHit := parsed.Usage.CacheReadInputTokens
	resp.Usage = Usage{
		PromptTokens:     promptTokens,
		CompletionTokens: parsed.Usage.OutputTokens,
		TotalTokens:      promptTokens + parsed.Usage.OutputTokens,
		CacheHitTokens:   cacheHit,
		CacheMissTokens:  promptTokens - cacheHit,
		CacheReported:    cacheHit > 0 || parsed.Usage.CacheCreationInputTokens > 0,
	}
	return resp, nil
}

// Embed 明确不支持。
func (c *AnthropicClient) Embed(texts []string) ([][]float32, error) {
	return nil, &Error{
		Kind:     ErrBadRequest,
		Provider: c.provider.Name,
		Message:  "Anthropic Messages 协议不支持 embeddings 接口",
	}
}

// ListModels 调 /v1/models 探测可用模型。
func (c *AnthropicClient) ListModels() ([]string, error) {
	u := c.endpoint("/models")
	build := func(ctx context.Context, key string) (*http.Request, error) {
		return c.buildRequest(ctx, http.MethodGet, u, nil, key, false)
	}
	body, err := doBufferedRequestParse(context.Background(), c.provider, c.http, c.pool, build, parseAnthropicHTTPError)
	if err != nil {
		return nil, err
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
		if d.ID != "" {
			names = append(names, d.ID)
		}
	}
	return names, nil
}
