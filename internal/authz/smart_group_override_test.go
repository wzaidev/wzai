package authz

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

func TestLLMSmartJudgeUsesGroupModelOverride(t *testing.T) {
	type capture struct {
		mu    sync.Mutex
		auth  string
		model string
		calls int
	}
	mk := func(c *capture, content string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			model, _ := body["model"].(string)
			c.mu.Lock()
			c.calls++
			c.auth = r.Header.Get("Authorization")
			c.model = model
			c.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "resp", "model": model,
				"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
				"usage":   map[string]any{"total_tokens": 1},
			})
		}))
	}
	groupCap, defaultCap := &capture{}, &capture{}
	groupSrv := mk(groupCap, `{"verdict":"approve","reason":"group ok"}`)
	defer groupSrv.Close()
	defaultSrv := mk(defaultCap, `{"verdict":"escalate","reason":"default"}`)
	defer defaultSrv.Close()

	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "default-provider", BaseURL: defaultSrv.URL, APIKey: "default-key",
			ClientType: "openai", AuthType: config.AuthBearer, MaxRetry: 1, Timeout: 5,
		}},
		Models: []config.ModelInfo{{
			Name: "m1", ModelType: "llm", ModelIdentifier: "default-model", APIProvider: "default-provider",
		}},
		ModelTaskConfig: config.ModelTaskConfig{
			Utils: config.TaskConfig{ModelList: []string{"m1"}, SelectionStrategy: "sequential"},
		},
	}
	judge := NewLLMSmartJudge(llm.NewManager(cfg), "utils")
	require.NotNil(t, judge)

	ctx := llm.WithModelOverride(context.Background(), llm.ModelOverride{
		Provider: "group-provider", BaseURL: groupSrv.URL, Model: "group-model", APIKey: "group-key",
	})
	verdict := judge.JudgeCommand(ctx, "echo hi", "")
	assert.Equal(t, SmartApprove, verdict.Verdict)
	groupCap.mu.Lock()
	assert.Equal(t, 1, groupCap.calls)
	assert.Equal(t, "Bearer group-key", groupCap.auth)
	assert.Equal(t, "group-model", groupCap.model)
	assert.Equal(t, 0, defaultCap.calls)
	groupCap.mu.Unlock()

	// Without override the judge reverts to the configured default model.
	verdict = judge.JudgeCommand(context.Background(), "echo hi", "")
	assert.Equal(t, SmartEscalate, verdict.Verdict)
	defaultCap.mu.Lock()
	assert.Equal(t, 1, defaultCap.calls)
	assert.Equal(t, "Bearer default-key", defaultCap.auth)
	assert.Equal(t, "default-model", defaultCap.model)
	defaultCap.mu.Unlock()
}
