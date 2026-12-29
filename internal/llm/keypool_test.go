package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeyPoolRoundRobinCooldownAndRecovery(t *testing.T) {
	pool := NewKeyPool([]string{"k1", "k2", "k3"}, 30*time.Millisecond)
	idx, key, _, ok := pool.Acquire()
	require.True(t, ok)
	assert.Equal(t, 0, idx)
	assert.Equal(t, "k1", key)
	idx, key, _, ok = pool.Acquire()
	require.True(t, ok)
	assert.Equal(t, 1, idx)
	assert.Equal(t, "k2", key)
	idx, key, _, ok = pool.Acquire()
	require.True(t, ok)
	assert.Equal(t, 2, idx)
	assert.Equal(t, "k3", key)

	// k2 冷却：后续轮询跳过它。
	pool.MarkFailure(1, 40*time.Millisecond)
	seen := map[int]bool{}
	for i := 0; i < 2; i++ {
		idx, _, _, ok = pool.Acquire()
		require.True(t, ok)
		assert.NotEqual(t, 1, idx)
		seen[idx] = true
	}
	assert.True(t, seen[0] && seen[2])

	// 等待冷却后恢复可用（轮询一圈应再次看到 k2）。
	time.Sleep(50 * time.Millisecond)
	pool.MarkSuccess(1)
	recovered := false
	for i := 0; i < 3; i++ {
		idx, _, _, ok = pool.Acquire()
		require.True(t, ok)
		if idx == 1 {
			recovered = true
			break
		}
	}
	assert.True(t, recovered, "冷却结束后 k2 应恢复参与轮换")
}

func TestKeyPoolAllCoolingReturnsEarliest(t *testing.T) {
	pool := NewKeyPool([]string{"a", "b"}, time.Second)
	pool.MarkFailure(0, 50*time.Millisecond)
	pool.MarkFailure(1, 20*time.Millisecond)
	_, _, retryAfter, ok := pool.Acquire()
	assert.False(t, ok)
	assert.Greater(t, retryAfter, time.Duration(0))
	assert.LessOrEqual(t, retryAfter, 20*time.Millisecond)

	snap := pool.Snapshot()
	assert.Equal(t, 2, snap["count"])
	assert.Equal(t, 0, snap["available"])
	assert.Equal(t, 2, snap["cooling"])
	raw, _ := json.Marshal(snap)
	assert.NotContains(t, string(raw), `"a"`)
	assert.NotContains(t, string(raw), `"b"`)
}

func TestKeyPoolSingleKeyCooldownStillRetriesForLegacyConfig(t *testing.T) {
	pool := NewKeyPool([]string{"only"}, time.Minute)
	pool.MarkFailure(0, time.Minute)
	idx, key, _, ok := pool.Acquire()
	require.True(t, ok, "单密钥旧配置在冷却期仍应按 Manager 重试节奏尝试")
	assert.Equal(t, 0, idx)
	assert.Equal(t, "only", key)
}

func TestKeyPoolConcurrentSafe(t *testing.T) {
	pool := NewKeyPool([]string{"k1", "k2", "k3", "k4"}, 5*time.Millisecond)
	var wg sync.WaitGroup
	var acquired int64
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				idx, _, _, ok := pool.Acquire()
				if !ok {
					continue
				}
				atomic.AddInt64(&acquired, 1)
				if (n+j)%5 == 0 {
					pool.MarkFailure(idx, time.Millisecond)
				} else {
					pool.MarkSuccess(idx)
				}
				_ = pool.Snapshot()
			}
		}(i)
	}
	wg.Wait()
	assert.Greater(t, atomic.LoadInt64(&acquired), int64(0))
	assert.Equal(t, "KeyPool(keys=4)", pool.String())
}

func TestOpenAIClientRotatesKeysOnKeyErrors(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer fake-key-1":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
		case "Bearer fake-key-2":
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
		default:
			_, _ = w.Write([]byte(chatOKBody))
		}
	}))
	t.Cleanup(srv.Close)

	p := config.APIProvider{
		Name: "multi", BaseURL: srv.URL, ClientType: "openai", AuthType: config.AuthBearer,
		APIKeys:  []string{"fake-key-1", "fake-key-2", "fake-key-3"},
		MaxRetry: 1, Timeout: 5, KeyCooldown: 30,
	}
	client := NewOpenAIClient(p)
	resp, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "hello", resp.Content)

	mu.Lock()
	assert.Equal(t, []string{"Bearer fake-key-1", "Bearer fake-key-2", "Bearer fake-key-3"}, auths)
	mu.Unlock()

	// 后续请求跳过冷却中的前两个 key，直接使用第三个。
	resp, err = client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "hello", resp.Content)
	mu.Lock()
	require.Len(t, auths, 4)
	assert.Equal(t, "Bearer fake-key-3", auths[3])
	mu.Unlock()
}

func TestOpenAIClientAllKeysCoolingAndNoRotateOnNonKeyError(t *testing.T) {
	t.Run("all-cooling", func(t *testing.T) {
		var hits int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt64(&hits, 1)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"slow"}}`))
		}))
		t.Cleanup(srv.Close)
		p := config.APIProvider{
			Name: "multi", BaseURL: srv.URL, AuthType: config.AuthBearer,
			APIKeys: []string{"fake-a", "fake-b"}, MaxRetry: 1, Timeout: 5,
		}
		client := NewOpenAIClient(p)
		_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
		require.Error(t, err)
		assert.Equal(t, int64(2), atomic.LoadInt64(&hits))
		_, err = client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
		require.Error(t, err)
		var llmErr *Error
		require.ErrorAs(t, err, &llmErr)
		assert.Equal(t, ErrRateLimit, llmErr.Kind)
		assert.Greater(t, llmErr.RetryAfter, time.Duration(0))
		assert.Equal(t, int64(2), atomic.LoadInt64(&hits), "全冷却时不得忙等/继续打上游")
	})

	t.Run("bad-request-no-rotate", func(t *testing.T) {
		var hits int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt64(&hits, 1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"context length exceeded"}}`))
		}))
		t.Cleanup(srv.Close)
		p := config.APIProvider{
			Name: "multi", BaseURL: srv.URL, AuthType: config.AuthBearer,
			APIKeys: []string{"fake-a", "fake-b"}, MaxRetry: 1, Timeout: 5,
		}
		client := NewOpenAIClient(p)
		_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
		require.Error(t, err)
		var llmErr *Error
		require.ErrorAs(t, err, &llmErr)
		assert.Equal(t, ErrBadRequest, llmErr.Kind)
		assert.Equal(t, int64(1), atomic.LoadInt64(&hits))
	})
}

func TestGeminiAndResponsesUseKeyPool(t *testing.T) {
	t.Run("gemini", func(t *testing.T) {
		var keys []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.URL.Query().Get("key")
			keys = append(keys, key)
			w.Header().Set("Content-Type", "application/json")
			if key == "g1" {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"rate"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`))
		}))
		t.Cleanup(srv.Close)
		p := config.APIProvider{Name: "gem", BaseURL: srv.URL, AuthType: config.AuthBearer, APIKeys: []string{"g1", "g2"}, Timeout: 5}
		client := NewGeminiClient(p)
		resp, err := client.Chat(&ChatRequest{Model: "m", Messages: []ContentMessage{UserText("hi")}})
		require.NoError(t, err)
		assert.Equal(t, "ok", resp.Content)
		assert.Equal(t, []string{"g1", "g2"}, keys)
	})

	t.Run("responses", func(t *testing.T) {
		var auths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			auths = append(auths, auth)
			w.Header().Set("Content-Type", "application/json")
			if auth == "Bearer r1" {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"rate"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"r","model":"m","output_text":"ok","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
		}))
		t.Cleanup(srv.Close)
		p := config.APIProvider{Name: "resp", BaseURL: srv.URL, AuthType: config.AuthBearer, APIKeys: []string{"r1", "r2"}, Timeout: 5}
		client := NewResponsesClient(p)
		resp, err := client.Chat(&ChatRequest{Model: "m", Messages: []ContentMessage{UserText("hi")}})
		require.NoError(t, err)
		assert.Equal(t, "ok", resp.Content)
		assert.Equal(t, []string{"Bearer r1", "Bearer r2"}, auths)
	})
}

func TestOpenAIChatContextCanceledClassification(t *testing.T) {
	url, arrived := slowServer(t)
	client := NewOpenAIClient(baseProvider("p", url))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.Chat(&ChatRequest{ReqCtx: ctx, Messages: []ContentMessage{UserText("hi")}})
		done <- err
	}()
	assertCancelReturnsPromptly(t, cancel, arrived, done, 5*time.Second)
}
