package llm

import (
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

func anthropicTestProvider(name, baseURL string, keys ...string) config.APIProvider {
	key := ""
	var extra []string
	if len(keys) > 0 {
		key = keys[0]
		extra = keys[1:]
	}
	return config.APIProvider{
		Name: name, BaseURL: baseURL, APIKey: key, APIKeys: extra,
		ClientType: "anthropic", AuthType: config.AuthHeader, AuthHeaderName: "x-api-key",
		Timeout: 5, MaxRetry: 1,
	}
}

func TestAnthropicDefaultEndpointAndHeaders(t *testing.T) {
	c := NewAnthropicClient(config.APIProvider{Name: "a", APIKey: "fake-ant", Timeout: 5})
	assert.Equal(t, "anthropic", c.Name())
	assert.Equal(t, "https://api.anthropic.com/v1/messages", c.endpoint("/messages"))
	assert.Equal(t, "https://api.anthropic.com/v1/models", c.endpoint("/models"))

	c2 := NewAnthropicClient(config.APIProvider{Name: "a", BaseURL: "http://example.test/v1", APIKey: "fake-ant", Timeout: 5})
	assert.Equal(t, "http://example.test/v1/messages", c2.endpoint("/messages"))
	c3 := NewAnthropicClient(config.APIProvider{Name: "a", BaseURL: "http://example.test/v1/messages", APIKey: "fake-ant", Timeout: 5})
	assert.Equal(t, "http://example.test/v1/messages", c3.endpoint("/messages"))
}

func TestAnthropicChatRequestAndResponse(t *testing.T) {
	var gotPath string
	var gotHeaders http.Header
	var gotBody map[string]any
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		gotBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_1","type":"message","role":"assistant","model":"claude-test",
			"content":[
				{"type":"thinking","thinking":"step by step"},
				{"type":"text","text":"answer"},
				{"type":"tool_use","id":"toolu_1","name":"weather","input":{"city":"Beijing"}}
			],
			"stop_reason":"tool_use",
			"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}
		}`)
	}))
	t.Cleanup(srv.Close)

	p := anthropicTestProvider("anth", srv.URL, "fake-ant-key")
	p.DefaultHeaders = map[string]string{"X-Extra": "v"}
	p.Organization = "org-1"
	p.DefaultQuery = map[string]string{"beta": "1"}
	client := NewAnthropicClient(p)

	maxTokens := 128
	temp := 0.2
	resp, err := client.Chat(&ChatRequest{
		Model:       "claude-test",
		MaxTokens:   &maxTokens,
		Temperature: &temp,
		ToolChoice:  "auto",
		ExtraBody:   map[string]any{"metadata": map[string]any{"source": "test"}},
		Messages: []ContentMessage{
			SystemText("sys prompt"),
			{Role: RoleUser, Parts: []Part{TextPart("hi"), ImageBase64Part("image/png", "AAAA")}},
			{Role: RoleAssistant, Parts: []Part{
				TextPart("calling"),
				{Kind: PartToolCall, ToolCallID: "toolu_1", ToolName: "weather", Arguments: json.RawMessage(`{"city":"Beijing"}`)},
				{Kind: PartReasoning, Text: "old thinking skipped"},
			}},
			{Role: RoleTool, ToolCallID: "toolu_1", Parts: []Part{{Kind: PartToolResult, ToolCallID: "toolu_1", Result: "sunny"}}},
		},
		Tools: []ToolOption{{Name: "weather", Description: "get weather", Parameters: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "answer", resp.Content)
	assert.Equal(t, "step by step", resp.Reasoning)
	assert.Equal(t, "claude-test", resp.Model)
	assert.Equal(t, "msg_1", resp.ResponseID)
	assert.Equal(t, "tool_use", resp.FinishReason)
	require.Len(t, resp.ToolCalls, 1)
	assert.Equal(t, "toolu_1", resp.ToolCalls[0].ID)
	assert.Equal(t, "weather", resp.ToolCalls[0].Name)
	assert.JSONEq(t, `{"city":"Beijing"}`, string(resp.ToolCalls[0].Arguments))
	assert.Equal(t, 15, resp.Usage.PromptTokens)
	assert.Equal(t, 5, resp.Usage.CompletionTokens)
	assert.Equal(t, 20, resp.Usage.TotalTokens)
	assert.Equal(t, 3, resp.Usage.CacheHitTokens)
	assert.Equal(t, 12, resp.Usage.CacheMissTokens)
	assert.True(t, resp.Usage.CacheReported)
	assert.NotEmpty(t, resp.Raw)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "/v1/messages", gotPath)
	assert.Equal(t, "fake-ant-key", gotHeaders.Get("x-api-key"))
	assert.Equal(t, "2023-06-01", gotHeaders.Get("anthropic-version"))
	assert.Equal(t, "v", gotHeaders.Get("X-Extra"))
	assert.Equal(t, "org-1", gotHeaders.Get("anthropic-organization-id"))
	assert.Equal(t, "test", gotBody["metadata"].(map[string]any)["source"])
	assert.Equal(t, "sys prompt", gotBody["system"])
	assert.Equal(t, float64(128), gotBody["max_tokens"])
	assert.InDelta(t, 0.2, gotBody["temperature"], 1e-9)

	tools, ok := gotBody["tools"].([]any)
	require.True(t, ok)
	require.Len(t, tools, 1)
	tool := tools[0].(map[string]any)
	assert.Equal(t, "weather", tool["name"])
	assert.Equal(t, "get weather", tool["description"])
	assert.NotNil(t, tool["input_schema"])
	assert.Equal(t, "auto", gotBody["tool_choice"].(map[string]any)["type"])

	msgs, ok := gotBody["messages"].([]any)
	require.True(t, ok)
	require.Len(t, msgs, 3)
	userMsg := msgs[0].(map[string]any)
	assert.Equal(t, "user", userMsg["role"])
	userBlocks := userMsg["content"].([]any)
	require.Len(t, userBlocks, 2)
	assert.Equal(t, "text", userBlocks[0].(map[string]any)["type"])
	img := userBlocks[1].(map[string]any)
	assert.Equal(t, "image", img["type"])
	src := img["source"].(map[string]any)
	assert.Equal(t, "base64", src["type"])
	assert.Equal(t, "image/png", src["media_type"])
	assert.Equal(t, "AAAA", src["data"])

	assistantMsg := msgs[1].(map[string]any)
	assert.Equal(t, "assistant", assistantMsg["role"])
	asstBlocks := assistantMsg["content"].([]any)
	require.Len(t, asstBlocks, 2, "历史 reasoning 不回传")
	toolUse := asstBlocks[1].(map[string]any)
	assert.Equal(t, "tool_use", toolUse["type"])
	assert.Equal(t, "toolu_1", toolUse["id"])
	assert.Equal(t, "weather", toolUse["name"])
	assert.Equal(t, "Beijing", toolUse["input"].(map[string]any)["city"])

	toolMsg := msgs[2].(map[string]any)
	assert.Equal(t, "user", toolMsg["role"])
	toolBlocks := toolMsg["content"].([]any)
	require.Len(t, toolBlocks, 1)
	tr := toolBlocks[0].(map[string]any)
	assert.Equal(t, "tool_result", tr["type"])
	assert.Equal(t, "toolu_1", tr["tool_use_id"])
	assert.Equal(t, "sunny", tr["content"])
}

func TestAnthropicPromptCachingMarksSystemAndLastUser(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*config.APIProvider)
	}{
		{"prompt_caching", func(p *config.APIProvider) { p.PromptCaching = true }},
		{"anthropic_cache", func(p *config.APIProvider) { p.AnthropicCache = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			}))
			t.Cleanup(srv.Close)
			p := anthropicTestProvider("anth", srv.URL, "fake")
			tc.mod(&p)
			client := NewAnthropicClient(p)
			_, err := client.Chat(&ChatRequest{
				MaxTokens: nil,
				Messages: []ContentMessage{
					SystemText("system cached"),
					UserText("first user"),
					AssistantText("assistant"),
					UserText("last user"),
				},
			})
			require.NoError(t, err)
			sys, ok := body["system"].([]any)
			require.True(t, ok)
			require.Len(t, sys, 1)
			assert.Equal(t, "ephemeral", sys[0].(map[string]any)["cache_control"].(map[string]any)["type"])
			msgs := body["messages"].([]any)
			require.Len(t, msgs, 3)
			firstUserBlocks := msgs[0].(map[string]any)["content"].([]any)
			assert.Nil(t, firstUserBlocks[0].(map[string]any)["cache_control"], "非最后一条 user 不加缓存")
			lastUserBlocks := msgs[2].(map[string]any)["content"].([]any)
			assert.Equal(t, "ephemeral", lastUserBlocks[len(lastUserBlocks)-1].(map[string]any)["cache_control"].(map[string]any)["type"])
			assert.Equal(t, float64(4096), body["max_tokens"], "未传 MaxTokens 时使用合理默认值")
		})
	}
}

func TestAnthropicToolChoiceMapping(t *testing.T) {
	assert.Equal(t, map[string]any{"type": "auto"}, anthropicToolChoice("auto"))
	assert.Equal(t, map[string]any{"type": "any"}, anthropicToolChoice("required"))
	assert.Equal(t, map[string]any{"type": "any"}, anthropicToolChoice("any"))
	assert.Equal(t, map[string]any{"type": "none"}, anthropicToolChoice("none"))
	assert.Equal(t, map[string]any{"type": "tool", "name": "weather"}, anthropicToolChoice("tool:weather"))
	assert.Equal(t, map[string]any{"type": "tool", "name": "weather"}, anthropicToolChoice("weather"))
}

func TestAnthropicErrorClassificationAndKeyRotation(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantKind ErrorKind
		wantMsg  string
	}{
		{"rate-limit", http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, ErrRateLimit, "slow down"},
		{"overloaded", 529, `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`, ErrOverloaded, "overloaded"},
		{"auth", http.StatusUnauthorized, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`, ErrAuth, "bad key"},
		{"invalid", http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"bad input"}}`, ErrBadRequest, "bad input"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "3")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			client := NewAnthropicClient(anthropicTestProvider("anth", srv.URL, "fake"))
			_, err := client.Chat(&ChatRequest{MaxTokens: intPtrTest(10), Messages: []ContentMessage{UserText("hi")}})
			require.Error(t, err)
			var llmErr *Error
			require.True(t, errors.As(err, &llmErr))
			assert.Equal(t, tc.wantKind, llmErr.Kind)
			assert.Equal(t, tc.status, llmErr.StatusCode)
			assert.Contains(t, llmErr.Message, tc.wantMsg)
			if tc.status == http.StatusTooManyRequests {
				assert.Equal(t, 3*time.Second, llmErr.RetryAfter)
			}
		})
	}

	t.Run("rotate-keys", func(t *testing.T) {
		var auths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auths = append(auths, r.Header.Get("x-api-key"))
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("x-api-key") == "bad" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"bad"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		}))
		t.Cleanup(srv.Close)
		client := NewAnthropicClient(anthropicTestProvider("anth", srv.URL, "bad", "good"))
		resp, err := client.Chat(&ChatRequest{MaxTokens: intPtrTest(10), Messages: []ContentMessage{UserText("hi")}})
		require.NoError(t, err)
		assert.Equal(t, "ok", resp.Content)
		assert.Equal(t, []string{"bad", "good"}, auths)
	})
}

func intPtrTest(v int) *int { return &v }

func TestAnthropicListModelsAndEmbedUnsupported(t *testing.T) {
	var path string
	var version string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		version = r.Header.Get("anthropic-version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"claude-a"},{"id":"claude-b"}]}`)
	}))
	t.Cleanup(srv.Close)
	client := NewAnthropicClient(anthropicTestProvider("anth", srv.URL+"/v1", "fake"))
	names, err := client.ListModels()
	require.NoError(t, err)
	assert.Equal(t, []string{"claude-a", "claude-b"}, names)
	assert.Equal(t, "/v1/models", path)
	assert.Equal(t, "2023-06-01", version)

	vecs, err := client.Embed([]string{"a"})
	assert.Nil(t, vecs)
	require.Error(t, err)
	var llmErr *Error
	require.True(t, errors.As(err, &llmErr))
	assert.Equal(t, ErrBadRequest, llmErr.Kind)
}
