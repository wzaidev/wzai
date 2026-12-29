package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenAIChatStreamAggregatesContentReasoningToolsUsage(t *testing.T) {
	var sentBody map[string]any
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		sentBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		write := func(s string) {
			_, _ = io.WriteString(w, s)
			if flusher != nil {
				flusher.Flush()
			}
		}
		write("data: {\"id\":\"stream-1\",\"model\":\"gpt-stream\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hel\"}}]}\n\n")
		write("data: {\"id\":\"stream-1\",\"model\":\"gpt-stream\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\",\"reasoning_content\":\"think \"}}]}\n\n")
		write("data: {\"id\":\"stream-1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"more\"}}]}\n\n")
		write("data: {\"id\":\"stream-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"get_\",\"arguments\":\"{\\\"a\\\":\"}}]}}]}\n\n")
		write("data: {\"id\":\"stream-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"weather\",\"arguments\":\"1}\"}},{\"index\":1,\"id\":\"call-2\",\"type\":\"function\",\"function\":{\"name\":\"other\",\"arguments\":\"{}\"}}]}}]}\n\n")
		write("data: {\"id\":\"stream-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		write("data: {\"id\":\"stream-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15,\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\n")
		write("data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	client := NewOpenAIClient(baseProvider("p-stream", srv.URL))
	var contentDeltas, reasoningDeltas []string
	resp, err := client.Chat(&ChatRequest{
		Model:       "gpt-stream",
		ForceStream: true,
		Messages:    []ContentMessage{UserText("hi")},
		OnDelta: func(c, r string) {
			if c != "" {
				contentDeltas = append(contentDeltas, c)
			}
			if r != "" {
				reasoningDeltas = append(reasoningDeltas, r)
			}
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "Hello", resp.Content)
	assert.Equal(t, "think more", resp.Reasoning)
	assert.Equal(t, "stream-1", resp.ResponseID)
	assert.Equal(t, "gpt-stream", resp.Model)
	assert.Equal(t, "tool_calls", resp.FinishReason)
	assert.Equal(t, []string{"Hel", "lo"}, contentDeltas)
	assert.Equal(t, []string{"think ", "more"}, reasoningDeltas)
	require.Len(t, resp.ToolCalls, 2)
	assert.Equal(t, "call-1", resp.ToolCalls[0].ID)
	assert.Equal(t, "get_weather", resp.ToolCalls[0].Name)
	assert.JSONEq(t, `{"a":1}`, string(resp.ToolCalls[0].Arguments))
	assert.Equal(t, "call-2", resp.ToolCalls[1].ID)
	assert.Equal(t, "other", resp.ToolCalls[1].Name)
	assert.JSONEq(t, `{}`, string(resp.ToolCalls[1].Arguments))
	assert.Equal(t, 10, resp.Usage.PromptTokens)
	assert.Equal(t, 5, resp.Usage.CompletionTokens)
	assert.Equal(t, 15, resp.Usage.TotalTokens)
	assert.Equal(t, 4, resp.Usage.CacheHitTokens)
	assert.Equal(t, 6, resp.Usage.CacheMissTokens)
	assert.True(t, resp.Usage.CacheReported)
	assert.NotEmpty(t, resp.Raw)
	assert.NotZero(t, resp.Latency)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, true, sentBody["stream"])
	opts, ok := sentBody["stream_options"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, opts["include_usage"])
}

func TestOpenAIChatStreamMultilineAndNoBlankSeparator(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"A\"}}]}\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"B\"}}]}\n")
		_, _ = io.WriteString(w, "data: [DONE]\n")
	}))
	t.Cleanup(srv.Close)
	client := NewOpenAIClient(baseProvider("p", srv.URL))
	resp, err := client.Chat(&ChatRequest{ForceStream: true, Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "AB", resp.Content)
}

func TestOpenAIChatStreamErrorEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"too many requests\",\"type\":\"rate_limit_error\"}}\n\n")
	}))
	t.Cleanup(srv.Close)
	client := NewOpenAIClient(baseProvider("p", srv.URL))
	_, err := client.Chat(&ChatRequest{ForceStream: true, Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	var llmErr *Error
	require.True(t, errors.As(err, &llmErr))
	assert.Equal(t, ErrRateLimit, llmErr.Kind)
	assert.Contains(t, llmErr.Message, "too many requests")
}

func TestOpenAIChatStreamIdleTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"A\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	p := baseProvider("p-idle", srv.URL)
	p.StreamIdleTimeout = 1
	p.Timeout = 5
	client := NewOpenAIClient(p)
	start := time.Now()
	_, err := client.Chat(&ChatRequest{ForceStream: true, Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	var llmErr *Error
	require.True(t, errors.As(err, &llmErr))
	assert.Equal(t, ErrTimeout, llmErr.Kind)
	assert.Less(t, time.Since(start), 2500*time.Millisecond)
}

func TestOpenAIChatStreamCanceledByContextIsCanceled(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case arrived <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	p := baseProvider("p-cancel", srv.URL)
	p.StreamIdleTimeout = 10
	client := NewOpenAIClient(p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.Chat(&ChatRequest{ReqCtx: ctx, ForceStream: true, Messages: []ContentMessage{UserText("hi")}})
		done <- err
	}()
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not arrive")
	}
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
		var llmErr *Error
		require.True(t, errors.As(err, &llmErr))
		assert.Equal(t, ErrCanceled, llmErr.Kind)
	case <-time.After(2 * time.Second):
		t.Fatal("canceled stream did not return promptly")
	}
}

func TestManagerForceStreamModeEnablesStreaming(t *testing.T) {
	var gotStream bool
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		gotStream, _ = body["stream"].(bool)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"fx\",\"model\":\"mx\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"streamed\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p-fs", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5,
		}},
		Models: []config.ModelInfo{{
			Name: "m-fs", ModelIdentifier: "mx", ModelType: "llm", APIProvider: "p-fs", ForceStreamMode: true,
		}},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m-fs"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	var deltas []string
	resp, _, err := m.Complete("replyer", &ChatRequest{
		Messages: []ContentMessage{UserText("hi")},
		OnDelta:  func(c, r string) { deltas = append(deltas, c+r) },
	})
	require.NoError(t, err)
	assert.Equal(t, "streamed", resp.Content)
	assert.Equal(t, []string{"streamed"}, deltas)
	mu.Lock()
	assert.True(t, gotStream)
	mu.Unlock()
}

func TestManagerProviderForceStreamModeEnablesStreaming(t *testing.T) {
	var gotStream bool
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		gotStream, _ = body["stream"].(bool)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok-p\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p-fs2", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone,
			MaxRetry: 1, Timeout: 5, ForceStreamMode: true,
		}},
		Models: []config.ModelInfo{{Name: "m-fs2", ModelIdentifier: "mx", ModelType: "llm", APIProvider: "p-fs2"}},
		ModelTaskConfig: config.ModelTaskConfig{
			Utils: config.TaskConfig{ModelList: []string{"m-fs2"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	resp, _, err := m.Complete("utils", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "ok-p", resp.Content)
	mu.Lock()
	assert.True(t, gotStream)
	mu.Unlock()
}
