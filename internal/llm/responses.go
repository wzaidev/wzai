package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// ResponsesClient 实现 OpenAI Responses API 协议。
type ResponsesClient struct {
	provider config.APIProvider
	http     *http.Client
}

// NewResponsesClient 依据提供方配置创建 Responses 客户端。
func NewResponsesClient(provider config.APIProvider) *ResponsesClient {
	timeout := time.Duration(provider.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &ResponsesClient{provider: provider, http: &http.Client{Timeout: timeout}}
}

// Name 返回客户端类型。
func (c *ResponsesClient) Name() string { return "openai_responses" }

func (c *ResponsesClient) endpoint(path string) string {
	base := strings.TrimRight(c.provider.BaseURL, "/")
	if strings.HasSuffix(base, "/v1") {
		return base + path
	}
	return base + "/v1" + path
}

func (c *ResponsesClient) applyAuth(req *http.Request, query url.Values) {
	switch c.provider.AuthType {
	case config.AuthNone:
	case config.AuthHeader:
		value := c.provider.APIKey
		if c.provider.AuthHeaderPrefix != "" {
			value = c.provider.AuthHeaderPrefix + " " + c.provider.APIKey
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
}

// Chat 通过 Responses API 发起调用。
func (c *ResponsesClient) Chat(req *ChatRequest) (*ChatResponse, error) {
	input := make([]map[string]any, 0, len(req.Messages))
	var instructions strings.Builder
	for _, m := range req.Messages {
		if m.Role == RoleSystem {
			instructions.WriteString(m.Text())
			instructions.WriteString("\n")
			continue
		}
		content := make([]map[string]any, 0, len(m.Parts))
		for _, p := range m.Parts {
			switch p.Kind {
			case PartText:
				content = append(content, map[string]any{"type": "input_text", "text": p.Text})
			case PartImage:
				u := p.URL
				if u == "" && p.Base64 != "" {
					u = "data:" + defaultString(p.MimeType, "image/jpeg") + ";base64," + p.Base64
				}
				content = append(content, map[string]any{"type": "input_image", "image_url": u})
			}
		}
		input = append(input, map[string]any{"role": string(m.Role), "content": content})
	}

	payload := map[string]any{"model": defaultString(req.Model, c.provider.Name), "input": input}
	if instructions.Len() > 0 {
		payload["instructions"] = strings.TrimSpace(instructions.String())
	}
	if req.MaxTokens != nil {
		payload["max_output_tokens"] = *req.MaxTokens
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type": "function", "name": t.Name, "description": t.Description, "parameters": t.Parameters,
			})
		}
		payload["tools"] = tools
	}

	start := time.Now()
	raw, err := c.post(reqContext(req), c.endpoint("/responses"), payload)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		ID         string `json:"id"`
		Model      string `json:"model"`
		OutputText string `json:"output_text"`
		Output     []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			TotalTokens        int `json:"total_tokens"`
			InputTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &Error{Kind: ErrUnknown, Provider: c.provider.Name, Message: "解析 Responses 响应失败", Err: err}
	}
	if parsed.Error != nil {
		return nil, &Error{Kind: ErrServer, Provider: c.provider.Name, Message: parsed.Error.Message}
	}
	resp := &ChatResponse{
		Model: parsed.Model, Provider: c.provider.Name, ResponseID: parsed.ID,
		Latency: time.Since(start), Raw: raw,
	}
	resp.Content = parsed.OutputText
	if resp.Content == "" {
		var b strings.Builder
		for _, item := range parsed.Output {
			for _, part := range item.Content {
				if part.Type == "output_text" {
					b.WriteString(part.Text)
				}
			}
		}
		resp.Content = b.String()
	}
	resp.Usage = Usage{
		PromptTokens: parsed.Usage.InputTokens, CompletionTokens: parsed.Usage.OutputTokens,
		TotalTokens: parsed.Usage.TotalTokens, CacheHitTokens: parsed.Usage.InputTokensDetails.CachedTokens,
	}
	resp.Usage.CacheMissTokens = resp.Usage.PromptTokens - resp.Usage.CacheHitTokens
	return resp, nil
}

// post 发一次 POST 请求。
//
// ⚠️ ctx 必须真的用上（`http.NewRequestWithContext`）：
// `Request.ReqCtx` 的契约写的是「硬超时/取消从此传导到 HTTP 层」——
// 之前这里用的是 `http.NewRequest`（**不带 ctx**）⇒
// 运行期的取消与硬超时**根本到不了在途的 HTTP 请求**，
// 于是「用户按了停止，模型还在烧钱」✗。
func (c *ResponsesClient) post(ctx context.Context, u string, payload any) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "序列化请求失败", Err: err}
	}
	query := url.Values{}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "构造请求失败", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyAuth(req, query)
	if len(query) > 0 {
		req.URL.RawQuery = query.Encode()
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, &Error{Kind: ErrCanceled, Provider: c.provider.Name, Message: "请求被取消", Err: err}
		}
		return nil, &Error{Kind: ErrNetwork, Provider: c.provider.Name, Message: "请求失败", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, &Error{Kind: classifyStatus(resp.StatusCode), Provider: c.provider.Name, StatusCode: resp.StatusCode, Message: truncateBody(body)}
	}
	return body, nil
}

// Embed 通过 Responses 提供方的 embeddings 端点生成嵌入。
func (c *ResponsesClient) Embed(texts []string) ([][]float32, error) {
	delegate := NewOpenAIClient(c.provider)
	delegate.provider.BaseURL = c.provider.BaseURL
	return delegate.Embed(texts)
}

// ListModels 探测提供方可用模型。
func (c *ResponsesClient) ListModels() ([]string, error) {
	delegate := NewOpenAIClient(c.provider)
	return delegate.ListModels()
}

func defaultString(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
