package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrackerObserveErrorKindCooldownAndHalfOpen(t *testing.T) {
	oldNow := nowSeconds
	base := 1000.0
	nowSeconds = func() float64 { return base }
	t.Cleanup(func() { nowSeconds = oldNow })

	tr := NewTracker()
	tr.ObserveError("rate", &Error{Kind: ErrRateLimit, RetryAfter: 2 * time.Second})
	hRate := tr.get("rate")
	assert.False(t, hRate.Healthy())
	hRate.mu.Lock()
	until := hRate.openUntil
	kind := hRate.cooldownKind
	hRate.mu.Unlock()
	assert.InDelta(t, base+2, until, 0.001)
	assert.Equal(t, ErrRateLimit, kind)
	snap := tr.Snapshot()["rate"]
	assert.Equal(t, false, snap["healthy"])
	assert.Equal(t, "rate_limit", snap["cooldown_kind"])

	tr.ObserveError("auth", &Error{Kind: ErrAuth})
	tr.ObserveError("server", &Error{Kind: ErrServer})
	tr.ObserveError("network", &Error{Kind: ErrNetwork})
	hAuth := tr.get("auth")
	hServer := tr.get("server")
	hNetwork := tr.get("network")
	hAuth.mu.Lock()
	authDur := hAuth.openUntil - base
	hAuth.mu.Unlock()
	hServer.mu.Lock()
	serverDur := hServer.openUntil - base
	hServer.mu.Unlock()
	hNetwork.mu.Lock()
	networkDur := hNetwork.openUntil - base
	hNetwork.mu.Unlock()
	assert.Greater(t, authDur, serverDur)
	assert.Greater(t, serverDur, networkDur)
	assert.Greater(t, authDur, 60.0)

	// 未到冷却结束仍不可用。
	assert.False(t, hRate.Healthy())
	base = 1002.5
	assert.True(t, hRate.Healthy())

	// half-open：只允许一个探测请求。
	finish1, ok1 := tr.startAttempt(config.ModelInfo{Name: "rate", APIProvider: "p"})
	require.True(t, ok1)
	_, ok2 := tr.startAttempt(config.ModelInfo{Name: "rate", APIProvider: "p"})
	assert.False(t, ok2, "half-open 期间只应放行一个探测")
	finish1()
	// 探测失败：重新打开冷却。
	tr.observeErrorForModel(config.ModelInfo{Name: "rate", APIProvider: "p"}, &Error{Kind: ErrServer})
	assert.False(t, hRate.Healthy())
	base = 1100
	assert.True(t, hRate.Healthy())
	finishProbe, okProbe := tr.startAttempt(config.ModelInfo{Name: "rate", APIProvider: "p"})
	require.True(t, okProbe)
	finishProbe()
	tr.observeSuccessForModel(config.ModelInfo{Name: "rate", APIProvider: "p"}, 50*time.Millisecond)
	assert.True(t, hRate.Healthy())
	hRate.mu.Lock()
	assert.False(t, hRate.probing)
	hRate.mu.Unlock()
	finishNext, okNext := tr.startAttempt(config.ModelInfo{Name: "rate", APIProvider: "p"})
	assert.True(t, okNext, "成功后应完全恢复")
	finishNext()
}

func TestTrackerCanceledDoesNotPenalizeHealth(t *testing.T) {
	tr := NewTracker()
	tr.ObserveError("m", &Error{Kind: ErrCanceled, Err: context.Canceled})
	h := tr.get("m")
	assert.True(t, h.Healthy())
	h.mu.Lock()
	assert.Equal(t, int64(0), h.totalFail)
	h.mu.Unlock()
}

func TestTrackerSameModelNameDifferentProviderIndependent(t *testing.T) {
	tr := NewTracker()
	m1 := config.ModelInfo{Name: "shared", APIProvider: "p1"}
	m2 := config.ModelInfo{Name: "shared", APIProvider: "p2"}
	tr.observeErrorForModel(m1, &Error{Kind: ErrServer})
	h1 := tr.getForModel(m1)
	h2 := tr.getForModel(m2)
	assert.False(t, h1.Healthy())
	assert.True(t, h2.Healthy(), "不同 provider 的同名模型不应共享熔断状态")
}

func TestCompleteWithQualityRecordsTypedErrorAndSkipsNext(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate"}}`))
	}))
	t.Cleanup(srv.Close)
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p-rl", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone,
			MaxRetry: 1, Timeout: 5, KeyCooldown: 30,
		}},
		Models: []config.ModelInfo{{Name: "m-rl-test", ModelIdentifier: "m", ModelType: "llm", APIProvider: "p-rl"}},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m-rl-test"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)
	h := DefaultTracker.getForModel(cfg.Models[0])
	t.Cleanup(func() {
		h.mu.Lock()
		h.openUntil = 0
		h.consecFails = 0
		h.probing = false
		h.cooldownKind = ""
		h.lastErrorKind = ""
		h.mu.Unlock()
	})
	_, _, err := m.CompleteWithQuality(context.Background(), "replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	assert.Equal(t, int64(1), atomic.LoadInt64(&hits))
	h.mu.Lock()
	kind := h.cooldownKind
	until := h.openUntil
	h.mu.Unlock()
	assert.Equal(t, ErrRateLimit, kind)
	assert.Greater(t, until, nowSeconds())
	snap := DefaultTracker.Snapshot()["m-rl-test"]
	assert.Equal(t, false, snap["healthy"])
	assert.Equal(t, "rate_limit", snap["cooldown_kind"])

	_, _, err = m.CompleteWithQuality(context.Background(), "replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	assert.Equal(t, int64(1), atomic.LoadInt64(&hits), "冷却中的模型应被跳过")
}

func TestThinkTagRealAndLegacyCompatible(t *testing.T) {
	content := thinkOpenTag + "推理" + thinkCloseTag + "正文"
	assert.Equal(t, "推理", extractThinkTag(content))
	assert.Equal(t, "正文", stripThinkTag(content))

	legacy := thinkOpenTag + "旧推理" + legacyCloseTag + "正文"
	assert.Equal(t, "旧推理", extractThinkTag(legacy))
	assert.Equal(t, "正文", stripThinkTag(legacy))
}

func TestCompleteWithQualityFirstTokenTimeoutSwitchesCandidate(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	t.Cleanup(func() {
		close(release)
		slow.Close()
	})
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatOKBody)
	}))
	t.Cleanup(good.Close)

	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{
			{Name: "slow", BaseURL: slow.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5, StreamIdleTimeout: 30},
			{Name: "good", BaseURL: good.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5},
		},
		Models: []config.ModelInfo{
			{Name: "m-slow-ft", ModelIdentifier: "slow-model", ModelType: "llm", APIProvider: "slow", ForceStreamMode: true},
			{Name: "m-good-ft", ModelIdentifier: "good-model", ModelType: "llm", APIProvider: "good"},
		},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{
				ModelList: []string{"m-slow-ft", "m-good-ft"}, SelectionStrategy: "sequential",
				FirstTokenTimeout: 0.3, HardTimeout: 5,
			},
		},
	}
	m := NewManager(cfg)
	hSlow := DefaultTracker.getForModel(cfg.Models[0])
	hGood := DefaultTracker.getForModel(cfg.Models[1])
	t.Cleanup(func() {
		hSlow.mu.Lock()
		hSlow.openUntil = 0
		hSlow.consecFails = 0
		hSlow.probing = false
		hSlow.mu.Unlock()
		hGood.mu.Lock()
		hGood.openUntil = 0
		hGood.consecFails = 0
		hGood.probing = false
		hGood.mu.Unlock()
	})
	start := time.Now()
	resp, model, err := m.CompleteWithQuality(context.Background(), "replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "m-good-ft", model.Name)
	assert.Equal(t, "hello", resp.Content)
	assert.Less(t, time.Since(start), 2*time.Second)
}
