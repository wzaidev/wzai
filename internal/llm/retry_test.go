package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRetryAfterHeaders(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	h := http.Header{}
	h.Set("Retry-After", "3")
	assert.Equal(t, 3*time.Second, parseRetryAfter(h, now))

	h = http.Header{}
	h.Set("Retry-After", now.Add(7*time.Second).Format(http.TimeFormat))
	assert.Equal(t, 7*time.Second, parseRetryAfter(h, now))

	// 过去的时间不返回负数。
	h = http.Header{}
	h.Set("Retry-After", now.Add(-5*time.Second).Format(http.TimeFormat))
	assert.Equal(t, time.Duration(0), parseRetryAfter(h, now))

	h = http.Header{}
	h.Set("Retry-After-Ms", "1500")
	assert.Equal(t, 1500*time.Millisecond, parseRetryAfter(h, now))

	h = http.Header{}
	h.Set("x-ratelimit-reset-requests", "2s")
	h.Set("x-ratelimit-reset-tokens", "500ms")
	assert.Equal(t, 2*time.Second, parseRetryAfter(h, now))

	// 异常大值封顶到 24h，不溢出。
	h = http.Header{}
	h.Set("Retry-After", "999999999")
	assert.Equal(t, 24*time.Hour, parseRetryAfter(h, now))
}

func TestClassifyStatusNewKinds(t *testing.T) {
	assert.Equal(t, ErrTimeout, classifyStatus(http.StatusRequestTimeout))
	assert.Equal(t, ErrTimeout, classifyStatus(http.StatusGatewayTimeout))
	assert.Equal(t, ErrRateLimit, classifyStatus(http.StatusTooManyRequests))
	assert.Equal(t, ErrOverloaded, classifyStatus(529))
	assert.True(t, (&Error{Kind: ErrOverloaded}).Retryable())
	assert.Equal(t, ErrAuth, classifyStatus(http.StatusPaymentRequired))
	assert.Equal(t, ErrAuth, classifyStatus(http.StatusUnauthorized))
	assert.Equal(t, ErrBadRequest, classifyStatus(http.StatusBadRequest))
	assert.Equal(t, ErrBadRequest, classifyStatus(http.StatusUnprocessableEntity))
}

func TestOpenAIClientParsesRetryAfterIntoError(t *testing.T) {
	srv, _ := captureServer(t, http.StatusTooManyRequests, `{"error":{"message":"rate"}}`)
	// captureServer 无法自定义 header，这里单独起一个。
	srv.Close()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "4")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate"}}`))
	}))
	t.Cleanup(srv2.Close)
	client := NewOpenAIClient(baseProvider("p", srv2.URL))
	_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	var llmErr *Error
	require.ErrorAs(t, err, &llmErr)
	assert.Equal(t, ErrRateLimit, llmErr.Kind)
	assert.Equal(t, 4*time.Second, llmErr.RetryAfter)
}

func TestRetryDelayExponentialJitterAndRetryAfter(t *testing.T) {
	provider := config.APIProvider{RetryInterval: 1, RetryMaxInterval: 5}
	for i := 0; i < 50; i++ {
		d0 := retryDelay(0, provider, &Error{Kind: ErrServer})
		assert.GreaterOrEqual(t, d0, 800*time.Millisecond)
		assert.LessOrEqual(t, d0, 1200*time.Millisecond)
		d1 := retryDelay(1, provider, &Error{Kind: ErrServer})
		assert.GreaterOrEqual(t, d1, 1600*time.Millisecond)
		assert.LessOrEqual(t, d1, 2400*time.Millisecond)
		d2 := retryDelay(2, provider, &Error{Kind: ErrServer})
		assert.GreaterOrEqual(t, d2, 3200*time.Millisecond)
		assert.LessOrEqual(t, d2, 4800*time.Millisecond)
		d3 := retryDelay(3, provider, &Error{Kind: ErrServer})
		assert.LessOrEqual(t, d3, 5*time.Second)
		assert.GreaterOrEqual(t, d3, 4*time.Second)
	}
	assert.Equal(t, 2*time.Second, retryDelay(0, provider, &Error{Kind: ErrRateLimit, RetryAfter: 2 * time.Second}))
	assert.Equal(t, 5*time.Second, retryDelay(0, provider, &Error{Kind: ErrRateLimit, RetryAfter: 120 * time.Second}))
}

func TestManagerRetryBackoffUsesContextAwareWait(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	t.Cleanup(srv.Close)
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone,
			MaxRetry: 4, RetryInterval: 1, RetryMaxInterval: 5, Timeout: 5,
		}},
		Models: []config.ModelInfo{{Name: "m", ModelIdentifier: "m", ModelType: "llm", APIProvider: "p"}},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	var waits []time.Duration
	m.sleepFn = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	_, _, err := m.CompleteWithQuality(context.Background(), "replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	assert.Equal(t, int64(4), atomic.LoadInt64(&hits))
	require.Len(t, waits, 3)
	assert.GreaterOrEqual(t, waits[0], 800*time.Millisecond)
	assert.GreaterOrEqual(t, waits[1], 1600*time.Millisecond)
	assert.LessOrEqual(t, waits[2], 5*time.Second)
	// cleanup health state
	h := DefaultTracker.get("m")
	h.mu.Lock()
	h.openUntil = 0
	h.consecFails = 0
	h.probing = false
	h.mu.Unlock()
}

func TestManagerRetryAfterTakesPrecedenceAndCap(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	t.Cleanup(srv.Close)
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone,
			MaxRetry: 2, RetryInterval: 1, RetryMaxInterval: 5, Timeout: 5,
		}},
		Models: []config.ModelInfo{{Name: "m-ra", ModelIdentifier: "m", ModelType: "llm", APIProvider: "p"}},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m-ra"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	var waits []time.Duration
	m.sleepFn = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	_, _, err := m.Complete("replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	assert.Equal(t, int64(2), atomic.LoadInt64(&hits))
	require.Len(t, waits, 1)
	assert.Equal(t, 2*time.Second, waits[0])
}

func TestManagerNonRetryableNotRetried(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"context length exceeded"}}`))
	}))
	t.Cleanup(srv.Close)
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone,
			MaxRetry: 5, RetryInterval: 1, Timeout: 5,
		}},
		Models: []config.ModelInfo{{Name: "m-nr", ModelIdentifier: "m", ModelType: "llm", APIProvider: "p"}},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m-nr"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	sleeps := 0
	m.sleepFn = func(ctx context.Context, d time.Duration) error {
		sleeps++
		return nil
	}
	_, _, err := m.Complete("replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	assert.Equal(t, int64(1), atomic.LoadInt64(&hits))
	assert.Equal(t, 0, sleeps)
}

func TestManagerRetryWaitCancelledReturnsCtxErr(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	t.Cleanup(srv.Close)
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone,
			MaxRetry: 5, RetryInterval: 1, RetryMaxInterval: 5, Timeout: 5,
		}},
		Models: []config.ModelInfo{{Name: "m-cancel", ModelIdentifier: "m", ModelType: "llm", APIProvider: "p"}},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m-cancel"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	// 用真实 sleepWithContext，取消后必须立刻返回。
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for atomic.LoadInt64(&hits) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	start := time.Now()
	_, _, err := m.Complete("replyer", &ChatRequest{ReqCtx: ctx, Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestManagerCompleteWithQualityAllCoolingReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("all-cooling model should be skipped without hitting upstream")
	}))
	t.Cleanup(srv.Close)
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5,
		}},
		Models: []config.ModelInfo{{Name: "m-allcool", ModelIdentifier: "m", ModelType: "llm", APIProvider: "p"}},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m-allcool"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	h := DefaultTracker.getForModel(cfg.Models[0])
	h.mu.Lock()
	h.openUntil = nowSeconds() + 3600
	h.mu.Unlock()
	t.Cleanup(func() {
		h.mu.Lock()
		h.openUntil = 0
		h.probing = false
		h.mu.Unlock()
	})
	_, _, err := m.CompleteWithQuality(context.Background(), "replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
}
