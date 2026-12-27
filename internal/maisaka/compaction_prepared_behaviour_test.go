package maisaka

// 后台预压缩（prepared compaction）的行为测试。
//
// 覆盖两条主线：
//  1. 预备摘要在**达到真实阈值**时被直接采用（零额外延迟、不再发第二次模型调用），
//     且一次性消费（不会重复应用）；
//  2. 预备摘要失效（历史被改动 / 被放弃）时不会被使用，调用方回退到现场计算。
//
// 说明：本文件通过真实的 llm.Manager + httptest 服务驱动后台 goroutine，
// 因此可以精确统计模型调用次数，从而断言“零延迟”不是靠口头承诺。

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

// preparedTestSummaryBody 是预压缩模型返回的合法 ConversationState 摘要。
//
// 顶层是 OpenAI 兼容的 chat/completions 响应体；content 是一段合法 JSON 摘要。
const preparedTestSummaryBody = `{
  "id": "resp-prepared",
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

// preparedTestManager 构造指向测试 HTTP 服务的模型管理器。
//
// 只配置 "memory" 档位——压缩摘要默认落在该辅助档位（compactionTaskSlot）。
func preparedTestManager(t *testing.T, baseURL string) *llm.Manager {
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

// preparedTestHistory 构造 n 条互不相同的用户消息（足以规划出可压缩窗口）。
func preparedTestHistory(n int) []maisakaCtx.Message {
	out := make([]maisakaCtx.Message, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, &maisakaCtx.SessionBackedMessage{
			ContentMessage: maisakaCtx.ContentMessage{
				VisibleText: "历史消息 " + testItoa(i),
				TS:          time.Unix(int64(i), 0),
			},
			Original: &maisakaCtx.SessionMessageRef{MessageID: "m" + testItoa(i)},
		})
	}
	return out
}

// waitPreparedReady 等待后台预压缩就绪（不消费摘要）。
//
// 直接读内部状态而不是反复 TakeReady，避免把“一次性”语义测坏。
func waitPreparedReady(t *testing.T, c *PreparedCompactor, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		ready := c.ready
		c.mu.Unlock()
		if ready {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("后台预压缩未在预期时间内就绪")
}

// TestPreparedCompactionAdoptsSummaryWithoutExtraLatency 验证预备摘要在达到阈值时被零延迟采用。
//
// 流程：
//  1. 进入阈值前 12% 带宽 → 后台 goroutine 预先跑一次摘要模型；
//  2. 真正达到阈值 → 直接采用预备摘要，**不再发起第二次模型调用**；
//  3. 预备摘要一次性消费，重复取用拿不到（不会重复应用）。
func TestPreparedCompactionAdoptsSummaryWithoutExtraLatency(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, preparedTestSummaryBody)
	}))
	t.Cleanup(srv.Close)

	manager := preparedTestManager(t, srv.URL)
	history := preparedTestHistory(30)
	c := NewPreparedCompactor()

	// 阈值 50000 → 带宽 12% = 6000 → 触发区间 [44000, 50000)。
	const threshold = 50000
	const current = 45000
	require.True(t, ShouldPrepare(current, threshold), "45000 应落在 12% 预触发带宽内")
	require.False(t, ShouldPrepare(threshold, threshold), "已达阈值不再准备")

	// 达到阈值之前：后台预先算好摘要。
	c.MaybeStartTryPrepare(context.Background(), manager, history, current, threshold, 2000)
	waitPreparedReady(t, c, 10*time.Second)
	require.Equal(t, int64(1), atomic.LoadInt64(&hits), "后台预压缩应恰好调用一次模型")

	// 达到真实阈值：直接采用预备摘要（零额外延迟）。
	sum := c.TakeReady(history)
	require.NotNil(t, sum, "达到阈值时应能取到预备摘要")
	assert.Contains(t, sum.Summary, "预备摘要", "应采用后台算好的摘要")
	assert.Equal(t, int64(1), atomic.LoadInt64(&hits), "采用预备摘要时不得再发起第二次模型调用")

	// 预备摘要的窗口与指纹必须对应当时的历史快照。
	expectedWindow := PlanCompactionWindow(history, DefaultProtectFirstN, DefaultProtectLastN)
	assert.Equal(t, expectedWindow, sum.Window, "预备摘要应记录当时规划的压缩窗口")
	assert.Equal(t, hashHistory(history, sum.Window), sum.HistoryHash, "预备摘要应记录历史指纹")

	// 一次性消费：再取一次拿不到（不会重复应用）。
	assert.Nil(t, c.TakeReady(history), "预备摘要只能被采用一次")
	assert.Equal(t, int64(1), atomic.LoadInt64(&hits), "重复取用不应触发新的模型调用")
}

// TestPreparedCompactionDiscardsStaleSummary 验证失效的预备摘要不会被使用。
//
// 两条失效路径：
//  1. 历史在准备之后被改动 → 指纹不匹配 → 摘要作废；
//  2. 预压缩被放弃（Reset）→ 摘要作废。
//
// 作废后调用方必须回退到现场计算摘要（会再发一次模型调用）。
func TestPreparedCompactionDiscardsStaleSummary(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, preparedTestSummaryBody)
	}))
	t.Cleanup(srv.Close)

	manager := preparedTestManager(t, srv.URL)
	history := preparedTestHistory(30)
	c := NewPreparedCompactor()

	c.MaybeStartTryPrepare(context.Background(), manager, history, 45000, 50000, 2000)
	waitPreparedReady(t, c, 10*time.Second)
	require.Equal(t, int64(1), atomic.LoadInt64(&hits), "后台预压缩应恰好调用一次模型")

	// 路径 1：历史被改动 → 指纹不匹配 → 预备摘要作废。
	mutated := make([]maisakaCtx.Message, len(history))
	copy(mutated, history)
	mutated[5] = &maisakaCtx.SessionBackedMessage{
		ContentMessage: maisakaCtx.ContentMessage{
			VisibleText: "历史消息 5 已被改写",
			TS:          time.Unix(5, 0),
		},
		Original: &maisakaCtx.SessionMessageRef{MessageID: "m5"},
	}
	assert.Nil(t, c.TakeReady(mutated), "历史变化后不得采用预备摘要")
	assert.Nil(t, c.TakeReady(history), "作废的预备摘要不应留下可再次消费的副本")
	assert.Equal(t, int64(1), atomic.LoadInt64(&hits), "作废路径不应额外调用模型")

	// 回退：调用方现场重新计算摘要（第二次模型调用）。
	rt := NewRuntime(RuntimeOptions{SessionID: "prepared-test"})
	rt.SetLLM(manager)
	fresh, _, err := rt.summarizeContext(context.Background(), manager, "一些需要压缩的资料", 2000)
	require.NoError(t, err, "回退路径应能现场算出摘要")
	assert.Contains(t, fresh, "预备摘要")
	assert.Equal(t, int64(2), atomic.LoadInt64(&hits), "回退路径应恰好再调用一次模型")

	// 路径 2：预压缩被放弃（Reset）→ 摘要作废。
	c2 := NewPreparedCompactor()
	c2.MaybeStartTryPrepare(context.Background(), manager, history, 45000, 50000, 2000)
	waitPreparedReady(t, c2, 10*time.Second)
	c2.Reset()
	assert.Nil(t, c2.TakeReady(history), "被放弃的预备摘要不得被采用")
	c2.mu.Lock()
	ready, summary := c2.ready, c2.summary
	c2.mu.Unlock()
	assert.False(t, ready, "Reset 后不应残留 ready 标记")
	assert.Nil(t, summary, "Reset 后不应残留预备摘要")
}
