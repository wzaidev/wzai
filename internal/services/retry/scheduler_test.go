package retry

// 本文件验证"投递的自动重试"：
//   - **只重试"确定没发出去"的失败**（failed_definite + Retryable + Segments==0）；
//     failed_ambiguous 与部分投递（Segments>0）**一次都不重试**；
//   - 退避**带抖动**（同批多条不会同时重试），间隔递增；
//   - 超过次数上限 ⇒ **放弃**并记一条观测；
//   - 关停时排队中的任务**有界返回**（不挂住、不静默丢弃）。

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
)

// definiteRetryable 是"确定没送到、且属于瞬时错误"的失败（可重试）。
func definiteRetryable(reason string) contracts.DeliveryOutcome {
	return contracts.DeliveryOutcome{
		Kind:      contracts.DeliveryFailedDefinite,
		Reason:    reason,
		Retryable: true,
	}
}

// awaitResult 在有界时间内取回任务结果（调度器卡住时立刻失败，而不是挂死）。
func awaitResult(t *testing.T, ch <-chan *Result) *Result {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("调度器没有给出结果")
		return nil
	}
}

// TestRetrySchedulerRetriesDefiniteFailuresWithBackoffAndJitter 验证：
// 确定失败会重试、间隔递增且带抖动；不确定与部分投递一次都不重试；
// 超过次数上限会放弃并留下观测。
func TestRetrySchedulerRetriesDefiniteFailuresWithBackoffAndJitter(t *testing.T) {
	// ① 表驱动：什么情况重试几次、终局是什么。
	cases := []struct {
		name         string
		initial      contracts.DeliveryOutcome
		retryResults []contracts.DeliveryOutcome
		wantRetries  int
		wantAction   Action
	}{
		{
			name:         "确定失败 + 瞬时错误 ⇒ 重试到成功",
			initial:      definiteRetryable("限流"),
			retryResults: []contracts.DeliveryOutcome{definiteRetryable("限流"), definiteRetryable("限流"), {Kind: contracts.DeliverySent}},
			wantRetries:  3,
			wantAction:   ActionSucceeded,
		},
		{
			name:         "确定失败 + 瞬时错误 ⇒ 一直失败到上限 ⇒ 放弃",
			initial:      definiteRetryable("限流"),
			retryResults: []contracts.DeliveryOutcome{definiteRetryable("限流"), definiteRetryable("限流"), definiteRetryable("限流")},
			wantRetries:  3,
			wantAction:   ActionAbandoned,
		},
		{
			name:         "重试中途变成 ambiguous ⇒ 立刻停止重试",
			initial:      definiteRetryable("限流"),
			retryResults: []contracts.DeliveryOutcome{{Kind: contracts.DeliveryFailedAmbiguous, Reason: "超时", Retryable: true}},
			wantRetries:  1,
			wantAction:   ActionFailed,
		},
		{
			name:        "failed_ambiguous ⇒ 一次都不重试（可能已送达）",
			initial:     contracts.DeliveryOutcome{Kind: contracts.DeliveryFailedAmbiguous, Reason: "投递超时", Retryable: true},
			wantRetries: 0,
			wantAction:  ActionSkipped,
		},
		{
			name:        "部分投递（Segments>0）⇒ 一次都不重试（会重复已送达的段）",
			initial:     contracts.DeliveryOutcome{Kind: contracts.DeliveryFailedDefinite, Reason: "第2段失败", Retryable: true, Segments: 1, Total: 3},
			wantRetries: 0,
			wantAction:  ActionSkipped,
		},
		{
			name:        "永久错误（Retryable=false）⇒ 一次都不重试",
			initial:     contracts.DeliveryOutcome{Kind: contracts.DeliveryFailedDefinite, Reason: "鉴权失效", Retryable: false},
			wantRetries: 0,
			wantAction:  ActionSkipped,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var observed []Observation
			sched := New(Config{
				MaxRetries: 3,
				BaseDelay:  10 * time.Millisecond,
				MaxDelay:   time.Second,
				Observe: func(o Observation) {
					mu.Lock()
					defer mu.Unlock()
					observed = append(observed, o)
				},
				// 立即返回的等待 ⇒ 测试不用真等退避。
				Wait: func(context.Context, time.Duration) error { return nil },
			})
			defer func() { _ = sched.Shutdown(context.Background()) }()

			attempt := 0
			ch, err := sched.Submit(Task{
				Key:     "task-1",
				Initial: tc.initial,
				Attempt: func(context.Context) (contracts.DeliveryOutcome, error) {
					attempt++
					if attempt <= len(tc.retryResults) {
						return tc.retryResults[attempt-1], nil
					}
					return tc.initial, nil
				},
			})
			require.NoError(t, err)
			res := awaitResult(t, ch)

			// 重试次数与终局。
			assert.Equal(t, tc.wantRetries, res.Retries, "重试次数必须正确")
			assert.Equal(t, tc.wantAction, terminalAction(res), "终局动作必须正确")
			assert.Equal(t, tc.wantAction == ActionAbandoned, res.Abandoned, "是否放弃必须正确")

			// 观测：必须有且只有一条终局观测，且带原始 Kind 与 Reason。
			mu.Lock()
			defer mu.Unlock()
			terminals := 0
			for _, o := range observed {
				if o.Action == ActionRetry {
					continue
				}
				terminals++
				assert.Equal(t, tc.initial.Kind, o.Original.Kind, "观测必须带原始 Kind")
				assert.Equal(t, tc.initial.Reason, o.Original.Reason, "观测必须带原始 Reason")
			}
			assert.Equal(t, 1, terminals, "必须有且只有一条终局观测")
		})
	}

	// ② 退避：间隔递增 + 带抖动 + 同批多条的时刻不完全相同。
	const baseDelay = 10 * time.Millisecond
	sched := New(Config{
		MaxRetries: 3,
		BaseDelay:  baseDelay,
		MaxDelay:   time.Second,
		// 立即返回的等待 ⇒ 不用真等退避（计划等待记录在结果里）。
		Wait: func(context.Context, time.Duration) error { return nil },
	})

	// 同批提交 5 条不同 key 的任务（模拟一批消息同时失败）。
	const batch = 5
	channels := make([]<-chan *Result, 0, batch)
	for i := 0; i < batch; i++ {
		ch, err := sched.Submit(Task{
			Key:     "batch-" + string(rune('a'+i)),
			Initial: definiteRetryable("限流"),
			Attempt: func(context.Context) (contracts.DeliveryOutcome, error) {
				return definiteRetryable("限流"), nil
			},
		})
		require.NoError(t, err)
		channels = append(channels, ch)
	}
	results := make([]*Result, 0, batch)
	for _, ch := range channels {
		results = append(results, awaitResult(t, ch))
	}
	require.NoError(t, sched.Shutdown(context.Background()))

	// 每条任务都重试了 3 次（上限），并留下 3 段计划等待。
	for _, res := range results {
		require.Len(t, res.Delays, 3, "每次重试都应有一段计划等待")
		// 间隔递增（等抖动保证单调不减；未触及 MaxDelay 时严格递增）。
		for i := 1; i < len(res.Delays); i++ {
			assert.Greater(t, res.Delays[i], res.Delays[i-1], "重试间隔必须递增")
		}
		// 带抖动：等待落在 [基础/2, 基础] 之间（不是固定值）。
		for i, d := range res.Delays {
			lo := time.Duration(int64(baseDelay)<<i) / 2
			hi := time.Duration(int64(baseDelay) << i)
			assert.GreaterOrEqual(t, d, lo, "第%d次等待不得早于基础/2", i+1)
			assert.LessOrEqual(t, d, hi, "第%d次等待不得晚于基础", i+1)
		}
	}

	// 同批多条的重试时刻**不完全相同**（否则会同时重试 ⇒ 打爆平台）。
	//
	// ⚠️ 比较的是各任务的**第一次**重试：那是**同一个退避档位**，
	// 差异只可能来自抖动（拿不同档位比是没意义的 —— 档位本来就不一样）。
	firsts := map[time.Duration]struct{}{}
	for _, res := range results {
		require.NotEmpty(t, res.Delays, "必须记录到第一次重试的计划等待")
		firsts[res.Delays[0]] = struct{}{}
	}
	assert.Greater(t, len(firsts), 1, "同批多条的重试等待必须错开（抖动）")
}

// TestRetrySchedulerStopsCleanlyOnShutdown 验证关停时排队中的任务
// **有界返回**：不挂住、不静默丢弃 —— 每个任务都拿到明确的结果与观测。
func TestRetrySchedulerStopsCleanlyOnShutdown(t *testing.T) {
	var mu sync.Mutex
	var observed []Observation
	const pending = 4
	// waiting 让测试能确定"任务已经进入退避等待"，
	// 避免"关停"与"任务起步"赛跑（否则结果不确定）。
	waiting := make(chan struct{}, pending)
	sched := New(Config{
		MaxRetries: 5,
		BaseDelay:  time.Hour, // 退避很长 ⇒ 任务一定还挂在等待里
		MaxDelay:   time.Hour,
		Observe: func(o Observation) {
			mu.Lock()
			defer mu.Unlock()
			observed = append(observed, o)
		},
		// 等待直到关停 ⇒ 任务停在退避里等着被放弃。
		Wait: func(ctx context.Context, _ time.Duration) error {
			waiting <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		},
	})

	channels := make([]<-chan *Result, 0, pending)
	for i := 0; i < pending; i++ {
		ch, err := sched.Submit(Task{
			Key:     "pending-" + string(rune('a'+i)),
			Initial: definiteRetryable("限流"),
			Attempt: func(context.Context) (contracts.DeliveryOutcome, error) {
				return definiteRetryable("限流"), nil
			},
		})
		require.NoError(t, err)
		channels = append(channels, ch)
	}

	// 等所有任务都进入退避等待，再关停（避免竞态）。
	for i := 0; i < pending; i++ {
		<-waiting
	}

	// 关停：必须有界返回。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, sched.Shutdown(ctx), "关停必须在有界时间内返回")

	// 每个排队中的任务都拿到**明确**的结果（不挂住、不静默丢弃）。
	for i, ch := range channels {
		res := awaitResult(t, ch)
		require.NotNil(t, res, "第%d个任务必须拿到结果", i)
		assert.True(t, res.Abandoned, "关停时任务必须被明确放弃")
		assert.Equal(t, ActionAbandoned, terminalAction(res), "终局动作必须是 abandoned")
		// 关停必须**立刻**打断退避：不该再发起任何一次重试。
		assert.Equal(t, 0, res.Retries, "关停后不得再发起重试")
	}

	// 每个任务都留下一条 abandoned 观测（带原始 Kind 与 Reason）。
	mu.Lock()
	defer mu.Unlock()
	abandoned := 0
	for _, o := range observed {
		if o.Action == ActionAbandoned {
			abandoned++
			assert.Equal(t, contracts.DeliveryFailedDefinite, o.Original.Kind, "观测必须带原始 Kind")
			assert.NotEmpty(t, o.Original.Reason, "观测必须带原始 Reason")
		}
	}
	assert.Equal(t, pending, abandoned, "每个任务都必须有一条放弃观测")
}

// terminalAction 返回任务结果里的终局观测动作（没有终局观测时返回空）。
func terminalAction(res *Result) Action {
	for i := len(res.Observations) - 1; i >= 0; i-- {
		switch res.Observations[i].Action {
		case ActionSucceeded, ActionFailed, ActionAbandoned, ActionSkipped:
			return res.Observations[i].Action
		}
	}
	return ""
}
