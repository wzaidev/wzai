package maisaka

// 前后台预压缩接线的行为测试。
//
// 契约（对齐 Hermes prepared_compaction）：
//   - 达到 token 阈值时，若后台已经预备好摘要，**直接采用**它，
//     不再发起第二次模型调用（零延迟）；
//   - 没有预备摘要（或预备摘要已过期）时，回退到现场压缩，
//     仍然恰好调用一次模型。
//
// 测试用真实 llm.Manager + httptest 服务统计模型调用次数，
// 所以“零延迟”不是靠注释承诺，而是靠调用次数断言。

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wiringTestSummaryBody 是压缩模型返回的合法 ConversationState 摘要。
const wiringTestSummaryBody = `{
  "id": "resp-wiring",
  "model": "m1",
  "choices": [
    {
      "index": 0,
      "message": {
        "role": "assistant",
        "content": "{\"topics\":[\"预备摘要\"],\"background\":[],\"progress\":[],\"pending\":[],\"agreements\":[]}"
      },
      "finish_reason": "stop"
    }
  ],
  "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
}`

// newWiringManager 构造指向测试 HTTP 服务的模型管理器（压缩走 "memory" 档位）。
func newWiringManager(t *testing.T, baseURL string) *llm.Manager {
	t.Helper()
	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{
			{Name: "prov", BaseURL: baseURL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5},
		},
		Models: []config.ModelInfo{
			{Name: "m1", ModelType: "llm", ModelIdentifier: "m1", APIProvider: "prov"},
		},
		ModelTaskConfig: config.ModelTaskConfig{
			Memory: config.TaskConfig{ModelList: []string{"m1"}, SelectionStrategy: "sequential"},
		},
	}
	return llm.NewManager(cfg)
}

// wiringUserMsg 构造一条计入上下文的用户消息。
func wiringUserMsg(i int) maisakaCtx.Message {
	return &maisakaCtx.SessionBackedMessage{
		ContentMessage: maisakaCtx.ContentMessage{
			VisibleText: "历史消息 " + testItoa(i),
			TS:          time.Unix(int64(i), 0),
		},
		Original: &maisakaCtx.SessionMessageRef{MessageID: "w" + testItoa(i)},
	}
}

// TestForegroundAdoptsPreparedSummaryWithoutSecondModelCall 验证前台采用预备摘要。
//
// 流程：
//  1. token 占用落在阈值前 12% 带宽内 → 前台调用 MaybeStartTryPrepare，
//     后台 goroutine 预先算好摘要（1 次模型调用）；
//  2. 追加消息把占用推过真实阈值 → 再跑一次前台路径；
//  3. 断言模型调用总数仍然是 **1**——前台直接采用了预备摘要，
//     没有再发起第二次现场摘要调用。
func TestForegroundAdoptsPreparedSummaryWithoutSecondModelCall(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, wiringTestSummaryBody)
	}))
	t.Cleanup(srv.Close)

	manager := newWiringManager(t, srv.URL)

	const contextLength = 1000
	const maxOutputTokens = 0
	threshold := ComputeThresholdTokens(contextLength, maxOutputTokens, DefaultThresholdPercent)
	require.Greater(t, threshold, 0, "阈值应可计算")

	rt := NewRuntime(RuntimeOptions{
		SessionID:       "wiring-test",
		MaxContextSize:  1000, // 不触发按条数裁切
		ContextLength:   contextLength,
		MaxOutputTokens: maxOutputTokens,
	})
	rt.SetLLM(manager)

	// 阶段 A：占用落在预触发带宽内（低于阈值）。
	historyA := make([]maisakaCtx.Message, 0, 32)
	for i := 0; i < 30; i++ {
		historyA = append(historyA, wiringUserMsg(i))
	}
	tokensA := EstimateHistoryTokens(historyA)
	require.Less(t, tokensA, threshold, "阶段 A 的占用应低于阈值")
	require.Greater(t, len(historyA), DefaultProtectFirstN+DefaultProtectLastN, "历史应长于头尾保护区之和")

	rt.mu.Lock()
	rt.chatHistory = historyA
	rt.mu.Unlock()

	rt.compactHistoryIfNeeded(context.Background())

	// 后台预压缩应已启动并完成。
	waitPreparedReady(t, rt.preparedCompactor, 10*time.Second)
	require.Equal(t, int64(1), atomic.LoadInt64(&hits), "后台预压缩应恰好调用一次模型")

	// 阶段 B：追加消息把占用推过真实阈值（只追加尾部，不改动中段内容）。
	rt.mu.Lock()
	historyB := append([]maisakaCtx.Message{}, rt.chatHistory...)
	for i := len(historyB); EstimateHistoryTokens(historyB) < threshold; i++ {
		historyB = append(historyB, wiringUserMsg(i))
	}
	rt.chatHistory = historyB
	rt.mu.Unlock()
	require.GreaterOrEqual(t, EstimateHistoryTokens(historyB), threshold, "阶段 B 应达到阈值")

	rt.compactHistoryIfNeeded(context.Background())

	// 关键断言：前台采用了预备摘要 → 没有第二次模型调用。
	assert.Equal(t, int64(1), atomic.LoadInt64(&hits),
		"前台应直接采用后台预备摘要，不得再发起第二次模型调用")

	// 历史里应出现预备摘要（而不是现场算出来的另一份）。
	rt.mu.RLock()
	compressed := rt.chatHistory
	rt.mu.RUnlock()
	found := false
	for _, msg := range compressed {
		if _, ok := msg.(*maisakaCtx.ContextSummaryMessage); ok {
			found = true
			assert.Contains(t, msg.ProcessedPlainText(), "预备摘要", "应采用后台算好的那份摘要")
		}
	}
	assert.True(t, found, "压缩后历史里应有一条上下文摘要")
}

// TestForegroundFallsBackToLiveSummaryWhenNotPrepared 验证没有预备摘要时回退现场压缩。
//
// 这是 fail open 的另一半：预备摘要不可用（没准备 / 已过期 / 已被消费）时，
// 前台必须自己算一次摘要，不能把上下文压缩环节整个跳过。
func TestForegroundFallsBackToLiveSummaryWhenNotPrepared(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, wiringTestSummaryBody)
	}))
	t.Cleanup(srv.Close)

	manager := newWiringManager(t, srv.URL)

	const contextLength = 1000
	const maxOutputTokens = 0
	threshold := ComputeThresholdTokens(contextLength, maxOutputTokens, DefaultThresholdPercent)
	require.Greater(t, threshold, 0)

	rt := NewRuntime(RuntimeOptions{
		SessionID:       "wiring-fallback",
		MaxContextSize:  1000,
		ContextLength:   contextLength,
		MaxOutputTokens: maxOutputTokens,
	})
	rt.SetLLM(manager)

	// 直接构造一个**已经超过阈值**的历史：这次调用不会进入预触发带宽，
	// 因此既不会后台预备，也不会有预备摘要可消费 → 必须现场算一次。
	history := make([]maisakaCtx.Message, 0, 128)
	for i := 0; EstimateHistoryTokens(history) < threshold; i++ {
		history = append(history, wiringUserMsg(i))
	}
	require.GreaterOrEqual(t, EstimateHistoryTokens(history), threshold)

	rt.mu.Lock()
	rt.chatHistory = history
	rt.mu.Unlock()

	rt.compactHistoryIfNeeded(context.Background())

	assert.Equal(t, int64(1), atomic.LoadInt64(&hits), "没有预备摘要时应恰好现场调用一次模型")

	rt.mu.RLock()
	compressed := rt.chatHistory
	rt.mu.RUnlock()
	found := false
	for _, msg := range compressed {
		if _, ok := msg.(*maisakaCtx.ContextSummaryMessage); ok {
			found = true
		}
	}
	assert.True(t, found, "回退路径也必须写入一条上下文摘要")
}

// TestPreparedCooldownAppliesToFailuresOnly 验证冷却闸门只对失败生效。
//
// 旧实现把冷却时间记在"上次尝试"上，**成功**的预压缩也会触发冷却：
// 于是预备摘要被指纹判为过期而丢弃后，1 分钟内无法重新预备。
// 现在冷却只记失败，成功后立刻可以重新预备。
func TestPreparedCooldownAppliesToFailuresOnly(t *testing.T) {
	// 服务返回非法 JSON → 摘要校验失败 → 记为失败 → 触发冷却。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"这不是合法摘要"}}]}`)
	}))
	t.Cleanup(srv.Close)

	manager := newWiringManager(t, srv.URL)
	history := make([]maisakaCtx.Message, 0, 32)
	for i := 0; i < 30; i++ {
		history = append(history, wiringUserMsg(i))
	}

	c := NewPreparedCompactor()
	c.MaybeStartTryPrepare(context.Background(), manager, history, 45000, 50000, 2000)

	// 等后台跑完（失败路径会写 lastFailureAt）。
	waitFor(t, 10*time.Second, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.running && !c.lastFailureAt.IsZero()
	})

	c.mu.Lock()
	failureAt := c.lastFailureAt
	c.mu.Unlock()
	require.False(t, failureAt.IsZero(), "失败应记录失败时间")

	// 失败冷却期内：不应再次启动后台预压缩。
	c.mu.Lock()
	c.running = false
	c.mu.Unlock()
	c.MaybeStartTryPrepare(context.Background(), manager, history, 45000, 50000, 2000)
	c.mu.Lock()
	runningAfterCooldown := c.running
	c.mu.Unlock()
	assert.False(t, runningAfterCooldown, "失败冷却期内不应重复尝试预压缩")

	// 冷却期过后：应能重新尝试。
	c.mu.Lock()
	c.lastFailureAt = time.Now().Add(-2 * time.Minute)
	c.mu.Unlock()
	c.MaybeStartTryPrepare(context.Background(), manager, history, 45000, 50000, 2000)
	c.mu.Lock()
	runningAfterCooldown = c.running
	c.mu.Unlock()
	assert.True(t, runningAfterCooldown, "冷却期过后应能重新尝试预压缩")
	c.Reset()
}
