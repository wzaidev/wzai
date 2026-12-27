package maisaka

// 同步子代理的取消传播回归测试。
//
// 背景：`HandleSubagent` 的同步分支此前写死 `context.Background()` ⇒
// 本次工具执行的 ctx 根本到不了子代理运行器：回合被取消 / 运行时 Stop
// 都停不下一个正在跑的同步子代理，回合只能干等它跑完。
// 修复后统一执行出口按次把 ctx 放进 RuntimeContext.RunCtx，同步分支沿用它。
//
// 两条用例：
//   1. runtime.executeBuiltinTool 直接执行 subagent：传入 ctx 被取消 ⇒
//      运行器真的观察到取消并返回，工具结果带取消原因（有界时间内结束）；
//   2. 端到端 RunCycle：模型调用 subagent 工具、运行器阻塞等待 ctx.Done ⇒
//      取消回合 ctx 后 RunCycle 在有界时间内退出，运行器确实被取消。

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/maisaka/tools"
)

// blockingSubagentRunner 阻塞到 ctx 被取消为止，并记录它确实看到了取消。
type blockingSubagentRunner struct {
	started  chan struct{}
	once     sync.Once
	canceled atomic.Bool
}

func newBlockingSubagentRunner() *blockingSubagentRunner {
	return &blockingSubagentRunner{started: make(chan struct{})}
}

func (r *blockingSubagentRunner) Run(ctx context.Context, _ string, _ []string) (tools.SubAgentOutcome, error) {
	r.once.Do(func() { close(r.started) })
	<-ctx.Done()
	r.canceled.Store(true)
	return tools.SubAgentOutcome{}, ctx.Err()
}

// TestExecuteBuiltinToolPropagatesContextToSyncSubagent 验证：
// 通过统一执行出口调用 subagent 时，本次执行的 ctx 被取消，运行器能观察到。
func TestExecuteBuiltinToolPropagatesContextToSyncSubagent(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "subagent-cancel-direct", Platform: "test"})
	runner := newBlockingSubagentRunner()
	rt.SetSubAgentRunner(runner)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() {
		done <- rt.executeBuiltinTool(ctx, "subagent", map[string]any{
			"task":  "慢任务",
			"tools": []any{"query_memory"},
		})
	}()

	select {
	case <-runner.started:
	case <-time.After(3 * time.Second):
		t.Fatal("子代理运行器没有在 3 秒内启动")
	}
	cancel()

	select {
	case out := <-done:
		assert.True(t, runner.canceled.Load(), "运行器应当观察到 ctx 被取消（而不是继续跑完）")
		assert.Contains(t, out, "子代理运行失败", "取消后应返回明确的失败结果")
		assert.Contains(t, out, "context canceled", "失败原因应保留取消原因")
	case <-time.After(3 * time.Second):
		t.Fatal("取消 ctx 后同步子代理没有在有界时间内返回（ctx 未传播）")
	}
}

// TestRunCycleCancelsSyncSubagentWhenTurnContextCanceled 验证端到端：
// RunCycle 的 ctx 一路传到模型触发的 subagent 工具调用；取消后整轮有界退出。
func TestRunCycleCancelsSyncSubagentWhenTurnContextCanceled(t *testing.T) {
	h := newRunCycleHarness(t, []string{
		runCycleToolCallResponse("subagent", `{"task":"慢任务","tools":["query_memory"]}`),
		runCycleTextResponse("不该走到这里"),
	})
	runner := newBlockingSubagentRunner()
	h.rt.SetSubAgentRunner(runner)
	sessionID := h.rt.opts.SessionID

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.engine.RunCycle(ctx, pendingWithID(sessionID, "in-subagent-cancel", "派个活"))
	}()

	select {
	case <-runner.started:
	case <-time.After(3 * time.Second):
		t.Fatal("子代理运行器没有在 3 秒内启动")
	}
	cancel()

	select {
	case err := <-errCh:
		assert.True(t, runner.canceled.Load(), "RunCycle 的 ctx 取消必须传播到同步子代理运行器")
		require.Error(t, err, "回合 ctx 已取消，RunCycle 不应假装正常完成")
	case <-time.After(3 * time.Second):
		t.Fatal("取消回合 ctx 后 RunCycle 没有在有界时间内退出（同步子代理不可取消）")
	}
}
