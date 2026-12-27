package subagent_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/wzai"
	"github.com/maibot/maibot/internal/wzai/subagent"
)

// TestStalledResultGraceWindow 对齐 Hermes 的停滞结果回收语义：
// 看门狗立即取消并释放槽位，但真实结果可在两秒内收回；超时或全局取消不得回灌。
func TestStalledResultGraceWindow(t *testing.T) {
	const idleTimeout = 100 * time.Second
	cases := []struct {
		name           string
		elapsed        time.Duration
		cancelAll      bool
		wantStatus     wzai.SubAgentTaskStatus
		wantConclusion string
	}{
		{
			name:           "窗口内收回真实结果",
			elapsed:        subagent.StaleResultGrace / 2,
			wantStatus:     wzai.SubAgentCompleted,
			wantConclusion: "已经算出的真实结论",
		},
		{
			name:       "超过窗口仍保持停滞失败",
			elapsed:    subagent.StaleResultGrace + time.Second,
			wantStatus: wzai.SubAgentFailed,
		},
		{
			name:       "全局取消清除恢复资格",
			elapsed:    subagent.StaleResultGrace / 2,
			cancelAll:  true,
			wantStatus: wzai.SubAgentFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock()
			mgr := wzai.NewSubAgentTaskManager()
			mgr.SetStallConfig(subagent.StallConfig{
				IdleTimeout: idleTimeout,
				ToolTimeout: 2 * idleTimeout,
				Clock:       clock,
			})

			ready := make(chan struct{})
			release := make(chan struct{})
			finished := make(chan *wzai.SubAgentTask, 1)
			runner := wzai.SubAgentRunnerFunc(func(ctx context.Context, task *wzai.SubAgentTask) (wzai.SubAgentOutcome, error) {
				close(ready)
				<-ctx.Done() // 停滞看门狗的协作取消先到。
				<-release    // 测试控制真实结果何时落地。
				return wzai.SubAgentOutcome{
					Conclusion: "已经算出的真实结论",
					ToolUsage:  map[string]int{"query_memory": 1},
				}, nil
			})
			mgr.Start("grace-task", "验证停滞宽限", nil, runner, func(task *wzai.SubAgentTask) {
				snapshot, _ := mgr.Get(task.TaskID)
				finished <- snapshot
			})

			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("子代理未及时开始")
			}
			clock.Advance(idleTimeout + time.Second)

			// 宽限不拖延取消与槽位释放。
			assert.Equal(t, 0, mgr.RunningCount())
			stalled, ok := mgr.Get("grace-task")
			require.True(t, ok)
			require.Equal(t, wzai.SubAgentFailed, stalled.Status)
			assert.Contains(t, stalled.ErrorMessage, "停滞")

			if tc.cancelAll {
				mgr.CancelAll()
			}
			clock.Advance(tc.elapsed)
			close(release)

			select {
			case got := <-finished:
				require.NotNil(t, got)
				assert.Equal(t, tc.wantStatus, got.Status)
				assert.Equal(t, tc.wantConclusion, got.Conclusion)
				if tc.wantStatus == wzai.SubAgentCompleted {
					assert.Equal(t, map[string]int{"query_memory": 1}, got.ToolUsage)
					assert.Empty(t, got.ErrorMessage)
				} else {
					assert.Empty(t, got.ToolUsage)
					assert.Contains(t, got.ErrorMessage, "停滞")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("子代理运行器结束后未触发结算回调")
			}
		})
	}
}
