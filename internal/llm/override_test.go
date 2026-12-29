package llm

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
)

func TestCompleteWithQualityPerRequestOverrideUsesGroupProviderKeyAndURL(t *testing.T) {
	type captured struct {
		path   string
		auth   string
		model  string
		body   map[string]any
		called int
	}
	var mu sync.Mutex
	mkServer := func(c *captured) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			c.called++
			c.path = r.URL.Path
			c.auth = r.Header.Get("Authorization")
			if m, ok := body["model"].(string); ok {
				c.model = m
			}
			c.body = body
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp-1","model":"group-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		}))
	}
	defaultCap := &captured{}
	groupCap := &captured{}
	defaultSrv := mkServer(defaultCap)
	defer defaultSrv.Close()
	groupSrv := mkServer(groupCap)
	defer groupSrv.Close()

	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "default-provider", BaseURL: defaultSrv.URL, APIKey: "default-key",
			ClientType: "openai", AuthType: config.AuthBearer, MaxRetry: 1, Timeout: 5,
		}},
		Models: []config.ModelInfo{{
			Name: "m1", ModelType: "llm", ModelIdentifier: "base-model", APIProvider: "default-provider",
		}},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m1"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	req := &ChatRequest{Messages: []ContentMessage{UserText("hi")}}

	// Group-scoped request override: must hit the group URL with group key/model.
	ctx := WithModelOverride(context.Background(), ModelOverride{
		Provider: "group-provider", BaseURL: groupSrv.URL, Model: "group-model", APIKey: "group-key",
	})
	resp, model, err := m.CompleteWithQuality(ctx, "replyer", req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "ok", resp.Content)
	assert.Equal(t, "group-model", model.Name)
	assert.Equal(t, "group-provider", resp.Provider)

	mu.Lock()
	assert.Equal(t, 1, groupCap.called)
	assert.Equal(t, 0, defaultCap.called, "override request must not hit the default provider")
	assert.Equal(t, "/v1/chat/completions", groupCap.path)
	assert.Equal(t, "Bearer group-key", groupCap.auth)
	assert.Equal(t, "group-model", groupCap.model)
	mu.Unlock()

	// Next request without override still uses the default provider/key/model.
	resp, _, err = m.CompleteWithQuality(context.Background(), "replyer", req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	mu.Lock()
	assert.Equal(t, 1, defaultCap.called)
	assert.Equal(t, "Bearer default-key", defaultCap.auth)
	assert.Equal(t, "base-model", defaultCap.model)
	assert.Equal(t, 1, groupCap.called, "default request must not leak into the group provider")
	mu.Unlock()
}

func TestConcurrentGroupOverridesDoNotCross(t *testing.T) {
	type hit struct {
		mu       sync.Mutex
		auths    []string
		models   []string
		requests int
	}
	mkServer := func(h *hit) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			model, _ := body["model"].(string)
			h.mu.Lock()
			h.requests++
			h.auths = append(h.auths, r.Header.Get("Authorization"))
			h.models = append(h.models, model)
			h.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp","model":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":1}}`))
		}))
	}
	hitA, hitB, hitDefault := &hit{}, &hit{}, &hit{}
	srvA := mkServer(hitA)
	defer srvA.Close()
	srvB := mkServer(hitB)
	defer srvB.Close()
	srvDefault := mkServer(hitDefault)
	defer srvDefault.Close()

	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "default-provider", BaseURL: srvDefault.URL, APIKey: "default-key",
			ClientType: "openai", AuthType: config.AuthBearer, MaxRetry: 1, Timeout: 5,
		}},
		Models: []config.ModelInfo{{
			Name: "m1", ModelType: "llm", ModelIdentifier: "base-model", APIProvider: "default-provider",
		}},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m1"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	ctxA := WithModelOverride(context.Background(), ModelOverride{
		Provider: "group-a", BaseURL: srvA.URL, Model: "model-a", APIKey: "key-a",
	})
	ctxB := WithModelOverride(context.Background(), ModelOverride{
		Provider: "group-b", BaseURL: srvB.URL, Model: "model-b", APIKey: "key-b",
	})

	const rounds = 20
	var wg sync.WaitGroup
	errs := make(chan error, rounds*2)
	for i := 0; i < rounds; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, err := m.CompleteWithQuality(ctxA, "replyer", &ChatRequest{Messages: []ContentMessage{UserText("a")}})
			if err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			_, _, err := m.CompleteWithQuality(ctxB, "replyer", &ChatRequest{Messages: []ContentMessage{UserText("b")}})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	// No-override calls still hit the default provider.
	for i := 0; i < 5; i++ {
		_, _, err := m.CompleteWithQuality(context.Background(), "replyer", &ChatRequest{Messages: []ContentMessage{UserText("plain")}})
		require.NoError(t, err)
	}

	check := func(h *hit, wantAuth, wantModel string, wantCount int) {
		h.mu.Lock()
		defer h.mu.Unlock()
		assert.Equal(t, wantCount, h.requests)
		for i := range h.auths {
			assert.Equal(t, "Bearer "+wantAuth, h.auths[i])
			assert.Equal(t, wantModel, h.models[i])
		}
	}
	check(hitA, "key-a", "model-a", rounds)
	check(hitB, "key-b", "model-b", rounds)
	check(hitDefault, "default-key", "base-model", 5)
}
