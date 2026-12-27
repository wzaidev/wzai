package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// TestParseCapabilityTier 验证能力分级解析（显式配置 > 模型名启发）。
func TestParseCapabilityTier(t *testing.T) {
	mk := func(name, identifier string, extra map[string]any) config.ModelInfo {
		return config.ModelInfo{Name: name, ModelIdentifier: identifier, ExtraParams: extra}
	}
	assert.Equal(t, TierHigh, ParseCapabilityTier(mk("a", "b", map[string]any{"capability": "high"})))
	assert.Equal(t, TierMid, ParseCapabilityTier(mk("a", "b", map[string]any{"capability": "mid"})))
	assert.Equal(t, TierLow, ParseCapabilityTier(mk("a", "b", map[string]any{"capability": "low"})))
	// 模型名启发。
	assert.Equal(t, TierHigh, ParseCapabilityTier(mk("deepseek-v4-pro", "", nil)))
	assert.Equal(t, TierLow, ParseCapabilityTier(mk("gemini-2.0-flash", "", nil)))
	assert.Equal(t, TierLow, ParseCapabilityTier(mk("gpt-4o-mini", "", nil)))
	// 未知归 unknown。
	assert.Equal(t, TierUnknown, ParseCapabilityTier(mk("mystery-model", "", nil)))
}

// TestOrderAutoHeavyPrefersStrong 验证重任务偏好强模型。
func TestOrderAutoHeavyPrefersStrong(t *testing.T) {
	models := []config.ModelInfo{
		{Name: "flash", ModelIdentifier: "flash", APIProvider: "p", ExtraParams: map[string]any{}},
		{Name: "pro", ModelIdentifier: "pro", APIProvider: "p", ExtraParams: map[string]any{}},
	}
	tracker := NewTracker()

	got := OrderAuto(models, "planner", tracker)
	assert.Equal(t, "pro", got[0].Name, "planner 是重任务，应优先强模型")

	got = OrderAuto(models, "utils", tracker)
	assert.Equal(t, "flash", got[0].Name, "utils 是轻任务，应优先快模型")
}

// TestOrderAutoBreakerSkipsUnhealthy 验证熔断模型沉底。
func TestOrderAutoBreakerSkipsUnhealthy(t *testing.T) {
	models := []config.ModelInfo{
		{Name: "pro", ModelIdentifier: "pro", APIProvider: "p", ExtraParams: map[string]any{}},
		{Name: "flash", ModelIdentifier: "flash", APIProvider: "p", ExtraParams: map[string]any{}},
	}
	tracker := NewTracker()
	// 让 pro 连续失败 3 次触发熔断。
	for i := 0; i < 3; i++ {
		tracker.get("pro").RecordFailure()
	}
	// 强制熔断打开。
	h := tracker.get("pro")
	h.mu.Lock()
	h.openUntil = nowSeconds() + 3600
	h.mu.Unlock()

	got := OrderAuto(models, "planner", tracker)
	assert.Equal(t, "flash", got[0].Name, "熔断中的强模型应让位给健康模型")
}

// TestTrackerSuccessResetsBreaker 验证成功调用会复位熔断。
func TestTrackerSuccessResetsBreaker(t *testing.T) {
	tracker := NewTracker()
	h := tracker.get("m")
	for i := 0; i < 3; i++ {
		h.RecordFailure()
	}
	h.mu.Lock()
	h.openUntil = nowSeconds() + 3600
	h.mu.Unlock()
	assert.False(t, h.Healthy())

	h.RecordSuccess(120 * time.Millisecond)
	assert.True(t, h.Healthy())
	assert.Equal(t, int64(1), h.totalOK)
	assert.Greater(t, h.emaLatencyMS, 0.0)
}

// TestCompleteWithQualityFallsBackOnConsecutiveFails 验证连续失败后 auto 策略跳过坏模型。
func TestCompleteWithQualityFallsBackOnConsecutiveFails(t *testing.T) {
	var badHits, goodHits int
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits++
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"down"}}`))
	}))
	t.Cleanup(bad.Close)
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chatOKBody))
	}))
	t.Cleanup(good.Close)

	// 先让 bad 模型积累失败（触发熔断），再发起新请求应直接走 good。
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{
			{Name: "bad", BaseURL: bad.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5},
			{Name: "good", BaseURL: good.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5},
		},
		Models: []config.ModelInfo{
			{Name: "m-bad", ModelIdentifier: "bad-model", ModelType: "llm", APIProvider: "bad", ExtraParams: map[string]any{}},
			{Name: "m-good", ModelIdentifier: "good-model", ModelType: "llm", APIProvider: "good", ExtraParams: map[string]any{}},
		},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"m-bad", "m-good"}, SelectionStrategy: "auto"},
		},
	}
	m := NewManager(cfg)

	// 直接把 m-bad 置为熔断态（模拟连续失败后的状态）。
	tracker := DefaultTracker
	h := tracker.get("m-bad")
	h.mu.Lock()
	h.consecFails = 3
	h.openUntil = nowSeconds() + 3600
	h.mu.Unlock()
	t.Cleanup(func() {
		h.mu.Lock()
		h.openUntil = 0
		h.consecFails = 0
		h.mu.Unlock()
	})
	beforeBad, beforeGood := badHits, goodHits

	resp, model, err := m.CompleteWithQuality(context.Background(), "replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "m-good", model.Name)
	assert.Equal(t, "hello", resp.Content)
	// 熔断后不再打坏模型。
	assert.Equal(t, beforeBad, badHits)
	assert.Equal(t, beforeGood+1, goodHits)
}

// TestCompleteWithQualityInjectsIdentifier 验证 auto 策略仍注入 model_identifier。
func TestCompleteWithQualityInjectsIdentifier(t *testing.T) {
	var got struct {
		Model string `json:"model"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(body)
		_ = json.Unmarshal(body, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chatOKBody))
	}))
	t.Cleanup(srv.Close)

	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{
			{Name: "p", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5},
		},
		Models: []config.ModelInfo{
			{Name: "alias", ModelIdentifier: "real-id", ModelType: "llm", APIProvider: "p", ExtraParams: map[string]any{}},
		},
		ModelTaskConfig: config.ModelTaskConfig{
			Utils: config.TaskConfig{ModelList: []string{"alias"}, SelectionStrategy: "auto"},
		},
	}
	m := NewManager(cfg)
	_, _, err := m.CompleteWithQuality(context.Background(), "utils", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "real-id", got.Model)
}

// TestOrderFastestAndCheapest 验证 fastest / cheapest 排序策略。
func TestOrderFastestAndCheapest(t *testing.T) {
	tracker := NewTracker()
	tracker.get("slow").RecordSuccess(900 * time.Millisecond)
	tracker.get("fast").RecordSuccess(50 * time.Millisecond)

	models := []config.ModelInfo{
		{Name: "slow", ModelIdentifier: "s", APIProvider: "p", ExtraParams: map[string]any{}},
		{Name: "fast", ModelIdentifier: "f", APIProvider: "p", ExtraParams: map[string]any{}},
	}
	got := OrderFastest(models, tracker)
	assert.Equal(t, "fast", got[0].Name)

	cheap := []config.ModelInfo{
		{Name: "expensive", PriceOut: 8.0, ExtraParams: map[string]any{}},
		{Name: "cheap", PriceOut: 0.5, ExtraParams: map[string]any{}},
	}
	gotCheap := OrderCheapest(cheap)
	assert.Equal(t, "cheap", gotCheap[0].Name)
}
