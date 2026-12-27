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

// GeminiClient 实现 Google Gemini 原生 generateContent 协议。
type GeminiClient struct {
	provider config.APIProvider
	http     *http.Client
}

// NewGeminiClient 依据提供方配置创建 Gemini 客户端。
func NewGeminiClient(provider config.APIProvider) *GeminiClient {
	timeout := time.Duration(provider.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &GeminiClient{provider: provider, http: &http.Client{Timeout: timeout}}
}

// Name 返回客户端类型。
func (c *GeminiClient) Name() string { return "gemini" }

func (c *GeminiClient) baseURL() string {
	if c.provider.BaseURL != "" {
		return strings.TrimRight(c.provider.BaseURL, "/")
	}
	return "https://generativelanguage.googleapis.com/v1beta"
}

// Chat 通过 generateContent 发起调用。
func (c *GeminiClient) Chat(req *ChatRequest) (*ChatResponse, error) {
	var systemParts []map[string]any
	contents := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		if m.Role == RoleSystem {
			for _, p := range m.Parts {
				if p.Kind == PartText {
					systemParts = append(systemParts, map[string]any{"text": p.Text})
				}
			}
			continue
		}
		role := "user"
		if m.Role == RoleAssistant {
			role = "model"
		}
		parts := make([]map[string]any, 0, len(m.Parts))
		for _, p := range m.Parts {
			switch p.Kind {
			case PartText:
				parts = append(parts, map[string]any{"text": p.Text})
			case PartImage:
				if p.Base64 != "" {
					parts = append(parts, map[string]any{"inline_data": map[string]any{
						"mime_type": defaultString(p.MimeType, "image/jpeg"), "data": p.Base64,
					}})
				} else if p.URL != "" {
					parts = append(parts, map[string]any{"file_data": map[string]any{"file_uri": p.URL, "mime_type": p.MimeType}})
				}
			}
		}
		contents = append(contents, map[string]any{"role": role, "parts": parts})
	}

	payload := map[string]any{"contents": contents}
	if len(systemParts) > 0 {
		payload["system_instruction"] = map[string]any{"parts": systemParts}
	}
	genCfg := map[string]any{}
	if req.Temperature != nil {
		genCfg["temperature"] = *req.Temperature
	}
	if req.MaxTokens != nil {
		genCfg["max_output_tokens"] = *req.MaxTokens
	}
	if req.ResponseFormat != nil && req.ResponseFormat.Type != "" && req.ResponseFormat.Type != "text" {
		genCfg["response_mime_type"] = "application/json"
	}
	if len(genCfg) > 0 {
		payload["generationConfig"] = genCfg
	}
	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, map[string]any{
				"name": t.Name, "description": t.Description, "parameters": t.Parameters,
			})
		}
		payload["tools"] = []map[string]any{{"function_declarations": decls}}
	}

	// 请求模型：req.Model（model_identifier）优先，回退提供方名。
	geminiModel := req.Model
	if geminiModel == "" {
		geminiModel = c.provider.Name
	}
	u := c.baseURL() + "/models/" + geminiModel + ":generateContent"
	if c.provider.AuthType != config.AuthNone {
		u += "?key=" + url.QueryEscape(c.provider.APIKey)
	}
	start := time.Now()
	raw, err := c.post(reqContext(req), u, payload)
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text         string `json:"text"`
					FunctionCall *struct {
						Name string         `json:"name"`
						Args map[string]any `json:"args"`
					} `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount        int `json:"promptTokenCount"`
			CandidatesTokenCount    int `json:"candidatesTokenCount"`
			TotalTokenCount         int `json:"totalTokenCount"`
			CachedContentTokenCount int `json:"cachedContentTokenCount"`
		} `json:"usageMetadata"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &Error{Kind: ErrUnknown, Provider: c.provider.Name, Message: "解析 Gemini 响应失败", Err: err}
	}
	if parsed.Error != nil {
		return nil, &Error{Kind: ErrServer, Provider: c.provider.Name, Message: parsed.Error.Message}
	}
	if len(parsed.Candidates) == 0 {
		return nil, &Error{Kind: ErrServer, Provider: c.provider.Name, Message: "Gemini 响应没有 candidates"}
	}

	resp := &ChatResponse{
		Model: c.provider.Name, Provider: c.provider.Name,
		FinishReason: parsed.Candidates[0].FinishReason,
		Latency:      time.Since(start), Raw: raw,
	}
	var text, reasoning strings.Builder
	for _, part := range parsed.Candidates[0].Content.Parts {
		if part.Text != "" {
			text.WriteString(part.Text)
		}
		if part.FunctionCall != nil {
			args, _ := json.Marshal(part.FunctionCall.Args)
			resp.ToolCalls = append(resp.ToolCalls, ToolCall{ID: part.FunctionCall.Name, Name: part.FunctionCall.Name, Arguments: args})
		}
	}
	resp.Content = stripThinkTag(text.String())
	reasoning.WriteString(extractThinkTag(text.String()))
	resp.Reasoning = reasoning.String()
	resp.Usage = Usage{
		PromptTokens:     parsed.UsageMetadata.PromptTokenCount,
		CompletionTokens: parsed.UsageMetadata.CandidatesTokenCount,
		TotalTokens:      parsed.UsageMetadata.TotalTokenCount,
		CacheHitTokens:   parsed.UsageMetadata.CachedContentTokenCount,
		CacheReported:    parsed.UsageMetadata.CachedContentTokenCount > 0,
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
func (c *GeminiClient) post(ctx context.Context, u string, payload any) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "序列化请求失败", Err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "构造请求失败", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range c.provider.DefaultHeaders {
		req.Header.Set(k, v)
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

// Embed 通过 embedContent 生成嵌入。
func (c *GeminiClient) Embed(texts []string) ([][]float32, error) {
	return c.EmbedModel("", texts)
}

// EmbedModel 用指定模型标识生成嵌入；model 为空时回退提供方名。
func (c *GeminiClient) EmbedModel(model string, texts []string) ([][]float32, error) {
	if model == "" {
		model = c.provider.Name
	}
	out := make([][]float32, 0, len(texts))
	for _, text := range texts {
		payload := map[string]any{"content": map[string]any{"parts": []map[string]any{{"text": text}}}}
		u := c.baseURL() + "/models/" + model + ":embedContent"
		if c.provider.AuthType != config.AuthNone {
			u += "?key=" + url.QueryEscape(c.provider.APIKey)
		}
		raw, err := c.post(context.Background(), u, payload)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Embedding struct {
				Values []float32 `json:"values"`
			} `json:"embedding"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, &Error{Kind: ErrUnknown, Provider: c.provider.Name, Message: "解析嵌入响应失败", Err: err}
		}
		out = append(out, parsed.Embedding.Values)
	}
	return out, nil
}

// ListModels 探测 Gemini 可用模型。
func (c *GeminiClient) ListModels() ([]string, error) {
	u := c.baseURL() + "/models"
	if c.provider.AuthType != config.AuthNone {
		u += "?key=" + url.QueryEscape(c.provider.APIKey)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "构造请求失败", Err: err}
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
	var parsed struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, &Error{Kind: ErrUnknown, Provider: c.provider.Name, Message: "解析模型列表失败", Err: err}
	}
	names := make([]string, 0, len(parsed.Models))
	for _, m := range parsed.Models {
		names = append(names, strings.TrimPrefix(m.Name, "models/"))
	}
	return names, nil
}
