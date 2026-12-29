package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

type openAIStreamUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type openAIStreamToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIStreamChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string                      `json:"role"`
			Content          *string                     `json:"content"`
			ReasoningContent *string                     `json:"reasoning_content"`
			Reasoning        *string                     `json:"reasoning"`
			ToolCalls        []openAIStreamToolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIStreamUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}

type idleResetReader struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (r *idleResetReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 && r.timer != nil && r.idle > 0 {
		r.timer.Stop()
		r.timer.Reset(r.idle)
	}
	return n, err
}

func streamErrorFromMessage(provider, msg, typ string, status int, h http.Header) *Error {
	combined := strings.ToLower(typ + " " + msg)
	kind := ErrServer
	switch {
	case strings.Contains(combined, "rate_limit") || strings.Contains(combined, "rate limit") ||
		strings.Contains(combined, "too many requests") || strings.Contains(combined, "quota"):
		kind = ErrRateLimit
	case strings.Contains(combined, "overload"):
		kind = ErrOverloaded
	case strings.Contains(combined, "authentication") || strings.Contains(combined, "invalid_api_key") ||
		strings.Contains(combined, "unauthorized") || strings.Contains(combined, "permission"):
		kind = ErrAuth
	case strings.Contains(combined, "invalid_request") || strings.Contains(combined, "context_length") ||
		strings.Contains(combined, "bad request"):
		kind = ErrBadRequest
	case strings.Contains(combined, "timeout"):
		kind = ErrTimeout
	}
	if status >= 400 {
		kind = classifyStatus(status)
	}
	if msg == "" {
		msg = typ
	}
	if msg == "" {
		msg = "流式响应返回错误"
	}
	return &Error{
		Kind:       kind,
		Provider:   provider,
		StatusCode: status,
		Message:    msg,
		RetryAfter: parseRetryAfter(h, time.Now()),
	}
}

func (c *OpenAIClient) chatStream(req *ChatRequest, body openAIRequest, start time.Time) (*ChatResponse, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, &Error{Kind: ErrBadRequest, Provider: c.provider.Name, Message: "序列化请求失败", Err: err}
	}
	baseCtx := reqContext(req)
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	idle := time.Duration(c.provider.StreamIdleTimeout) * time.Second
	if idle <= 0 {
		idle = 60 * time.Second
	}
	var idleFired atomic.Bool
	timer := time.AfterFunc(idle, func() {
		idleFired.Store(true)
		cancel()
	})
	defer timer.Stop()

	// 流式调用禁用 http.Client.Timeout（整请求超时），改用空闲超时 + ctx 控制。
	streamHTTP := *c.http
	streamHTTP.Timeout = 0
	u := c.endpoint("/chat/completions")
	build := func(rctx context.Context, key string) (*http.Request, error) {
		return c.buildRequest(rctx, http.MethodPost, u, data, key, true)
	}
	resp, keyIdx, err := doHTTPWithKeyRotation(ctx, c.provider, &streamHTTP, c.pool, build)
	if err != nil {
		if idleFired.Load() {
			return nil, &Error{Kind: ErrTimeout, Provider: c.provider.Name, Message: "流式响应空闲超时"}
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	markStreamError := func(llmErr *Error) {
		if c.pool != nil && isKeyLevelError(llmErr) {
			cd := llmErr.RetryAfter
			if cd <= 0 {
				cd = c.pool.DefaultCooldown()
			}
			c.pool.MarkFailure(keyIdx, cd)
		}
	}

	timer.Stop()
	timer.Reset(idle)
	idleBody := &idleResetReader{r: resp.Body, timer: timer, idle: idle}
	var rawBuf bytes.Buffer
	br := bufio.NewReader(io.TeeReader(idleBody, &rawBuf))

	readErr := func(e error) error {
		if idleFired.Load() {
			return &Error{Kind: ErrTimeout, Provider: c.provider.Name, Message: "流式响应空闲超时"}
		}
		if baseCtx.Err() != nil {
			return ctxError(c.provider.Name, baseCtx.Err())
		}
		if ctx.Err() != nil {
			return ctxError(c.provider.Name, ctx.Err())
		}
		if errors.Is(e, context.Canceled) {
			return &Error{Kind: ErrCanceled, Provider: c.provider.Name, Message: "流式响应被取消", Err: e}
		}
		if errors.Is(e, context.DeadlineExceeded) {
			return &Error{Kind: ErrTimeout, Provider: c.provider.Name, Message: "流式响应超时", Err: e}
		}
		return &Error{Kind: ErrNetwork, Provider: c.provider.Name, Message: "读取流式响应失败", Err: e}
	}

	type toolAcc struct {
		id   string
		name string
		args strings.Builder
	}
	tools := map[int]*toolAcc{}
	var contentBuf, reasoningBuf strings.Builder
	var respID, modelID, finishReason string
	var usage Usage
	var gotUsage bool
	firstDeltaSeen := false

	handlePayload := func(payload, event string) error {
		payload = strings.TrimSpace(payload)
		if payload == "" {
			return nil
		}
		if payload == "[DONE]" {
			return nil
		}
		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			if event == "error" {
				llmErr := streamErrorFromMessage(c.provider.Name, payload, "error", 0, resp.Header)
				markStreamError(llmErr)
				return llmErr
			}
			return &Error{Kind: ErrUnknown, Provider: c.provider.Name, Message: "解析流式响应失败", Err: err}
		}
		if chunk.Error != nil {
			llmErr := streamErrorFromMessage(c.provider.Name, chunk.Error.Message, chunk.Error.Type, 0, resp.Header)
			markStreamError(llmErr)
			return llmErr
		}
		if event == "error" {
			llmErr := streamErrorFromMessage(c.provider.Name, payload, "error", 0, resp.Header)
			markStreamError(llmErr)
			return llmErr
		}
		if chunk.ID != "" && respID == "" {
			respID = chunk.ID
		}
		if chunk.Model != "" && modelID == "" {
			modelID = chunk.Model
		}
		if chunk.Usage != nil {
			gotUsage = true
			usage = Usage{
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
				TotalTokens:      chunk.Usage.TotalTokens,
				CacheHitTokens:   chunk.Usage.PromptTokensDetails.CachedTokens,
				CacheReported:    chunk.Usage.PromptTokensDetails.CachedTokens > 0,
			}
			usage.CacheMissTokens = usage.PromptTokens - usage.CacheHitTokens
		}
		for _, choice := range chunk.Choices {
			delta := choice.Delta
			contentDelta := ""
			if delta.Content != nil {
				contentDelta = *delta.Content
			}
			reasoningDelta := ""
			if delta.ReasoningContent != nil && *delta.ReasoningContent != "" {
				reasoningDelta = *delta.ReasoningContent
			} else if delta.Reasoning != nil {
				reasoningDelta = *delta.Reasoning
			}
			if contentDelta != "" {
				contentBuf.WriteString(contentDelta)
			}
			if reasoningDelta != "" {
				reasoningBuf.WriteString(reasoningDelta)
			}
			for _, tc := range delta.ToolCalls {
				acc := tools[tc.Index]
				if acc == nil {
					acc = &toolAcc{}
					tools[tc.Index] = acc
				}
				if tc.ID != "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" {
					acc.name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					acc.args.WriteString(tc.Function.Arguments)
				}
			}
			hasDelta := contentDelta != "" || reasoningDelta != "" || len(delta.ToolCalls) > 0
			if hasDelta {
				if !firstDeltaSeen {
					firstDeltaSeen = true
					if req.onFirstDelta != nil {
						req.onFirstDelta()
					}
				}
				if req.OnDelta != nil && (contentDelta != "" || reasoningDelta != "") {
					req.OnDelta(contentDelta, reasoningDelta)
				}
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finishReason = *choice.FinishReason
			}
		}
		return nil
	}

	var dataLines []string
	eventName := ""
	flush := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			return nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		ev := eventName
		eventName = ""
		return handlePayload(payload, ev)
	}

	for {
		line, rerr := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case trimmed == "":
				if ferr := flush(); ferr != nil {
					return nil, ferr
				}
			case strings.HasPrefix(trimmed, ":"):
				// SSE 注释/心跳
			case strings.HasPrefix(trimmed, "event:"):
				eventName = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			case strings.HasPrefix(trimmed, "data:"):
				val := strings.TrimPrefix(trimmed, "data:")
				if strings.HasPrefix(val, " ") {
					val = val[1:]
				}
				// 容忍缺少空行分隔的事件流：若上一条 data 已是完整 JSON/[DONE]，先派发。
				if len(dataLines) > 0 {
					joined := strings.Join(dataLines, "\n")
					if strings.TrimSpace(joined) == "[DONE]" || json.Valid([]byte(joined)) {
						if ferr := flush(); ferr != nil {
							return nil, ferr
						}
					}
				}
				dataLines = append(dataLines, val)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				if ferr := flush(); ferr != nil {
					return nil, ferr
				}
				break
			}
			return nil, readErr(rerr)
		}
	}

	if c.pool != nil {
		c.pool.MarkSuccess(keyIdx)
	}

	respOut := &ChatResponse{
		Model:        modelID,
		Provider:     c.provider.Name,
		ResponseID:   respID,
		FinishReason: finishReason,
		Latency:      time.Since(start),
		Raw:          rawBuf.Bytes(),
	}
	respOut.Content = contentBuf.String()
	respOut.Reasoning = reasoningBuf.String()
	respOut.Reasoning += extractThinkTag(respOut.Content)
	respOut.Content = stripThinkTag(respOut.Content)
	if gotUsage {
		respOut.Usage = usage
	}
	indices := make([]int, 0, len(tools))
	for idx := range tools {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		acc := tools[idx]
		respOut.ToolCalls = append(respOut.ToolCalls, ToolCall{
			ID:        acc.id,
			Name:      acc.name,
			Arguments: json.RawMessage(acc.args.String()),
		})
	}
	return respOut, nil
}
